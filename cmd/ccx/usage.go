package main

import (
	"encoding/json"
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

var liveClient = &http.Client{Timeout: 10 * time.Second}

// liveWindow is one rate-limit window as the OAuth usage endpoint reports it.
type liveWindow struct {
	Utilization float64    `json:"utilization"`
	ResetsAt    *time.Time `json:"resets_at"`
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
func fetchLive(upstream *url.URL, beta, token string) (map[string]liveWindow, error) {
	req, err := http.NewRequest(http.MethodGet, upstream.JoinPath(usagePath).String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("anthropic-beta", beta)
	req.Header.Set("Accept", "application/json")

	resp, err := liveClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, fmt.Errorf("usage endpoint: %w", errUnauthorized)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("usage endpoint %d: %s", resp.StatusCode, strings.TrimSpace(string(data[:min(len(data), 200)])))
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, fmt.Errorf("decode usage: %w", err)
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
		return nil, fmt.Errorf("usage endpoint returned no windows")
	}
	return out, nil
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
	return fetchLive(upstream, beta, creds.AccessToken)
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
