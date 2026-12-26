package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

const messagesPath = "/v1/messages"

// tokenCounts mirrors the usage object of the Messages API, where input_tokens
// covers only the prompt tokens that missed the cache
type tokenCounts struct {
	Input      int64 `json:"input_tokens"`
	Output     int64 `json:"output_tokens"`
	CacheRead  int64 `json:"cache_read_input_tokens"`
	CacheWrite int64 `json:"cache_creation_input_tokens"`
}

func (c tokenCounts) total() int64 {
	return c.Input + c.Output + c.CacheRead + c.CacheWrite
}

func (c tokenCounts) plus(o tokenCounts) tokenCounts {
	return tokenCounts{
		Input:      c.Input + o.Input,
		Output:     c.Output + o.Output,
		CacheRead:  c.CacheRead + o.CacheRead,
		CacheWrite: c.CacheWrite + o.CacheWrite,
	}
}

// tokenHistory maps hours since the Unix epoch to each account's counts
type tokenHistory map[int64]map[string]tokenCounts

func hourOf(t time.Time) int64 { return t.Unix() / 3600 }

func (p paths) tokensFile() string { return filepath.Join(p.claudeDir, "switcher", "tokens.json") }

func (p paths) readTokens() (tokenHistory, error) {
	data, err := os.ReadFile(p.tokensFile())
	if os.IsNotExist(err) {
		return tokenHistory{}, nil
	}
	if err != nil {
		return nil, err
	}
	history := tokenHistory{}
	if err := json.Unmarshal(data, &history); err != nil {
		return nil, err
	}
	return history, nil
}

// writeTokens swaps the file into place with a rename, since the proxy can be
// killed mid-write and the history exists nowhere else
func (p paths) writeTokens(history tokenHistory) error {
	data, err := json.Marshal(history)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p.tokensFile()), 0o700); err != nil {
		return err
	}
	tmp := p.tokensFile() + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p.tokensFile())
}

func (h tokenHistory) byAccount() map[string]tokenCounts {
	out := map[string]tokenCounts{}
	for _, accounts := range h {
		for name, counts := range accounts {
			out[name] = out[name].plus(counts)
		}
	}
	return out
}

func (h tokenHistory) hourTotal(hour int64) int64 {
	var sum int64
	for _, counts := range h[hour] {
		sum += counts.total()
	}
	return sum
}

func (h tokenHistory) total() int64 {
	var sum int64
	for hour := range h {
		sum += h.hourTotal(hour)
	}
	return sum
}

// lastHours returns the totals of the n hours ending with now's, oldest first
func (h tokenHistory) lastHours(now time.Time, n int) []int64 {
	first := hourOf(now) - int64(n) + 1
	out := make([]int64, n)
	for i := range out {
		out[i] = h.hourTotal(first + int64(i))
	}
	return out
}

// lastDays returns the totals of the n local days ending with now's, oldest first
func (h tokenHistory) lastDays(now time.Time, n int) []int64 {
	days := map[string]int64{}
	for hour := range h {
		day := time.Unix(hour*3600, 0).Local().Format(time.DateOnly)
		days[day] += h.hourTotal(hour)
	}
	out := make([]int64, n)
	for i := range out {
		out[i] = days[now.Local().AddDate(0, 0, i-n+1).Format(time.DateOnly)]
	}
	return out
}

// tokenLedger is the proxy's running token history, persisted on every change
type tokenLedger struct {
	p paths

	mu      sync.Mutex
	history tokenHistory
}

func newTokenLedger(p paths) (*tokenLedger, error) {
	history, err := p.readTokens()
	if err != nil {
		return nil, err
	}
	return &tokenLedger{p: p, history: history}, nil
}

func (l *tokenLedger) add(account string, counts tokenCounts, now time.Time) {
	if counts.total() == 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	hour := hourOf(now)
	if l.history[hour] == nil {
		l.history[hour] = map[string]tokenCounts{}
	}
	l.history[hour][account] = l.history[hour][account].plus(counts)
	if err := l.p.writeTokens(l.history); err != nil {
		log.Printf("tokens: %v", err)
	}
}

