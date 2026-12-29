package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"
)

const usagePath = "/api/oauth/usage"

// livePoll is how long an account's usage is served from cache. The endpoint
// rate limits frequent callers, and forwarded responses already keep the 5h and
// 7d windows of a busy account current
const livePoll = 10 * time.Minute

var liveClient = &http.Client{Timeout: 10 * time.Second}

// liveWindow is one rate-limit window as the OAuth usage endpoint reports it.
type liveWindow struct {
	Utilization float64    `json:"utilization"`
	ResetsAt    *time.Time `json:"resets_at"`
}

// liveReading is one answer of the usage endpoint, verbatim and parsed
type liveReading struct {
	body    []byte
	windows map[string]liveWindow
}

// livePolled is the outcome of an account's latest usage query. The reading
// keeps its last good value when a query fails
type livePolled struct {
	liveReading
	uuid    string
	token   string
	fetched time.Time
	retryAt time.Time
	err     error
}

// current reports whether the outcome still stands. New credentials retire a
// failure early, so an account repaired by ccx login shows up right away
func (l livePolled) current(prof Profile) bool {
	if !time.Now().Before(l.retryAt) {
		return false
	}
	if l.err == nil {
		return true
	}
	var limited *usageLimited
	if errors.As(l.err, &limited) {
		return true
	}
	return l.token == accessToken(prof)
}

func accessToken(prof Profile) string {
	creds, _ := parseCreds(prof.Identity.Credentials)
	return creds.AccessToken
}

// usageLimited is a 429 from the usage endpoint itself, which says nothing
// about the account's budget
type usageLimited struct {
	until time.Time
}

func (e *usageLimited) Error() string {
	return "usage endpoint 429: rate limited until " + e.until.Local().Format("15:04 MST")
}

func upstreamBase() (*url.URL, error) {
	if v := os.Getenv("CCX_UPSTREAM"); v != "" {
		return url.Parse(v)
	}
	return url.Parse(defaultUpstream)
}

func oauthBeta() string {
	if v := os.Getenv("CCX_OAUTH_BETA"); v != "" {
		return v
	}
	return defaultOAuthBeta
}

