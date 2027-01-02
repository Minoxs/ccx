package main

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// primeWindow is the length of the subscription usage window autostart keeps
// alive on each account. Anthropic resets the unified limit five hours after a
// window's first request.
const primeWindow = 5 * time.Hour

// autostartRetryGap bounds how often a single account is primed, so an account
// whose prime keeps failing is retried on a slow cadence instead of every tick.
const autostartRetryGap = 10 * time.Minute

// primeBody is a minimal Claude Code request. Subscription OAuth rejects a
// request whose first system block is not the Claude Code identifier, so the
// prime carries it verbatim and asks for a one-word reply.
const primeBody = `{"model":"claude-haiku-4-5","max_tokens":5,"system":[{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude."}],"messages":[{"role":"user","content":"emit hi and stop"}]}`

// runAutostart keeps every account's usage window running, with the resets of
// the accounts being spent spread evenly across the window
func (m *manager) runAutostart(upstream *url.URL, beta string) {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	m.autostartTick(upstream, beta)
	for range tick.C {
		m.autostartTick(upstream, beta)
	}
}

func (m *manager) autostartTick(upstream *url.URL, beta string) {
	profs, err := m.p.usableProfiles()
	if err != nil || len(profs) == 0 {
		return
	}
	now := time.Now()
	m.followSoonest(now)
	for _, group := range m.primeGroups(profs, now) {
		for _, name := range group.names {
			if m.windowRunning(name, now) {
				continue
			}
			if m.primeDue(group, now).After(now) {
				break
			}
			if !m.shouldPrime(name, now) {
				continue
			}
			if err := m.prime(upstream, beta, name); err != nil {
				log.Printf("prime %s: %v", name, err)
			}
		}
	}
}

// primeGroup is a set of accounts whose windows open at least gap after the
// latest window opened by any account in behind
type primeGroup struct {
	names  []string
	behind []string
	gap    time.Duration
}

// primeGroups spaces the accounts being spent evenly across the window. During a
// burn those are the burning ones, and the others open in between them
func (m *manager) primeGroups(profs []Profile, now time.Time) []primeGroup {
	order := m.resetOrder(profs, now)
	burning := m.p.burning(now)
	var burns, others []string
	for _, name := range order {
		if slices.Contains(burning, name) {
			burns = append(burns, name)
			continue
		}
		others = append(others, name)
	}
	if len(burns) == 0 {
		return []primeGroup{{names: order, behind: order, gap: primeWindow / time.Duration(len(order))}}
	}
	gap := primeWindow / time.Duration(len(burns))
	perGap := (len(others) + len(burns) - 1) / len(burns)
	return []primeGroup{
		{names: burns, behind: burns, gap: gap},
		{names: others, behind: order, gap: gap / time.Duration(perGap+1)},
	}
}

// primeDue is when the group may open its next window. Waiting for the gap even
// with a closed account is what evens out windows that opened too close together
func (m *manager) primeDue(group primeGroup, now time.Time) time.Time {
	due := now
	var latest time.Time
	for _, name := range group.behind {
		reset, ok := m.windowReset(name, now)
		if !ok || !reset.After(now) {
			continue
		}
		if start := reset.Add(-primeWindow); start.After(latest) {
			latest = start
			due = start.Add(group.gap)
		}
	}
	return due
}

// windowRunning reports whether the account's usage window is still open, read
// from the reset header its last response carried.
func (m *manager) windowRunning(name string, now time.Time) bool {
	reset, ok := m.windowReset(name, now)
	return ok && reset.After(now)
}

func (m *manager) windowReset(name string, now time.Time) (time.Time, bool) {
	snap, ok := m.usageSnapshot(name)
	if !ok {
		return time.Time{}, false
	}
	return parseReset(snap.Headers["anthropic-ratelimit-unified-5h-reset"], now)
}

