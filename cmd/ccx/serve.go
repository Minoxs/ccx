package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const defaultPort = "8787"
const defaultUpstream = "https://api.anthropic.com"

// The OAuth capability Claude Code requests carry. Gateway mode drops it, so
// the proxy re-adds it before forwarding to the subscription backend.
const defaultOAuthBeta = "oauth-2025-04-20"

// usageSnapshot holds the rate-limit headers observed on an account's last
// response, verbatim, so ccx never has to guess Anthropic's claim names.
type usageSnapshot struct {
	ObservedAt time.Time         `json:"observedAt"`
	Model      string            `json:"model,omitempty"`
	Context1M  bool              `json:"context1m,omitempty"`
	Headers    map[string]string `json:"headers"`
}

// manager owns the live account selection and keeps its token fresh. It is the
// sole refresher of every stored account, so refresh-token rotation never
// collides with Claude Code.
type manager struct {
	p paths

	autostart bool
	tokens    *tokenLedger

	mu           sync.Mutex
	active       string
	serving      string
	prof         *Profile
	usage        map[string]usageSnapshot
	limitedUntil map[string]time.Time
	primeAttempt map[string]time.Time
	polls        map[string]livePolled

	refreshMu sync.Mutex
	liveMu    sync.Mutex
	burnMu    sync.Mutex
}

func (p paths) activeFile() string { return filepath.Join(p.claudeDir, "switcher", "active") }

func (p paths) usageFile() string { return filepath.Join(p.claudeDir, "switcher", "usage.json") }

func (p paths) readSnapshots() map[string]usageSnapshot {
	snaps := map[string]usageSnapshot{}
	if data, err := os.ReadFile(p.usageFile()); err == nil {
		_ = json.Unmarshal(data, &snaps)
	}
	return snaps
}

func (p paths) logFile() string { return filepath.Join(p.claudeDir, "switcher", "proxy.log") }

