//go:build linux

package deeplink

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"time"
)

const (
	toolTimeout = 10 * time.Second
	// toolWaitDelay bounds the wait for output once a tool exited or was
	// killed: a process it started outside its process group, or one left
	// behind by a tool that exited, may hold the output pipe and would
	// otherwise delay the end of the chat.
	toolWaitDelay = time.Second
)

// runTool runs a tool and returns its standard output, which stays free of
// the warnings tools print on standard error.
func runTool(ctx context.Context, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, toolTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	// Tools such as xdg-mime are scripts that start more processes; a process
	// group lets cancellation kill them all, not only the script.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = toolWaitDelay
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		// The tool exited successfully but left processes holding its output:
		// only the exit status matters, and the processes end as they would
		// on cancellation. Linux does not reuse a group ID while a member
		// lives.
		if killErr := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); killErr != nil && !errors.Is(killErr, syscall.ESRCH) {
			return nil, fmt.Errorf("%s: %w", name, killErr)
		}
		return stdout.Bytes(), nil
	}
	if err == nil {
		return stdout.Bytes(), nil
	}
	// Tools explain a failure on standard error, but some only print usage.
	diagnostics := bytes.TrimSpace(stderr.Bytes())
	if len(diagnostics) == 0 {
		diagnostics = bytes.TrimSpace(stdout.Bytes())
	}
	if len(diagnostics) > 0 {
		return nil, fmt.Errorf("%s: %w: %s", name, err, diagnostics)
	}
	return nil, fmt.Errorf("%s: %w", name, err)
}