// pickSoonest returns the account whose open 5h window resets soonest and is
// not already at its limit, so the proxy spends the budget nearest to expiring
// before it is lost. It returns "" when no open window qualifies.
func (m *manager) pickSoonest(now time.Time) string {
	profs, err := m.p.usableProfiles()
	if err != nil {
		return ""
	}
	best := ""
	var bestReset time.Time
	for _, prof := range profs {
		snap, ok := m.usageSnapshot(prof.Name)
		if !ok {
			continue
		}
		if snap.Headers["anthropic-ratelimit-unified-5h-status"] == "rejected" {
			continue
		}
		reset, ok := parseReset(snap.Headers["anthropic-ratelimit-unified-5h-reset"], now)
		if !ok || !reset.After(now) {
			continue
		}
		if best == "" || reset.Before(bestReset) {
			best, bestReset = prof.Name, reset
		}
	}
	return best
}

// followSoonest keeps the selection on the open window nearest to reset, unless
// ccx use holds an account. It must run before autostart primes, or a closed
// selection would get a fresh window and stay selected while another account's
// budget expires unused
func (m *manager) followSoonest(now time.Time) {
	name := m.holding(now)
	if name == "" {
		name = m.pickSoonest(now)
	}
	if name == "" {
		return
	}
	active := m.activeName()
	if name == active {
		return
	}
	if err := m.switchTo(name); err != nil {
		log.Printf("follow soonest %s: %v", name, err)
		return
	}
	log.Printf("selected %s over %s", name, active)
}

// shouldPrime records an attempt and reports whether the retry gap has elapsed,
// so a failing prime does not repeat every tick.
func (m *manager) shouldPrime(name string, now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if last, ok := m.primeAttempt[name]; ok && now.Sub(last) < autostartRetryGap {
		return false
	}
	m.primeAttempt[name] = now
	return true
}

// prime sends one minimal request on the account to open its usage window,
// recording the rate-limit headers it comes back with.
func (m *manager) prime(upstream *url.URL, beta, name string) error {
	token, err := m.tokenFor(name)
	if err != nil {
		return err
	}
	body := []byte(primeBody)
	req, err := http.NewRequest(http.MethodPost, upstream.String()+messagesPath, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("anthropic-version", "2023-06-01")

	resp, err := m.roundTrip(name, token, req, body, upstream, beta)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	m.recordUsage(name, requestModel(body), false, resp.Header)
	if resp.StatusCode == http.StatusTooManyRequests {
		m.markLimited(name, resetAfter(resp))
		return nil
	}
	if orgDenied(resp) {
		m.markInactive(name)
		return nil
	}
	payload, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 400 {
		return fmt.Errorf("upstream %s: %s", resp.Status, strings.TrimSpace(string(payload)))
	}
	return nil
}

// nextPrime estimates when autostart will next prime the account. It reports
// false when autostart is off, so callers can tell "not scheduled" from "due".
func (m *manager) nextPrime(name string, now time.Time) (time.Time, bool) {
	if !m.autostart {
		return time.Time{}, false
	}
	profs, err := m.p.usableProfiles()
	if err != nil || len(profs) == 0 {
		return time.Time{}, false
	}
	// An open window is never reprimed, so the soonest a prime can land is when
	// it closes
	if reset, ok := m.windowReset(name, now); ok && reset.After(now) {
		return reset, true
	}
	for _, group := range m.primeGroups(profs, now) {
		if !slices.Contains(group.names, name) {
			continue
		}
		at := m.primeDue(group, now)
		if at.Before(now) {
			at = now
		}
		for _, ahead := range group.names {
			if ahead == name {
				return at, true
			}
			if !m.windowRunning(ahead, now) {
				at = at.Add(group.gap)
			}
		}
	}
	return time.Time{}, false
}

// resetOrder puts the active account first, then open windows by reset, then
// closed ones by name
func (m *manager) resetOrder(profs []Profile, now time.Time) []string {
	active := m.activeName()
	names := make([]string, 0, len(profs))
	if hasProfile(profs, active) {
		names = append(names, active)
	}
	rest := len(names)
	resets := map[string]time.Time{}
	for _, prof := range profs {
		if prof.Name == active {
			continue
		}
		names = append(names, prof.Name)
		if reset, ok := m.windowReset(prof.Name, now); ok && reset.After(now) {
			resets[prof.Name] = reset
		}
	}
	slices.SortStableFunc(names[rest:], func(a, b string) int {
		ra, aOpen := resets[a]
		rb, bOpen := resets[b]
		if aOpen != bOpen {
			if aOpen {
				return -1
			}
			return 1
		}
		return ra.Compare(rb)
	})
	return names
}