// setupLog points the standard logger at the switcher log file so a hidden
// proxy leaves a trace even with no console attached. With tee set the lines
// also go to stderr.
func setupLog(p paths, tee bool) error {
	if err := os.MkdirAll(filepath.Dir(p.logFile()), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(p.logFile(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	log.SetOutput(f)
	if tee {
		log.SetOutput(io.MultiWriter(os.Stderr, f))
	}
	log.SetFlags(log.LstdFlags)
	log.SetPrefix("ccx ")
	return nil
}

func stderrRedirected() bool {
	info, err := os.Stderr.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice == 0
}

func (p paths) readActive() string {
	data, err := os.ReadFile(p.activeFile())
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func (p paths) writeActive(name string) error {
	if err := os.MkdirAll(filepath.Dir(p.activeFile()), 0o700); err != nil {
		return err
	}
	return os.WriteFile(p.activeFile(), []byte(name+"\n"), 0o600)
}

func newManager(p paths, tokens *tokenLedger) *manager {
	m := &manager{
		p:            p,
		tokens:       tokens,
		active:       p.readActive(),
		usage:        map[string]usageSnapshot{},
		limitedUntil: map[string]time.Time{},
		primeAttempt: map[string]time.Time{},
		polls:        map[string]livePolled{},
	}
	m.loadUsage()
	return m
}

// switchTo makes name the account every subsequent request uses.
func (m *manager) switchTo(name string) error {
	prof, err := m.p.loadProfile(name)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.active = name
	m.prof = &prof
	m.mu.Unlock()
	return m.p.writeActive(name)
}

// candidates lists the accounts to try for a request: the burn accounts first,
// soonest 5h reset leading, then the active one, then the rest by name, dropping
// any still inside a rate-limit cooldown. When every account is cooling down it
// returns the single one that resets soonest, so a fully-limited fleet stops
// rotating and parks there.
func (m *manager) candidates() []string {
	now := time.Now()
	m.followSoonest(now)
	m.mu.Lock()
	active := m.active
	m.mu.Unlock()
	if active == "" {
		return nil
	}
	profs, err := m.p.usableProfiles()
	if err != nil {
		return []string{active}
	}
	// With no usable account the client still gets the upstream's own error
	if len(profs) == 0 {
		return []string{active}
	}

	burning := m.p.burning(now)
	pool := slices.DeleteFunc(slices.Clone(profs), func(prof Profile) bool { return !slices.Contains(burning, prof.Name) })
	ordered := m.resetOrder(pool, now)
	if hasProfile(profs, active) && !slices.Contains(ordered, active) {
		ordered = append(ordered, active)
	}
	for _, prof := range profs {
		if !slices.Contains(ordered, prof.Name) {
			ordered = append(ordered, prof.Name)
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	// soonestReset reads every cooldown, so one left by an account out of
	// rotation would set the wait for the whole fleet
	maps.DeleteFunc(m.limitedUntil, func(name string, _ time.Time) bool { return !hasProfile(profs, name) })
	eligible := make([]string, 0, len(ordered))
	soonest := ""
	var soonestAt time.Time
	for _, name := range ordered {
		until, ok := m.limitedUntil[name]
		if !ok || !until.After(now) {
			eligible = append(eligible, name)
			continue
		}
		if soonest == "" || until.Before(soonestAt) {
			soonest, soonestAt = name, until
		}
	}
	if len(eligible) > 0 {
		return eligible
	}
	return []string{soonest}
}

func (m *manager) activeName() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active
}

// setServing records the account that last handled a forwarded request, which
// rotation can move off the chosen account without repointing the selection.
func (m *manager) setServing(name string) {
	m.mu.Lock()
	prev := m.serving
	if prev == "" {
		prev = m.active
	}
	m.serving = name
	m.mu.Unlock()
	if prev != name {
		log.Printf("serving: %s -> %s", prev, name)
	}
}

// servingName is the account currently answering requests, falling back to the
// chosen account before any request has been forwarded.
func (m *manager) servingName() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.serving != "" {
		return m.serving
	}
	return m.active
}

func (m *manager) markLimited(name string, until time.Time) {
	m.mu.Lock()
	m.limitedUntil[name] = until
	m.mu.Unlock()
}

func (m *manager) clearLimited(name string) {
	m.mu.Lock()
	delete(m.limitedUntil, name)
	m.mu.Unlock()
}

// soonestReset is the account that leaves its cooldown first and when it does,
// so a fully-limited fleet reports the nearest reopening rather than whichever
// account happened to answer last
func (m *manager) soonestReset() (string, time.Time, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	name := ""
	var soonest time.Time
	for account, until := range m.limitedUntil {
		if name == "" || until.Before(soonest) {
			name, soonest = account, until
		}
	}
	return name, soonest, name != ""
}

// loadCreds returns the named profile and its parsed credentials. It reads disk
// every time because Claude Code and ccx use rotate tokens behind the proxy's
// back.
func (m *manager) loadCreds(name string) (Profile, oauthCreds, error) {
	prof, err := m.p.loadProfile(name)
	if err != nil {
		return Profile{}, oauthCreds{}, err
	}
	creds, err := parseCreds(prof.Identity.Credentials)
	return prof, creds, err
}

// tokenFor returns a valid access token for the named account, refreshing and
// persisting the rotated credentials when the current one is near expiry.
func (m *manager) tokenFor(name string) (string, error) {
	_, creds, err := m.loadCreds(name)
	if err != nil {
		return "", err
	}
	if !creds.expired() {
		return creds.AccessToken, nil
	}

	// Serialize refreshes so a burst of expired requests rotates the token
	// once, and never hold m.mu across the network call.
	m.refreshMu.Lock()
	defer m.refreshMu.Unlock()

	prof, creds, err := m.loadCreds(name)
	if err != nil {
		return "", err
	}
	if !creds.expired() {
		return creds.AccessToken, nil
	}

	_, fresh, err := m.p.rotateToken(prof, creds)
	if err != nil {
		return "", err
	}
	log.Printf("account %s: refreshed token", name)
	return fresh.AccessToken, nil
}

// reconcileLive adopts a token Claude Code rotated in the live login into the
// matching profile.
func (m *manager) reconcileLive() {
	name, err := m.p.adoptLive()
	if err != nil {
		log.Printf("reconcile: %v", err)
		return
	}
	if name != "" {
		log.Printf("reconcile: adopted rotated token for %s from live credentials", name)
	}
}

// recordUsage snapshots the unified rate-limit headers from a forwarded
// response against the account that made the request.
func (m *manager) recordUsage(account, model string, ctx1m bool, h http.Header) {
	snap := usageSnapshot{ObservedAt: time.Now(), Model: model, Context1M: ctx1m, Headers: map[string]string{}}
	for key, vals := range h {
		lower := strings.ToLower(key)
		if strings.HasPrefix(lower, "anthropic-ratelimit-") {
			snap.Headers[lower] = strings.Join(vals, ", ")
		}
	}
	if len(snap.Headers) == 0 {
		return
	}
	m.mu.Lock()
	m.usage[account] = snap
	m.mu.Unlock()
	m.saveUsage()
	m.pinBurn(account, snap)
	m.pinHold(account, snap)
}

// loadUsage restores the snapshots recorded before the last shutdown so ccx
// usage is not blank until fresh traffic arrives.
func (m *manager) loadUsage() {
	data, err := os.ReadFile(m.p.usageFile())
	if err != nil {
		return
	}
	var saved map[string]usageSnapshot
	if err := json.Unmarshal(data, &saved); err != nil || saved == nil {
		return
	}
	m.mu.Lock()
	m.usage = saved
	m.mu.Unlock()
}

// saveUsage writes the current snapshots through to disk. It runs after every
// recorded response because the proxy is terminated, not asked to shut down.
func (m *manager) saveUsage() {
	m.mu.Lock()
	data, err := json.Marshal(m.usage)
	m.mu.Unlock()
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(m.p.usageFile()), 0o700); err != nil {
		return
	}
	_ = os.WriteFile(m.p.usageFile(), data, 0o600)
}

func (m *manager) liveUsage(upstream *url.URL, beta, account string) (liveReading, error) {
	token, err := m.tokenFor(account)
	if err != nil {
		return liveReading{}, err
	}
	reading, err := fetchLive(upstream, beta, token)
	if !errors.Is(err, errUnauthorized) {
		return reading, err
	}
	token, renewErr := m.renewToken(account, token)
	if renewErr != nil {
		return liveReading{}, fmt.Errorf("%w: %w", err, renewErr)
	}
	return fetchLive(upstream, beta, token)
}

func (m *manager) usageSnapshot(account string) (usageSnapshot, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	snap, ok := m.usage[account]
	return snap, ok
}

func (m *manager) status() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active == "" {
		return "(none)"
	}
	email := ""
	if m.prof != nil {
		email = m.prof.Email
	}
	return fmt.Sprintf("%s %s", m.active, email)
}

func cmdServe(p paths, args []string) error {
	port := defaultPort
	if v := os.Getenv("CCX_PORT"); v != "" {
		port = v
	}
	hidden := false
	autostart := os.Getenv("CCX_AUTOSTART") == "1" || strings.EqualFold(os.Getenv("CCX_AUTOSTART"), "true")
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--port":
			if i+1 < len(args) {
				port = args[i+1]
				i++
			}
		case "--hidden":
			hidden = true
		case "--autostart":
			autostart = true
		}
	}
	if hidden {
		hideConsole()
	}
	live := !hidden && enableTerminal()
	if err := setupLog(p, !live || stderrRedirected()); err != nil {
		fmt.Fprintln(os.Stderr, "ccx: log: "+err.Error())
		// The logger still writes to stderr, which would tear the dashboard
		live = false
	}

	upstream, err := upstreamBase()
	if err != nil {
		return err
	}
	beta := oauthBeta()

	tokens, err := newTokenLedger(p)
	if err != nil {
		return fmt.Errorf("read %s: %w", p.tokensFile(), err)
	}
	mgr := newManager(p, tokens)
	mgr.autostart = autostart
	mgr.reconcileLive()
	mgr.followSoonest(time.Now())

	mux := http.NewServeMux()
	mux.HandleFunc("/ccx/", func(w http.ResponseWriter, r *http.Request) {
		handleControl(mgr, upstream, beta, w, r)
	})
	mux.HandleFunc("GET "+usagePath, func(w http.ResponseWriter, r *http.Request) {
		mgr.serveUsage(upstream, beta, w)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		mgr.forward(upstream, beta, w, r)
	})

	addr := "127.0.0.1:" + port
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	if autostart {
		go mgr.runAutostart(upstream, beta)
	}
	if live {
		served := make(chan error, 1)
		go func() { served <- srv.Serve(ln) }()
		return newDashboard(mgr, upstream, beta, addr).run(served)
	}

	fmt.Printf("ccx proxy on http://%s  -> %s\n", addr, upstream)
	fmt.Printf("active account: %s\n", mgr.status())
	fmt.Printf("point Claude Code at it:\n  ANTHROPIC_BASE_URL=http://%s\n", addr)

	if autostart {
		if profs, err := mgr.p.usableProfiles(); err == nil && len(profs) > 0 {
			fmt.Printf("autostart: priming idle accounts, offset %s\n", shortDur(mgr.primeGroups(profs, time.Now())[0].gap))
		}
	}
	return srv.Serve(ln)
}

