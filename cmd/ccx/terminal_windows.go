//go:build windows

package main

import (
	"os"
	"syscall"
)

// enableTerminal prepares stdout for escape sequences and reports whether it is
// a console that accepts them
func enableTerminal() bool {
	out := syscall.Handle(os.Stdout.Fd())
	var mode uint32
	if err := syscall.GetConsoleMode(out, &mode); err != nil {
		return false
	}
	const enableVirtualTerminalProcessing = 0x0004
	setConsoleMode := syscall.NewLazyDLL("kernel32.dll").NewProc("SetConsoleMode")
	ok, _, _ := setConsoleMode.Call(uintptr(out), uintptr(mode|enableVirtualTerminalProcessing))
	return ok != 0
}
