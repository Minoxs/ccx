package main

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// pinState names an account the proxy favors until a usage window resets.
// Until stays zero while that reset is unknown and the proxy pins it from the
// first response the account answers
type pinState struct {
	Name  string    `json:"name"`
	Until time.Time `json:"until,omitzero"`
}

func (b pinState) live(now time.Time) bool {
	return b.Until.IsZero() || b.Until.After(now)
}

func (p paths) burnFile() string { return filepath.Join(p.claudeDir, "switcher", "burn.json") }

func readPin(path string) (pinState, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return pinState{}, false
	}
	var b pinState
	if err := json.Unmarshal(data, &b); err != nil {
		return pinState{}, false
	}
	return b, b.Name != ""
}

// writePin stores one pin, or the list of them that makes up a burn
func writePin(path string, pin any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(pin)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

// dropPin removes the pin when it names the account
func dropPin(path, name string) error {
	b, ok := readPin(path)
	if !ok || b.Name != name {
		return nil
	}
	return os.Remove(path)
}

// weekReset reads the account's upcoming weekly reset from a snapshot. A reset
// already in the past belongs to a finished week and says nothing about the
// current one.
func weekReset(snap usageSnapshot, now time.Time) (time.Time, bool) {
	reset, ok := parseReset(snap.Headers["anthropic-ratelimit-unified-7d-reset"], now)
	if !ok || !reset.After(now) {
		return time.Time{}, false
	}
	return reset, true
}

// liveBurns lists the burns whose week has not reset, in the order to spend
// them
func (p paths) liveBurns(now time.Time) []pinState {
	data, err := os.ReadFile(p.burnFile())
	if err != nil {
		return nil
	}
	var burns []pinState
	if err := json.Unmarshal(data, &burns); err != nil {
		return nil
	}
	return slices.DeleteFunc(burns, func(b pinState) bool { return !b.live(now) })
}

// burning names the accounts to spend first, in order
func (p paths) burning(now time.Time) []string {
	var names []string
	for _, b := range p.liveBurns(now) {
		names = append(names, b.Name)
	}
	return names
}

func (p paths) dropBurn(name string) error {
	burns := p.liveBurns(time.Now())
	left := slices.DeleteFunc(slices.Clone(burns), func(b pinState) bool { return b.Name == name })
	if len(left) == len(burns) {
		return nil
	}
	return writePin(p.burnFile(), left)
}

// pinBurn fixes the burn's end at the weekly reset the account just reported.
// Pinning once matters: the header rolls forward to next week the moment this
// one resets, so re-reading it would keep the burn alive forever.
func (m *manager) pinBurn(account string, snap usageSnapshot) {
	// Accounts answering at the same time rewrite the same list
	m.burnMu.Lock()
	defer m.burnMu.Unlock()

	burns := m.p.liveBurns(snap.ObservedAt)
	i := slices.IndexFunc(burns, func(b pinState) bool { return b.Name == account })
	if i < 0 {
		return
	}
	if !burns[i].Until.IsZero() {
		return
	}
	reset, ok := weekReset(snap, snap.ObservedAt)
	if !ok {
		return
	}
	burns[i].Until = reset
	if err := writePin(m.p.burnFile(), burns); err != nil {
		log.Printf("burn %s: %v", account, err)
		return
	}
	log.Printf("burn: %s until %s", account, reset.Format(time.RFC3339))
}

func cmdBurn(p paths, args []string) error {
	now := time.Now()
	if len(args) == 0 {
		printBurns(p.liveBurns(now), now)
		return nil
	}
	if args[0] == "--off" {
		if err := os.Remove(p.burnFile()); err != nil && !os.IsNotExist(err) {
			return err
		}
		fmt.Println("not burning")
		return nil
	}

	profs, err := p.readProfiles(args)
	if err != nil {
		return err
	}
	snaps := p.readSnapshots()
	var burns []pinState
	for _, prof := range profs {
		if prof.Inactive {
			return fmt.Errorf("%s is inactive; run: ccx enable %s", prof.Name, prof.Name)
		}
		if slices.ContainsFunc(burns, func(b pinState) bool { return b.Name == prof.Name }) {
			continue
		}
		b := pinState{Name: prof.Name}
		b.Until, _ = weekReset(snaps[prof.Name], now)
		burns = append(burns, b)
	}
	if err := writePin(p.burnFile(), burns); err != nil {
		return err
	}
	printBurns(burns, now)
	return nil
}

func printBurns(burns []pinState, now time.Time) {
	if len(burns) == 0 {
		fmt.Println("not burning")
		return
	}
	for _, b := range burns {
		fmt.Println(burnLine(b, now))
	}
}

func burnLine(b pinState, now time.Time) string {
	if b.Until.IsZero() {
		return fmt.Sprintf("burning %s until its weekly reset", b.Name)
	}
	return fmt.Sprintf("burning %s until %s", b.Name, humanReset(b.Until, now))
}