// forward proxies one request, rotating to the next saved account and replaying
// when an account is rate-limited, so a 429 stays hidden from Claude Code while
// another account still has budget. It makes at most one attempt per candidate,
// and when every account is limited it parks on the soonest to reset and hands
// the 429 back rather than looping.
func (m *manager) forward(upstream *url.URL, beta string, w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	r.Body.Close()
	if err != nil {
		http.Error(w, "ccx: read request: "+err.Error(), http.StatusBadGateway)
		return
	}

	names := m.candidates()
	if len(names) == 0 {
		http.Error(w, "ccx: no active account; run: ccx use <name>", http.StatusBadGateway)
		return
	}

	model := requestModel(body)
	ctx1m := strings.Contains(r.Header.Get("anthropic-beta"), "context-1m")

	for i, name := range names {
		last := i == len(names)-1

		token, err := m.tokenFor(name)
		if err != nil {
			log.Printf("account %s: token: %v", name, err)
			if last {
				http.Error(w, "ccx: "+err.Error(), http.StatusBadGateway)
				return
			}
			continue
		}

		resp, err := m.roundTrip(name, token, r, body, upstream, beta)
		if err != nil {
			log.Printf("account %s: upstream: %v", name, err)
			if last {
				http.Error(w, "ccx: upstream: "+err.Error(), http.StatusBadGateway)
				return
			}
			continue
		}
		m.recordUsage(name, model, ctx1m, resp.Header)

		if resp.StatusCode == http.StatusTooManyRequests {
			m.markLimited(name, resetAfter(resp))
			if !last {
				resp.Body.Close()
				continue
			}
			m.setServing(name)
			if soonest, reset, ok := m.soonestReset(); ok {
				log.Printf("all accounts limited; soonest reset %s", reset.Format(time.RFC3339))
				flusher, canFlush := w.(http.Flusher)
				if canFlush && requestStream(body) && time.Until(reset) <= maxHold {
					resp.Body.Close()
					m.serveLimited(upstream, beta, w, flusher, r, body, model, ctx1m, soonest, reset)
					return
				}
				m.describeLimit(resp.Header, soonest, reset)
				setRetryAfter(resp, reset)
			}
			streamResponse(w, resp)
			resp.Body.Close()
			return
		}

		if resp.StatusCode == http.StatusUnauthorized && !last {
			resp.Body.Close()
			continue
		}

		if orgDenied(resp) {
			m.markInactive(name)
			if !last {
				resp.Body.Close()
				continue
			}
		}

		m.clearLimited(name)
		m.setServing(name)
		streamResponse(w, resp)
		resp.Body.Close()
		return
	}
}

