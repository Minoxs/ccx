package main

import (
	"fmt"
	"maps"
	"math"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// livePoll is how often each account's usage is queried. The endpoint rate
// limits frequent callers, and forwarded responses already keep the 5h and 7d
// windows of a busy account current
const livePoll = 10 * time.Minute

const barWidth = 30

const tokenHours = 24

const (
	// Autowrap is off so a line wider than the terminal is cut instead of
	// pushing the rows below it down
	enterScreen = "\x1b[?1049h\x1b[?25l\x1b[?7l"
	leaveScreen = "\x1b[?7h\x1b[?25h\x1b[?1049l"

	styleReset  = "\x1b[0m"
	styleBold   = "\x1b[1m"
	styleDim    = "\x1b[90m"
	styleRed    = "\x1b[31m"
	styleGreen  = "\x1b[32m"
	styleYellow = "\x1b[33m"
	styleCyan   = "\x1b[36m"
)

// livePolled is the outcome of an account's latest usage query. Windows keep
// their last good values when a query fails
type livePolled struct {
	tried   time.Time
	fetched time.Time
	windows map[string]liveWindow
	err     error
}

type dashboard struct {
	mgr      *manager
	upstream *url.URL
	beta     string
	addr     string

	mu    sync.Mutex
	polls map[string]livePolled
}

func newDashboard(mgr *manager, upstream *url.URL, beta, addr string) *dashboard {
	return &dashboard{mgr: mgr, upstream: upstream, beta: beta, addr: addr, polls: map[string]livePolled{}}
}

// run draws until the server stops or the user interrupts it, then gives the
// terminal back as it was
func (d *dashboard) run(served <-chan error) error {
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	fmt.Print(enterScreen)
	defer fmt.Print(leaveScreen)

	go d.pollLoop()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		d.draw(time.Now())
		select {
		case err := <-served:
			return err
		case <-stop:
			return nil
		case <-tick.C:
		}
	}
}

func (d *dashboard) pollLoop() {
	for {
		d.pollDue()
		time.Sleep(time.Second)
	}
}

func (d *dashboard) pollDue() {
	profs, err := d.mgr.p.usableProfiles()
	if err != nil {
		return
	}
	for _, prof := range profs {
		poll := d.polled(prof.Name)
		if time.Since(poll.tried) < livePoll {
			continue
		}
		windows, err := d.mgr.liveUsage(d.upstream, d.beta, prof.Name)
		poll.tried = time.Now()
		poll.err = err
		if err == nil {
			poll.fetched = poll.tried
			poll.windows = windows
		}
		d.mu.Lock()
		d.polls[prof.Name] = poll
		d.mu.Unlock()
	}
}

func (d *dashboard) polled(name string) livePolled {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.polls[name]
}

func (d *dashboard) draw(now time.Time) {
	profs, err := d.mgr.p.listProfiles()
	if err != nil {
		return
	}
	lines := []string{
		styleBold + "ccx" + styleReset + "  " + styleDim + "http://" + d.addr + "  " + now.Format("15:04:05") + styleReset,
	}
	if len(profs) == 0 {
		lines = append(lines, "", "no saved accounts. run: ccx add <name>")
	}
	serving := d.mgr.servingName()
	burning := d.mgr.burning(now)
	for _, prof := range profs {
		lines = append(lines, "")
		lines = append(lines, d.accountLines(prof, serving, burning, now)...)
	}
	lines = append(lines, "")
	lines = append(lines, d.tokenLines(now)...)

	// Rows are addressed absolutely because a newline on the last row would
	// scroll the top of the screen away
	var frame strings.Builder
	for i, line := range lines {
		fmt.Fprintf(&frame, "\x1b[%d;1H\x1b[K%s", i+1, line)
	}
	fmt.Fprintf(&frame, "\x1b[%d;1H\x1b[J", len(lines)+1)
	fmt.Print(frame.String())
}

func (d *dashboard) tokenLines(now time.Time) []string {
	hours, total := d.mgr.tokens.recent(now, tokenHours)
	var day int64
	for _, n := range hours {
		day += n
	}
	title := fmt.Sprintf("  %stokens%s  %dh %s  all time %s", styleBold, styleReset, tokenHours, compactCount(day), compactCount(total))
	first := now.Add(-(tokenHours - 1) * time.Hour).Format("15:00")
	return append([]string{title}, columnChart(hours, 4, first, "now")...)
}

