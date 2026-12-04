//go:build linux

package deeplink

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A script can leave a child holding its output, whether it is killed or
// exits; runTool must neither wait for that child nor fail a tool that worked,
// and the child ends either way.
func TestRunToolDoesNotWaitForChildren(t *testing.T) {
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		child   string // a command the script starts in the background
		then    string // what the script does once the test has the child
		cancel  bool
		wantErr bool
	}{
		{name: "cancelled", child: sleep + " 30", then: "wait", cancel: true, wantErr: true},
		// The child ignores SIGPIPE, so closing the pipe alone leaves it
		// running.
		{name: "cancelled writer", child: "( trap '' PIPE; while :; do echo x; done )", then: "wait", cancel: true, wantErr: true},
		{name: "exited", child: sleep + " 30", then: "exit 0", wantErr: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			bin := filepath.Join(root, "bin")
			if err := os.MkdirAll(bin, 0o700); err != nil {
				t.Fatal(err)
			}
			started := filepath.Join(root, "started")
			ack := filepath.Join(root, "ack")
			for _, fifo := range []string{started, ack} {
				if err := syscall.Mkfifo(fifo, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			// The child inherits only the output pipe. The script reports its
			// pid, then waits for the test to hold the child before going on.
			script := fmt.Sprintf("#!/bin/sh\n%s &\necho $! > %s\nread line < %s\n%s\n", tc.child, started, ack, tc.then)
			if err := os.WriteFile(filepath.Join(bin, "xdg-mime"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin)

			// Opened read-write, the fifo opens without a writer, and closing
			// it ends the read below if the script never writes.
			pids, err := os.OpenFile(started, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			// Holding ack read-write keeps the write below from blocking if
			// the script is killed before it opens ack; the line waits in the
			// fifo until the script reads it.
			acks, err := os.OpenFile(ack, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := acks.Close(); err != nil {
					t.Error(err)
				}
			})
			ctx, cancel := context.WithCancel(context.Background())
			result := make(chan error, 1)
			returned := false
			// On an early skip or failure, wait for runTool after cancelling,
			// so the group kill lands before the test binary can exit.
			defer func() {
				cancel()
				if !returned {
					t.Logf("runTool after the early exit: %v", <-result)
				}
			}()
			go func() {
				_, err := runTool(ctx, "xdg-mime")
				result <- err
			}()
			type child struct {
				pid int
				err error
			}
			children := make(chan child, 1)
			go func() {
				line, err := bufio.NewReader(pids).ReadString('\n')
				if err != nil {
					children <- child{err: err}
					return
				}
				pid, err := strconv.Atoi(strings.TrimSpace(line))
				children <- child{pid: pid, err: err}
			}()
			var c child
			select {
			case c = <-children:
			case err := <-result:
				returned = true
				// The script waits for the ack below, so it never got that far.
				t.Fatalf("runTool returned %v before the script started its child", errors.Join(err, pids.Close()))
			}
			if err := pids.Close(); err != nil {
				t.Fatal(err)
			}
			if c.err != nil {
				t.Fatalf("read child pid: %v", c.err)
			}
			// The child is not ours to wait for, but its pidfd becomes
			// readable once it exits, and it never names another process.
			pidfd, err := unix.PidfdOpen(c.pid, 0)
			if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) {
				t.Skipf("pidfds unavailable: %v", err)
			}
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := unix.PidfdSendSignal(pidfd, unix.SIGKILL, nil, 0); err != nil && !errors.Is(err, unix.ESRCH) {
					t.Error(err)
				}
				if err := unix.Close(pidfd); err != nil {
					t.Error(err)
				}
			})
			if _, err := acks.WriteString("\n"); err != nil {
				t.Fatal(err)
			}

			begin := time.Now()
			if tc.cancel {
				cancel()
			}
			err = <-result
			returned = true
			if (err != nil) != tc.wantErr {
				t.Fatalf("runTool error = %v, want error %v", err, tc.wantErr)
			}
			if elapsed := time.Since(begin); elapsed >= 10*time.Second {
				t.Fatalf("runTool returned after %v, want it bounded by the wait delay", elapsed)
			}
			fds := []unix.PollFd{{Fd: int32(pidfd), Events: unix.POLLIN}}
			n, err := unix.Poll(fds, int((5 * time.Second).Milliseconds()))
			if err != nil {
				t.Fatal(err)
			}
			if n == 0 {
				t.Fatal("the child outlived the tool")
			}
		})
	}
}
