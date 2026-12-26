//go:build !windows

package main

import "os"

// enableTerminal reports whether stdout is a terminal that accepts escape
// sequences
func enableTerminal() bool {
	if term := os.Getenv("TERM"); term == "" || term == "dumb" {
		return false
	}
	info, err := os.Stdout.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}