// tryForward makes one pass over the current candidates and returns the first
// response that is not a 429, recording usage and cooldowns as it goes. The
// bool is false when every candidate is still limited or unreachable.
func (m *manager) tryForward(upstream *url.URL, beta string, r *http.Request, body []byte, model string, ctx1m bool) (*http.Response, bool) {
	names := m.candidates()
	for i, name := range names {
		token, err := m.tokenFor(name)
		if err != nil {
			log.Printf("account %s: token: %v", name, err)
			continue
		}
		resp, err := m.roundTrip(name, token, r, body, upstream, beta)
		if err != nil {
			log.Printf("account %s: upstream: %v", name, err)
			continue
		}
		m.recordUsage(name, model, ctx1m, resp.Header)
		if resp.StatusCode == http.StatusTooManyRequests {
			m.markLimited(name, resetAfter(resp))
			resp.Body.Close()
			continue
		}
		if resp.StatusCode == http.StatusUnauthorized && i < len(names)-1 {
			resp.Body.Close()
			continue
		}
		if orgDenied(resp) {
			m.markInactive(name)
			if i < len(names)-1 {
				resp.Body.Close()
				continue
			}
		}
		m.clearLimited(name)
		m.setServing(name)
		return resp, true
	}
	return nil, false
}

// limitPing is how often serveLimited writes an SSE keepalive while holding a
// request open, so the client's idle timeout does not fire during the wait.
const limitPing = 10 * time.Second