// recent returns the totals of the last n hours and of the whole history
func (l *tokenLedger) recent(now time.Time, n int) ([]int64, int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.history.lastHours(now, n), l.history.total()
}

// meterTokens makes resp's body count its tokens against account as it is read
func (m *manager) meterTokens(account, path string, resp *http.Response) *http.Response {
	if path != messagesPath {
		return resp
	}
	if resp.StatusCode != http.StatusOK {
		return resp
	}
	resp.Body = &tokenMeter{ReadCloser: resp.Body, done: func(counts tokenCounts) {
		m.tokens.add(account, counts, time.Now())
	}}
	return resp
}

// tokenMeter reads the usage out of a Messages response passing through it. A
// plain JSON reply is a single line and an SSE event carries its JSON on one
// data line, so both are scanned by line
type tokenMeter struct {
	io.ReadCloser
	line   []byte
	counts tokenCounts
	once   sync.Once
	done   func(tokenCounts)
}

func (t *tokenMeter) Read(b []byte) (int, error) {
	n, err := t.ReadCloser.Read(b)
	chunk := b[:n]
	for {
		head, rest, found := bytes.Cut(chunk, []byte("\n"))
		t.line = append(t.line, head...)
		if !found {
			break
		}
		t.scanLine()
		chunk = rest
	}
	return n, err
}

// Close records what was seen even when the client left mid-stream, since those
// tokens were spent all the same
func (t *tokenMeter) Close() error {
	t.once.Do(func() {
		t.scanLine()
		t.done(t.counts)
	})
	return t.ReadCloser.Close()
}

func (t *tokenMeter) scanLine() {
	line := bytes.TrimSpace(bytes.TrimPrefix(t.line, []byte("data:")))
	t.line = t.line[:0]
	if !bytes.Contains(line, []byte(`"usage"`)) {
		return
	}
	var v struct {
		Usage   tokenCounts `json:"usage"`
		Message struct {
			Usage tokenCounts `json:"usage"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &v) != nil {
		return
	}
	t.observe(v.Message.Usage)
	t.observe(v.Usage)
}

// observe keeps the highest value of each count because a stream reports
// cumulative usage, first in message_start and again in each message_delta
func (t *tokenMeter) observe(c tokenCounts) {
	t.counts.Input = max(t.counts.Input, c.Input)
	t.counts.Output = max(t.counts.Output, c.Output)
	t.counts.CacheRead = max(t.counts.CacheRead, c.CacheRead)
	t.counts.CacheWrite = max(t.counts.CacheWrite, c.CacheWrite)
}

const tokenDays = 30

func cmdTokens(p paths) error {
	history, err := p.readTokens()
	if err != nil {
		return err
	}
	if len(history) == 0 {
		fmt.Println("no tokens counted yet")
		return nil
	}

	const row = "%-16s %9s %9s %11s %11s %9s\n"
	printCounts := func(name string, c tokenCounts) {
		fmt.Printf(row, name, compactCount(c.Input), compactCount(c.Output), compactCount(c.CacheRead), compactCount(c.CacheWrite), compactCount(c.total()))
	}
	fmt.Printf(row, "", "input", "output", "cache read", "cache write", "total")
	accounts := history.byAccount()
	var sum tokenCounts
	for _, name := range slices.Sorted(maps.Keys(accounts)) {
		printCounts(name, accounts[name])
		sum = sum.plus(accounts[name])
	}
	printCounts("total", sum)

	now := time.Now()
	first := now.AddDate(0, 0, 1-tokenDays).Format("Jan 2")
	fmt.Printf("\ntokens per day\n")
	for _, line := range columnChart(history.lastDays(now, tokenDays), 8, first, "today") {
		fmt.Println(line)
	}
	return nil
}
