//go:build windows

package cmd

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

var getConsoleProcessListProc = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetConsoleProcessList")

// isTransientConsole reports whether bits is the sole process attached to an
// interactive console window (for example when a browser or Explorer opens a
// datadog-bits-cli:// link directly), meaning the window closes on exit.
var isTransientConsole = func() bool {
	var mode uint32
	if err := windows.GetConsoleMode(windows.Handle(os.Stdin.Fd()), &mode); err != nil {
		return false
	}
	if err := windows.GetConsoleMode(windows.Handle(os.Stderr.Fd()), &mode); err != nil {
		return false
	}
	if err := getConsoleProcessListProc.Find(); err != nil {
		return false
	}
	var pids [2]uint32
	n, _, callErr := getConsoleProcessListProc.Call(uintptr(unsafe.Pointer(&pids[0])), uintptr(len(pids)))
	if n == 0 && callErr != nil {
		return false
	}
	return n == 1
}