// fetchLive reads an account's current utilization without sending a message,
// so it never opens a window. Any top-level field shaped like a window is kept
// because Anthropic adds and renames them.
func fetchLive(upstream *url.URL, beta, token string) (liveReading, error) {
	req, err := http.NewRequest(http.MethodGet, upstream.JoinPath(usagePath).String(), nil)
	if err != nil {
		return liveReading{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("anthropic-beta", beta)
	req.Header.Set("Accept", "application/json")

	resp, err := liveClient.Do(req)
	if err != nil {
		return liveReading{}, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return liveReading{}, err
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		now := time.Now()
		until := now.Add(livePoll)
		if t, ok := parseRetryAfter(resp.Header, now); ok && t.After(until) {
			until = t
		}
		return liveReading{}, &usageLimited{until: until}
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return liveReading{}, fmt.Errorf("usage endpoint: %w", errUnauthorized)
	}
	if resp.StatusCode != http.StatusOK {
		return liveReading{}, fmt.Errorf("usage endpoint %d: %s", resp.StatusCode, strings.TrimSpace(string(data[:min(len(data), 200)])))
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return liveReading{}, fmt.Errorf("decode usage: %w", err)
	}
	out := map[string]liveWindow{}
	for key, raw := range fields {
		var w struct {
			Utilization *float64   `json:"utilization"`
			ResetsAt    *time.Time `json:"resets_at"`
		}
		if json.Unmarshal(raw, &w) != nil {
			continue
		}
		if w.Utilization == nil {
			continue
		}
		out[key] = liveWindow{Utilization: *w.Utilization, ResetsAt: w.ResetsAt}
	}
	if len(out) == 0 {
		return liveReading{}, fmt.Errorf("usage endpoint returned no windows")
	}
	return liveReading{body: data, windows: out}, nil
}

// liveFromProfile queries an account without the proxy, refreshing its token
// when expired. Only call it while the proxy is down, since the proxy
// serializes its own refreshes and would race this one.
func liveFromProfile(p paths, name string, upstream *url.URL, beta string) (map[string]liveWindow, error) {
	prof, err := p.loadProfile(name)
	if err != nil {
		return nil, err
	}
	creds, err := parseCreds(prof.Identity.Credentials)
	if err != nil {
		return nil, err
	}
	if creds.expired() {
		if _, creds, err = p.rotateToken(prof, creds); err != nil {
			return nil, fmt.Errorf("refresh: %w", err)
		}
	}
	reading, err := fetchLive(upstream, beta, creds.AccessToken)
	return reading.windows, err
}

// polled is the profile's latest usage query. A profile name can be reused for
// another account, whose usage starts blank
func (m *manager) polled(prof Profile) livePolled {
	uuid := accountUUID(prof.Identity.OAuthAccount)
	m.mu.Lock()
	defer m.mu.Unlock()
	poll := m.polls[prof.Name]
	if poll.uuid != uuid {
		return livePolled{uuid: uuid}
	}
	return poll
}

// cachedUsage returns the account's latest usage reading, querying upstream
// only once the previous outcome has aged out
func (m *manager) cachedUsage(upstream *url.URL, beta, account string) livePolled {
	prof, err := m.p.loadProfile(account)
	if err != nil {
		return livePolled{err: err}
	}
	poll := m.polled(prof)
	if poll.current(prof) {
		return poll
	}

	// Concurrent callers wait here and share the first one's answer
	m.liveMu.Lock()
	defer m.liveMu.Unlock()
	prof, err = m.p.loadProfile(account)
	if err != nil {
		return livePolled{err: err}
	}
	poll = m.polled(prof)
	if poll.current(prof) {
		return poll
	}

	reading, err := m.liveUsage(upstream, beta, account)
	now := time.Now()
	poll.err = err
	poll.retryAt = now.Add(livePoll)
	if err == nil {
		poll.liveReading = reading
		poll.fetched = now
	}
	var limited *usageLimited
	if errors.As(err, &limited) {
		poll.retryAt = limited.until
	}
	// The query itself may have rotated the token
	if after, err := m.p.loadProfile(account); err == nil {
		prof = after
	}
	poll.token = accessToken(prof)

	m.mu.Lock()
	m.polls[account] = poll
	m.mu.Unlock()
	return poll
}

// loginWarning is how close a refresh token deadline gets before ccx usage
// flags the account for a new sign-in
const loginWarning = 3 * 24 * time.Hour

// refreshDeadline is when the account's refresh token dies. Refreshing never
// moves it later, so only a new sign-in brings the account back.
func refreshDeadline(prof Profile) (time.Time, bool) {
	creds, err := parseCreds(prof.Identity.Credentials)
	if err != nil {
		return time.Time{}, false
	}
	if creds.RefreshTokenExpiresAt == 0 {
		return time.Time{}, false
	}
	return time.UnixMilli(creds.RefreshTokenExpiresAt), true
}

func renderDeadline(name, deadline string, now time.Time) {
	t, err := parseObserved(deadline)
	if err != nil {
		return
	}
	value := t.Local().Format("Jan 2 15:04 MST") + " (in " + shortDur(t.Sub(now)) + ")"
	if !t.After(now) {
		value = "EXPIRED, run: ccx login " + name
	} else if t.Sub(now) < loginWarning {
		value += "  EXPIRING, run: ccx login " + name
	}
	fmt.Printf("    %-24s %s\n", "refresh token", value)
}

var windowLabel = strings.NewReplacer("five_hour", "5h", "seven_day", "7d", "_", " ")

func renderLive(windows map[string]liveWindow, now time.Time) {
	keys := make([]string, 0, len(windows))
	for k := range windows {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		w := windows[k]
		reset := "no window"
		if w.ResetsAt != nil {
			reset = "resets " + humanReset(*w.ResetsAt, now)
		}
		fmt.Printf("    %-24s %3.0f%%  %s\n", windowLabel.Replace(k), w.Utilization, reset)
	}
}
