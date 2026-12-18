//go:build unix

package cmd

import (
	"context"
	"errors"
	"io"
	"os"
	"os/signal"
	"time"

	tea "charm.land/bubbletea/v2"
	"golang.org/x/sys/unix"
)

// foregroundPoll paces the wait for the terminal: no signal reports that fg
// handed it to a job that is already running.
const foregroundPoll = 50 * time.Millisecond

// runJob runs program once the job owns the terminal, so `bits &` starts on
// fg. SIGTSTP from outside, such as kill, goes through the same suspend as
// ctrl+z, so the terminal is released before the job stops.
func runJob(ctx context.Context, program *tea.Program) (tea.Model, error) {
	if err := awaitForeground(ctx); err != nil {
		return nil, err
	}
	// Go cannot restore SIGTSTP's default action once it is caught, so after
	// the TUI exits it is emulated for whatever runs next, such as an upgrade.
	stops := make(chan os.Signal, 1)
	signal.Notify(stops, unix.SIGTSTP)
	exited := make(chan struct{})
	go func() {
		for range stops {
			select {
			case <-exited:
				if !jobControlled() {
					continue
				}
				// Keep handling later stops even if this one fails.
				if err := unix.Kill(unix.Getpid(), unix.SIGSTOP); err != nil {
					continue
				}
			default:
				program.Send(tea.SuspendMsg{})
			}
		}
	}()
	defer close(exited)
	return program.Run()
}

// suspendJob replaces Bubble Tea's suspend, which stops the job with SIGTSTP,
// now caught by runJob, and retakes the terminal as soon as the job continues:
// after bg, that stops it again and fails on fg, leaving no input. The job
// instead keeps running in the background and retakes the terminal on fg.
func suspendJob(ctx context.Context) func(tea.Model, tea.Msg) tea.Msg {
	return func(_ tea.Model, msg tea.Msg) tea.Msg {
		if _, ok := msg.(tea.SuspendMsg); !ok {
			return msg
		}
		if owner, err := foreground(); err != nil || !owner || !jobControlled() {
			return nil
		}
		return tea.Exec(stopJob{ctx}, func(err error) tea.Msg {
			// Without the terminal the program has no input; quit, don't hang.
			if err != nil {
				return tea.QuitMsg{}
			}
			return tea.ResumeMsg{}
		})()
	}
}

// jobControlled reports whether a shell can resume the job once stopped. It
// rules out the session leader's group, as when a terminal or ssh runs bits
// directly: no shell resumes it, and the kernel spares such orphaned groups
// from SIGTSTP but not from SIGSTOP.
func jobControlled() bool {
	sid, err := unix.Getsid(0)
	return err == nil && sid != unix.Getpgrp()
}

// foreground reports whether the job owns the terminal.
func foreground() (bool, error) {
	owner, err := unix.IoctlGetInt(int(os.Stdin.Fd()), unix.TIOCGPGRP)
	return owner == unix.Getpgrp(), err
}

// awaitForeground returns once the job owns the terminal, or at once when
// there is no terminal to own.
func awaitForeground(ctx context.Context) error {
	for {
		owner, err := foreground()
		if errors.Is(err, unix.ENOTTY) || owner {
			return nil
		}
		if err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(foregroundPoll):
		}
	}
}

// stopJob stops the job like ctrl+z and returns once it owns the terminal
// again, or once bits is terminated.
type stopJob struct {
	ctx context.Context
}

func (s stopJob) Run() error {
	continued := make(chan os.Signal, 1)
	signal.Notify(continued, unix.SIGCONT)
	defer signal.Stop(continued)
	// SIGTSTP would only reach runJob.
	if err := unix.Kill(0, unix.SIGSTOP); err != nil {
		return err
	}
	<-continued
	err := awaitForeground(s.ctx)
	if s.ctx.Err() != nil {
		// Bubble Tea retakes the terminal before it exits, which from the
		// background would stop the job again instead of letting it exit.
		// NOTE: Its setup and teardown then reach whoever owns the terminal.
		signal.Ignore(unix.SIGTTOU)
	}
	return err
}

func (stopJob) SetStdin(io.Reader)  {}
func (stopJob) SetStdout(io.Writer) {}
func (stopJob) SetStderr(io.Writer) {}