// maxHold bounds how long serveLimited keeps a request open waiting for a
// window to reopen. Claude Code's stream watchdog aborts a longer wait, so past
// it the client gets the 429 that starts its own wait for the reset.
const maxHold = 5 * time.Minute

// serveLimited holds a streaming request open while every account is limited and
// the soonest window is within maxHold, then forwards it for real. The held
// stream is already committed to a 200, so a limit that outlasts the hold ends
// it with a rate-limit error event.
func (m *manager) serveLimited(upstream *url.URL, beta string, w http.ResponseWriter, flusher http.Flusher, r *http.Request, body []byte, model string, ctx1m bool, account string, reset time.Time) {
	dst := w.Header()
	m.describeLimit(dst, account, reset)
	dst.Set("Content-Type", "text/event-stream")
	dst.Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	ctx := r.Context()
	deadline := time.Now().Add(maxHold)
	ping := time.NewTicker(limitPing)
	defer ping.Stop()
	for {
		if !time.Now().Before(reset) {
			if resp, served := m.tryForward(upstream, beta, r, body, model, ctx1m); served {
				if resp.StatusCode == http.StatusOK {
					pipeStream(w, resp, flusher)
				} else {
					relayStreamError(w, flusher, resp)
				}
				resp.Body.Close()
				return
			}
			if _, next, ok := m.soonestReset(); ok {
				reset = next
			}
		}
		if reset.After(deadline) {
			writeRateLimitEvent(w, flusher, reset)
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ping.C:
			io.WriteString(w, ": keepalive\n\n")
			flusher.Flush()
		}
	}
}

// pipeStream copies an already-headered upstream body to the client, flushing
// each chunk so a held stream resumes token by token once served.
func pipeStream(w io.Writer, resp *http.Response, flusher http.Flusher) {
	buf := make([]byte, 32*1024)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			flusher.Flush()
		}
		if rerr != nil {
			return
		}
	}
}

// writeRateLimitEvent ends a held stream with an Anthropic-shaped rate-limit
// error naming the reset, so Claude Code surfaces when usage returns.
func writeRateLimitEvent(w io.Writer, flusher http.Flusher, reset time.Time) {
	msg := fmt.Sprintf("All accounts are rate-limited; usage resets %s", humanReset(reset, time.Now()))
	data := fmt.Sprintf(`{"type":"error","error":{"type":"rate_limit_error","message":%q}}`, msg)
	fmt.Fprintf(w, "event: error\ndata: %s\n\n", data)
	flusher.Flush()
}

// relayStreamError forwards a non-429 upstream failure as an error event, since
// the response was already committed to an event-stream before the retry ran.
func relayStreamError(w io.Writer, flusher http.Flusher, resp *http.Response) {
	payload, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	fmt.Fprintf(w, "event: error\ndata: %s\n\n", strings.TrimSpace(string(payload)))
	flusher.Flush()
}