func (d *dashboard) accountLines(prof Profile, serving, burning string, now time.Time) []string {
	if prof.Inactive {
		return []string{styleDim + "  " + prof.Name + "  " + prof.Email + "  inactive" + styleReset}
	}
	snap, _ := d.mgr.usageSnapshot(prof.Name)
	poll := d.polled(prof.Name)

	title := "  "
	if prof.Name == serving {
		title = styleCyan + "● " + styleReset
	}
	title += styleBold + prof.Name + styleReset + "  " + styleDim + prof.Email + styleReset
	if prof.Name == serving {
		title += styleCyan + "  in use" + styleReset
	}
	if prof.Name == burning {
		title += styleYellow + "  burning" + styleReset
	}
	if snap.Model != "" {
		title += styleDim + "  " + snap.Model
		if snap.Context1M {
			title += " (1M)"
		}
		title += styleReset
	}
	lines := []string{title}

	windows := currentWindows(poll, snap, now)
	for _, key := range slices.Sorted(maps.Keys(windows)) {
		lines = append(lines, windowLine(windowLabel.Replace(key), windows[key], now))
	}
	if len(windows) == 0 && poll.tried.IsZero() {
		lines = append(lines, styleDim+"  loading"+styleReset)
	}
	if poll.err != nil {
		reason := strings.Join(strings.Fields(poll.err.Error()), " ")
		lines = append(lines, styleRed+"  live query failed: "+reason+styleReset)
	}
	if t, ok := d.mgr.nextPrime(prof.Name, now); ok {
		lines = append(lines, styleDim+fmt.Sprintf("  %-16s %s", "next prime", humanReset(t, now))+styleReset)
	}
	if t, ok := refreshDeadline(prof); ok && t.Sub(now) < loginWarning {
		state := "expires in " + shortDur(t.Sub(now))
		if !t.After(now) {
			state = "expired"
		}
		lines = append(lines, styleRed+fmt.Sprintf("  %-16s %s, run: ccx login %s", "refresh token", state, prof.Name)+styleReset)
	}
	return lines
}

// currentWindows merges the latest usage query with the rate-limit headers of
// the account's last response, whichever is newer
func currentWindows(poll livePolled, snap usageSnapshot, now time.Time) map[string]liveWindow {
	windows := map[string]liveWindow{}
	maps.Copy(windows, poll.windows)
	if snap.ObservedAt.After(poll.fetched) {
		for claim, key := range map[string]string{"5h": "five_hour", "7d": "seven_day"} {
			if w, ok := headerWindow(snap, claim); ok {
				windows[key] = w
			}
		}
	}
	for key, w := range windows {
		if w.ResetsAt != nil && !w.ResetsAt.After(now) {
			windows[key] = liveWindow{}
		}
	}
	return windows
}

func headerWindow(snap usageSnapshot, claim string) (liveWindow, bool) {
	prefix := "anthropic-ratelimit-unified-" + claim
	used, err := strconv.ParseFloat(snap.Headers[prefix+"-utilization"], 64)
	if err != nil {
		return liveWindow{}, false
	}
	reset, ok := parseReset(snap.Headers[prefix+"-reset"], snap.ObservedAt)
	if !ok {
		return liveWindow{}, false
	}
	// Headers report a fraction where the usage endpoint reports a percentage
	return liveWindow{Utilization: used * 100, ResetsAt: &reset}, true
}

func windowLine(label string, w liveWindow, now time.Time) string {
	reset := "no window"
	if w.ResetsAt != nil {
		reset = "resets " + humanReset(*w.ResetsAt, now)
	}
	return fmt.Sprintf("  %-16s %s %3.0f%%  %s", label, usageBar(w.Utilization), w.Utilization, styleDim+reset+styleReset)
}

func usageBar(percent float64) string {
	filled := int(math.Round(percent / 100 * barWidth))
	if percent > 0 {
		filled = max(filled, 1)
	}
	filled = min(max(filled, 0), barWidth)

	color := styleGreen
	if percent >= 70 {
		color = styleYellow
	}
	if percent >= 90 {
		color = styleRed
	}
	return color + strings.Repeat("█", filled) + styleDim + strings.Repeat("░", barWidth-filled) + styleReset
}
