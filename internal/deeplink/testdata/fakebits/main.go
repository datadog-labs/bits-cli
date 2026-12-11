//go:build windows

// Command fakebits stands in for bits as the link handler in
// TestInstallHandlerOpensLinks and reports how Windows started it.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"

	"golang.org/x/sys/windows"
)

// reportAddr is the test's listener, set with -ldflags -X.
var reportAddr string

type report struct {
	Args        []string `json:"args"`
	CommandLine string   `json:"command_line"`
	PID         int      `json:"pid"`
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() (err error) {
	conn, err := net.Dial("tcp", reportAddr)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, conn.Close()) }()
	r := report{
		Args:        os.Args,
		CommandLine: windows.UTF16PtrToString(windows.GetCommandLine()),
		PID:         os.Getpid(),
	}
	if err := json.NewEncoder(conn).Encode(r); err != nil {
		return err
	}
	// Exiting only after the test hangs up lets it open this process before
	// its ID can be reused.
	_, err = io.Copy(io.Discard, conn)
	return err
}