// buildUpstream rewrites an inbound request for the subscription backend: it
// swaps in the account's bearer token, re-adds the OAuth beta, and replays the
// buffered body so the request can be retried against another account.
func buildUpstream(r *http.Request, body []byte, upstream *url.URL, token, beta string) *http.Request {
	out := r.Clone(r.Context())
	out.RequestURI = ""
	out.URL.Scheme = upstream.Scheme
	out.URL.Host = upstream.Host
	out.Host = upstream.Host
	out.Body = io.NopCloser(bytes.NewReader(body))
	out.ContentLength = int64(len(body))

	out.Header.Del("X-Api-Key")
	// Left to the transport, compression is undone before error bodies are read
	out.Header.Del("Accept-Encoding")
	out.Header.Set("Authorization", "Bearer "+token)
	out.Header.Set("anthropic-beta", mergeBeta(out.Header.Get("anthropic-beta"), beta))
	if out.Header.Get("x-app") == "" {
		out.Header.Set("x-app", "cli")
	}
	for key := range out.Header {
		if isHopHeader(key) {
			out.Header.Del(key)
		}
	}
	return out
}

// streamResponse copies an upstream response back to the client, flushing every
// chunk so SSE tokens arrive as they are produced instead of being buffered.
func streamResponse(w http.ResponseWriter, resp *http.Response) {
	dst := w.Header()
	for key, vals := range resp.Header {
		if isHopHeader(key) {
			continue
		}
		dst[key] = append([]string(nil), vals...)
	}
	w.WriteHeader(resp.StatusCode)

	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 32*1024)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if rerr != nil {
			return
		}
	}
}

func isHopHeader(key string) bool {
	switch http.CanonicalHeaderKey(key) {
	case "Connection", "Proxy-Connection", "Keep-Alive",
		"Proxy-Authenticate", "Proxy-Authorization",
		"Te", "Trailer", "Transfer-Encoding", "Upgrade":
		return true
	}
	return false
}

// setRetryAfter overwrites Retry-After with the seconds until reset, so a
// handed-back 429 points the client at the nearest reopening across the fleet
// rather than the account that answered
func setRetryAfter(resp *http.Response, reset time.Time) {
	secs := int(time.Until(reset).Round(time.Second).Seconds())
	if secs < 1 {
		secs = 1
	}
	resp.Header.Set("Retry-After", strconv.Itoa(secs))
}

// describeLimit replaces the unified headers with those of the account that
// reopens first. Claude Code picks which limit to report and how long to wait
// from several of them, so they must all come from one account.
func (m *manager) describeLimit(h http.Header, account string, reset time.Time) {
	for key := range h {
		if strings.HasPrefix(strings.ToLower(key), "anthropic-ratelimit-unified-") {
			h.Del(key)
		}
	}
	snap, _ := m.usageSnapshot(account)
	for key, value := range snap.Headers {
		if strings.HasPrefix(key, "anthropic-ratelimit-unified-") {
			h.Set(key, value)
		}
	}

	epoch := strconv.FormatInt(reset.Unix(), 10)
	h.Set("anthropic-ratelimit-unified-reset", epoch)
	if h.Get("anthropic-ratelimit-unified-status") == "rejected" {
		return
	}
	// A 429 that names no exhausted window still cools the account down, which
	// the 5h window is the closest match for
	h.Set("anthropic-ratelimit-unified-status", "rejected")
	h.Set("anthropic-ratelimit-unified-representative-claim", "five_hour")
	h.Set("anthropic-ratelimit-unified-5h-status", "rejected")
	h.Set("anthropic-ratelimit-unified-5h-reset", epoch)
}

func parseRetryAfter(h http.Header, now time.Time) (time.Time, bool) {
	ra := strings.TrimSpace(h.Get("Retry-After"))
	if secs, err := strconv.Atoi(ra); err == nil {
		return now.Add(time.Duration(secs) * time.Second), true
	}
	if t, err := http.ParseTime(ra); err == nil {
		return t, true
	}
	return time.Time{}, false
}

// resetAfter reads when a rate-limited account will accept requests again,
// preferring Retry-After and falling back to the unified reset headers. It
// defaults to an hour when the response says nothing.
func resetAfter(resp *http.Response) time.Time {
	now := time.Now()
	if t, ok := parseRetryAfter(resp.Header, now); ok {
		return t
	}
	for _, key := range []string{
		"anthropic-ratelimit-unified-reset",
		"anthropic-ratelimit-unified-5h-reset",
		"anthropic-ratelimit-unified-7d-reset",
	} {
		if t, ok := parseReset(resp.Header.Get(key), now); ok {
			return t
		}
	}
	return now.Add(time.Hour)
}

func handleControl(mgr *manager, upstream *url.URL, beta string, w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/ccx/switch":
		name := strings.TrimSpace(r.URL.Query().Get("name"))
		if name == "" {
			http.Error(w, "missing name", http.StatusBadRequest)
			return
		}
		if err := mgr.switchTo(name); err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		fmt.Fprintf(w, "switched to %s\n", mgr.status())
	case "/ccx/status":
		fmt.Fprintln(w, mgr.status())
	case "/ccx/usage":
		handleUsage(mgr, upstream, beta, w)
	default:
		http.NotFound(w, r)
	}
}

func handleUsage(mgr *manager, upstream *url.URL, beta string, w http.ResponseWriter) {
	profs, err := mgr.p.listProfiles()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	now := time.Now()
	out := map[string]any{}
	serving := mgr.servingName()
	for _, prof := range profs {
		entry := map[string]any{"email": prof.Email, "active": prof.Name == serving, "inactive": prof.Inactive}
		if prof.Inactive {
			out[prof.Name] = entry
			continue
		}
		snap, ok := mgr.usageSnapshot(prof.Name)
		if ok {
			entry["observedAt"] = snap.ObservedAt
			entry["model"] = snap.Model
			entry["context1m"] = snap.Context1M
			entry["headers"] = snap.Headers
		}
		if t, ok := mgr.nextPrime(prof.Name, now); ok {
			entry["nextPrime"] = t
		}
		if t, ok := refreshDeadline(prof); ok {
			entry["refreshBy"] = t
		}
		poll := mgr.cachedUsage(upstream, beta, prof.Name)
		if poll.err != nil {
			entry["liveError"] = poll.err.Error()
		}
		if len(poll.windows) > 0 {
			entry["live"] = currentWindows(poll, snap, now)
		}
		out[prof.Name] = entry
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// serveUsage answers Anthropic's own usage path for the account the next
// request would go to
func (m *manager) serveUsage(upstream *url.URL, beta string, w http.ResponseWriter) {
	names := m.candidates()
	if len(names) == 0 {
		http.Error(w, "ccx: no active account; run: ccx use <name>", http.StatusBadGateway)
		return
	}
	poll := m.cachedUsage(upstream, beta, names[0])
	var limited *usageLimited
	rateLimited := errors.As(poll.err, &limited)
	if poll.err != nil && !rateLimited {
		http.Error(w, "ccx: "+poll.err.Error(), http.StatusBadGateway)
		return
	}
	if len(poll.body) == 0 {
		secs := max(int(time.Until(limited.until).Seconds()), 1)
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		http.Error(w, "ccx: "+poll.err.Error(), http.StatusTooManyRequests)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(poll.body)
}

// requestModel pulls the model an inbound request names, so ccx usage can show
// what Claude Code actually put on the wire rather than what its picker claims.
func requestModel(body []byte) string {
	var v struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(body, &v)
	return v.Model
}

// requestStream reports whether an inbound request asked for a streamed reply,
// so the proxy only holds and re-frames requests it can keep alive.
func requestStream(body []byte) bool {
	var v struct {
		Stream bool `json:"stream"`
	}
	_ = json.Unmarshal(body, &v)
	return v.Stream
}

func mergeBeta(existing, add string) string {
	if add == "" {
		return existing
	}
	for _, part := range strings.Split(existing, ",") {
		if strings.TrimSpace(part) == add {
			return existing
		}
	}
	if existing == "" {
		return add
	}
	return existing + "," + add
}
