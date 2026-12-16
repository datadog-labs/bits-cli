package deeplink

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/gofrs/flock"
	"golang.org/x/sys/unix"
)

// callApplet runs call, a handler call that reads its arguments from argv
// after the script, in the compiled applet, as its open location handler does,
// without opening a terminal.
func callApplet(app, call string, args ...string) (string, error) {
	out, err := runTool(context.Background(), osascript, append([]string{
		"-e", "on run argv",
		"-e", "set theScript to load script (POSIX file (item 1 of argv))",
		"-e", "tell theScript to return " + call,
		"-e", "end run",
		filepath.Join(app, "Contents", "Resources", "Scripts", "main.scpt"),
	}, args...)...)
	return strings.TrimSuffix(string(out), "\n"), err
}

type appletResult struct {
	out string
	err error
}

// callAppletBatch loads the compiled applet once and evaluates each handler
// call in order, returning one result per call. Batching avoids paying
// osascript startup for every test case.
func callAppletBatch(app string, calls []string, args ...string) ([]appletResult, error) {
	var script strings.Builder
	script.WriteString("on run argv\n")
	script.WriteString("set theScript to load script (POSIX file (item 1 of argv))\n")
	script.WriteString("set out to {}\n")
	for _, call := range calls {
		script.WriteString("try\n")
		script.WriteString("tell theScript to set r to " + call + "\n")
		script.WriteString("set end of out to \"OK:\" & (r as text)\n")
		script.WriteString("on error errMsg\n")
		script.WriteString("set end of out to \"ERR:\" & errMsg\n")
		script.WriteString("end try\n")
	}
	script.WriteString("set AppleScript's text item delimiters to (character id 30)\n")
	script.WriteString("return out as text\n")
	script.WriteString("end run\n")

	cmdArgs := make([]string, 0, 3+len(args))
	cmdArgs = append(cmdArgs, "-e", script.String(), filepath.Join(app, "Contents", "Resources", "Scripts", "main.scpt"))
	cmdArgs = append(cmdArgs, args...)
	raw, err := runTool(context.Background(), osascript, cmdArgs...)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\x1e")
	if len(parts) != len(calls) {
		return nil, fmt.Errorf("got %d results for %d calls: %q", len(parts), len(calls), raw)
	}
	results := make([]appletResult, len(calls))
	for i, part := range parts {
		switch {
		case strings.HasPrefix(part, "OK:"):
			results[i] = appletResult{out: strings.TrimPrefix(part, "OK:")}
		case strings.HasPrefix(part, "ERR:"):
			results[i] = appletResult{err: errors.New(strings.TrimPrefix(part, "ERR:"))}
		default:
			return nil, fmt.Errorf("unexpected result %d: %q", i, part)
		}
	}
	return results, nil
}

func TestBuildApp(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	// Quotes, guillemets and ¬ mean something to AppleScript.
	dir := filepath.Join(root, `it's "é" “q” ¬ «x»`)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "bits")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"${BITS_TEST_LOG:-$0.log}\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	// NOTE: Launch Services may record this app on its own; it stays
	// launch-disabled in the temporary directory, so it never takes links,
	// and the test does not unregister a path it may not have registered.
	app := filepath.Join(root, appName)
	ctx := context.Background()
	script, err := handlerScript(exe, appleTerminal, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := buildApp(ctx, app, []byte(script)); err != nil {
		t.Fatal(err)
	}
	if _, err := runTool(ctx, "/usr/bin/plutil", "-lint", filepath.Join(app, "Contents", "Info.plist")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(app, "Contents", "MacOS", "applet")); err != nil {
		t.Fatal(err)
	}
	// Gatekeeper assesses only quarantined apps, and Bits builds the applet
	// itself, so nothing ever quarantines it.
	_, err = unix.Getxattr(app, "com.apple.quarantine", nil)
	t.Logf("getxattr com.apple.quarantine: %v", err)
	if !errors.Is(err, unix.ENOATTR) {
		t.Fatalf("getxattr com.apple.quarantine = %v, want ENOATTR", err)
	}
	out, err := exec.CommandContext(ctx, codesign, "--verify", "--deep", "--strict", "--verbose=2", app).CombinedOutput()
	t.Logf("codesign --verify: %v: %s", err, out)
	if err != nil {
		t.Fatal(err)
	}
	// An ad-hoc signature is expected to fail assessment; the log records
	// what Gatekeeper would say if the applet were ever quarantined.
	out, err = exec.CommandContext(ctx, "/usr/sbin/spctl", "--assess", "--type", "execute", "-vv", app).CombinedOutput()
	t.Logf("spctl --assess: %v: %s", err, out)

	link := Build(Link{Conversation: id})
	acceptedLinks := []string{
		link,
		"DATADOG-BITS-CLI://OPEN?conversation=" + id,
		link + "&q=a%0Ab+c%27%24%28id%29",
	}
	rejectedLinks := []string{
		link + "&q=$(touch canary)",
		link + "&q=`id`",
		link + "&q='",
		link + `&q="`,
		link + "&q=;",
		link + "&q=a\nb",
		link + "&q=a b",
		link + "&q=é",
		"https://open?conversation=" + id,
		"datadog-bits-cli:open?conversation=" + id,
	}
	// A Terminal launch window is reused only for a fresh local shell.
	idleCases := []struct {
		procs string // an AppleScript list
		want  string
	}{
		{`{"login", "-zsh"}`, "true"},
		{`{"login", "-bash"}`, "true"},
		{`{"login", "fish"}`, "true"},
		{`{"login", "zsh", "ssh"}`, "false"},
		{`{"login", "-zsh", "vim"}`, "false"},
		{`{"login"}`, "false"},
		{`{}`, "false"},
		{`{"login", "-tcsh"}`, "false"},
		{`{"login", "-"}`, "false"},
		{`{"login", "-zsh", "zsh"}`, "false"},
		{`{"login", "-bash", "sh"}`, "false"},
		{`{"-zsh"}`, "false"},
		{`{"login", "login", "-zsh"}`, "false"},
	}

	calls := make([]string, 0, len(acceptedLinks)+len(rejectedLinks)+len(idleCases)+1)
	args := make([]string, 0, len(acceptedLinks)+len(rejectedLinks))
	for _, accepted := range acceptedLinks {
		args = append(args, accepted)
		calls = append(calls, fmt.Sprintf("commandFor(item %d of argv)", len(args)+1))
	}
	for _, rejected := range rejectedLinks {
		args = append(args, rejected)
		calls = append(calls, fmt.Sprintf("commandFor(item %d of argv)", len(args)+1))
	}
	for _, tc := range idleCases {
		calls = append(calls, "idleShell("+tc.procs+")")
	}
	calls = append(calls, "bitsInstalled()")

	results, err := callAppletBatch(app, calls, args...)
	if err != nil {
		t.Fatalf("callAppletBatch: %v", err)
	}

	idx := 0
	commands := make([]string, len(acceptedLinks))
	for i, accepted := range acceptedLinks {
		res := results[idx]
		idx++
		if res.err != nil {
			t.Fatalf("commandFor(%q): %v", accepted, res.err)
		}
		commands[i] = res.out
	}
	for _, rejected := range rejectedLinks {
		res := results[idx]
		idx++
		if res.err == nil {
			t.Errorf("commandFor(%q) = %q, want an error", rejected, res.out)
		}
	}
	for _, tc := range idleCases {
		res := results[idx]
		idx++
		if res.err != nil || res.out != tc.want {
			t.Errorf("idleShell(%s) = %q, %v; want %s", tc.procs, res.out, res.err, tc.want)
		}
	}
	// Once bits is gone, the applet opens no terminal.
	if res := results[idx]; res.err != nil || res.out != "true" {
		t.Fatalf("bitsInstalled() = %q, %v; want true", res.out, res.err)
	}

	// Non-parallel group ensures all shell subtests finish before exe is removed.
	t.Run("shells", func(t *testing.T) {
		for i, accepted := range acceptedLinks {
			command := commands[i]
			for _, shell := range []string{"/bin/sh", "/bin/bash", "/bin/zsh"} {
				t.Run(fmt.Sprintf("%d_%s", i, filepath.Base(shell)), func(t *testing.T) {
					t.Parallel()
					log := filepath.Join(t.TempDir(), "argv.log")
					cmd := exec.Command(shell, "-c", command)
					cmd.Env = append(os.Environ(), "BITS_TEST_LOG="+log)
					if out, err := cmd.CombinedOutput(); err != nil {
						t.Fatalf("%s -c %q: %v: %s", shell, command, err, out)
					}
					got, err := os.ReadFile(log)
					if err != nil {
						t.Fatal(err)
					}
					if gotArgs := strings.Split(strings.TrimSuffix(string(got), "\n"), "\n"); !slices.Equal(gotArgs, []string{"deep-link", "--", accepted}) {
						t.Errorf("%s ran bits with %q, want deep-link -- %q", shell, gotArgs, accepted)
					}
				})
			}
		}
	})

	if err := os.Remove(exe); err != nil {
		t.Fatal(err)
	}
	if got, err := callApplet(app, "bitsInstalled()"); err != nil || got != "false" {
		t.Fatalf("bitsInstalled() after removing bits = %q, %v; want false", got, err)
	}
}

// A chat with another config directory replacing the bundle holds its lock;
// this one changes nothing and retries next time, without running any tool.
func TestInstallHandlerBusyBundle(t *testing.T) {
	apps := filepath.Join(t.TempDir(), "Applications")
	if err := os.MkdirAll(apps, 0o755); err != nil {
		t.Fatal(err)
	}
	held := flock.New(filepath.Join(apps, "."+appName+".lock"))
	locked, err := held.TryLock()
	if err != nil || !locked {
		t.Fatalf("hold lock = %v, %v", locked, err)
	}
	t.Cleanup(func() {
		if err := held.Unlock(); err != nil {
			t.Error(err)
		}
	})
	app := filepath.Join(apps, appName)
	// The script never compiles: a busy bundle returns before osacompile.
	mimeDefault, err := installHandler(context.Background(), app, []byte("not AppleScript"))
	if err != nil || mimeDefault {
		t.Fatalf("installHandler = %v, %v; want false, nil", mimeDefault, err)
	}
	for _, path := range []string{app, filepath.Join(apps, "."+appName)} {
		if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("%s: %v, want nothing built", path, err)
		}
	}
}

// TestInstallHandler registers a handler in the user's Launch Services
// database, so it runs only when BITS_LAUNCH_SERVICES_TEST names a directory
// for it, as CI does. Another registered Bits handler makes it fail.
func TestInstallHandler(t *testing.T) {
	root := os.Getenv("BITS_LAUNCH_SERVICES_TEST")
	if root == "" {
		t.Skip("set BITS_LAUNCH_SERVICES_TEST to a directory outside the system temporary directory to register a handler with Launch Services; it cannot use t.TempDir")
	}
	// Launch Services flags apps in the system temporary directory
	// in-temp-dir and launch-disabled, so they never open links. Symlinks
	// such as /var to /private/var are resolved first.
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	temp, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(temp, resolved)
	if err != nil {
		t.Fatal(err)
	}
	if rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		t.Fatalf("BITS_LAUNCH_SERVICES_TEST=%s is in the system temporary directory, where Launch Services disables apps", root)
	}
	home, err := os.MkdirTemp(root, "bits-ls-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	app := filepath.Join(home, "Applications", appName)
	// Unregister before removing: Launch Services keeps a record for a path
	// that no longer exists.
	t.Cleanup(func() {
		if _, err := os.Stat(app); err == nil {
			if _, err := runTool(context.Background(), lsregister, "-u", app); err != nil {
				t.Error(err)
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			t.Error(err)
		}
		if err := os.RemoveAll(home); err != nil {
			t.Error(err)
		}
	})
	link := Build(Link{Conversation: id})
	// The second install replaces the first.
	for _, exe := range []string{"/usr/local/bin/bits", "/opt/bits/bin/bits"} {
		target, script, _, err := prepareHandler(context.Background(), exe, "")
		if err != nil {
			t.Fatal(err)
		}
		if target != app {
			t.Fatalf("target = %q, want %q", target, app)
		}
		mimeDefault, err := installHandler(context.Background(), target, script)
		if err != nil || !mimeDefault {
			out, queryErr := runTool(context.Background(), osascript, "-l", "JavaScript", "-e", handlerQuery)
			t.Logf("Launch Services opens links with %q (%v), want %q", out, queryErr, app)
			logLaunchServices(t)
			t.Fatalf("installHandler(%q) = %v, %v; want true, nil", exe, mimeDefault, err)
		}
		command, err := callApplet(app, "commandFor(item 2 of argv)", link)
		if err != nil {
			t.Fatal(err)
		}
		if want := "'" + exe + "' deep-link -- '" + link + "'"; command != want {
			t.Fatalf("installed applet runs %q, want %q", command, want)
		}
	}
	if _, err := os.Stat(filepath.Join(home, "Applications", "."+appName)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("staging app left behind: %v", err)
	}
	// An applet deleted after it registered is built again, even though the
	// stamp still matches.
	cfg := filepath.Join(home, "cfg")
	h := handler{prepare: prepareHandler, install: installHandler, present: handlerPresent}
	for i := range 2 {
		if i > 0 {
			if err := os.RemoveAll(app); err != nil {
				t.Fatal(err)
			}
		}
		if err := ensure(context.Background(), cfg, "/usr/local/bin/bits", "/usr/local/bin/bits", "", h); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(app); err != nil {
			t.Fatalf("applet after ensure %d: %v", i+1, err)
		}
		if s := loadStamp(filepath.Join(cfg, stampFile)); !s.MimeDefault || s.Target != app {
			t.Fatalf("stamp = %+v, want %s registered as the default", s, app)
		}
	}

	if records := logLaunchServices(t); !slices.ContainsFunc(records, func(r string) bool { return strings.Contains(r, app) }) {
		t.Fatalf("lsregister -dump does not list %s", app)
	}
}

func TestPrepareHandlerITerm2ContextCancellation(t *testing.T) {
	origDSCL := dscl
	t.Cleanup(func() { dscl = origDSCL })
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SHELL", "/bin/sh")

	t.Run("canceled mid-flight stops hanging dscl", func(t *testing.T) {
		dir := t.TempDir()
		started := filepath.Join(dir, "started")
		block := filepath.Join(dir, "block")
		for _, fifo := range []string{started, block} {
			if err := unix.Mkfifo(fifo, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		fakeDSCL := filepath.Join(dir, "dscl")
		script := fmt.Sprintf("#!/bin/sh\necho started > %q\nread line < %q\n", started, block)
		if err := os.WriteFile(fakeDSCL, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		dscl = fakeDSCL

		// Opened read-write, both fifos open without waiting for the script;
		// writing to started unblocks the reader goroutine if prepareHandler
		// returns early, and closing block unblocks the script on teardown.
		startedF, err := os.OpenFile(started, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		blockF, err := os.OpenFile(block, os.O_RDWR, 0)
		if err != nil {
			if closeErr := startedF.Close(); closeErr != nil {
				t.Error(closeErr)
			}
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		type result struct {
			shell string
			err   error
		}
		resCh := make(chan result, 1)
		startedCh := make(chan error, 1)
		returned := false
		startedRead := false
		defer func() {
			cancel()
			if !returned {
				<-resCh
			}
			if !startedRead {
				if _, err := startedF.Write([]byte{'\n'}); err != nil {
					t.Error(err)
				}
				if err := <-startedCh; err != nil {
					t.Error(err)
				}
			}
			if err := startedF.Close(); err != nil {
				t.Error(err)
			}
			if err := blockF.Close(); err != nil {
				t.Error(err)
			}
		}()

		go func() {
			_, _, shell, err := prepareHandler(ctx, "/usr/local/bin/bits", iTerm2)
			resCh <- result{shell: shell, err: err}
		}()
		go func() {
			var b [1]byte
			_, err := startedF.Read(b[:])
			startedCh <- err
		}()

		select {
		case err := <-startedCh:
			startedRead = true
			if err != nil {
				t.Fatalf("read started fifo: %v", err)
			}
		case res := <-resCh:
			returned = true
			t.Fatalf("prepareHandler returned (%q, %v) before fake dscl started", res.shell, res.err)
		}

		cancel()
		res := <-resCh
		returned = true
		if !errors.Is(res.err, context.Canceled) {
			t.Fatalf("prepareHandler error = %v, want context.Canceled", res.err)
		}
		if res.shell != "" {
			t.Fatalf("prepareHandler shell = %q, want empty", res.shell)
		}
	})

	t.Run("failing dscl falls back to SHELL", func(t *testing.T) {
		fakeDSCL := filepath.Join(t.TempDir(), "dscl")
		if err := os.WriteFile(fakeDSCL, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		dscl = fakeDSCL

		_, _, shell, err := prepareHandler(context.Background(), "/usr/local/bin/bits", iTerm2)
		if err != nil {
			t.Fatalf("prepareHandler error = %v, want nil", err)
		}
		if shell != "/bin/sh" {
			t.Fatalf("prepareHandler shell = %q, want /bin/sh", shell)
		}
	})

	t.Run("pre-canceled context skips dscl", func(t *testing.T) {
		dir := t.TempDir()
		invoked := filepath.Join(dir, "invoked")
		fakeDSCL := filepath.Join(dir, "dscl")
		script := fmt.Sprintf("#!/bin/sh\necho invoked > %q\necho 'UserShell: /bin/bash'\n", invoked)
		if err := os.WriteFile(fakeDSCL, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		dscl = fakeDSCL

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, _, shell, err := prepareHandler(ctx, "/usr/local/bin/bits", iTerm2)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("prepareHandler error = %v, want context.Canceled", err)
		}
		if shell != "" {
			t.Fatalf("prepareHandler shell = %q, want empty", shell)
		}
		if _, err := os.Stat(invoked); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("stat %s = %v, want fs.ErrNotExist (dscl must not run)", invoked, err)
		}
	})
}

// logLaunchServices logs, and returns, the Launch Services records that
// mention the handler's scheme, bundle id or name, with the path of each, so
// a failure shows every copy of the applet Launch Services knows.
func logLaunchServices(t *testing.T) []string {
	// The dump lists every app, which can outlast runTool's timeout.
	dump, err := exec.CommandContext(t.Context(), lsregister, "-dump").Output()
	if err != nil {
		t.Fatalf("lsregister -dump: %v", err)
	}
	// Both caps keep a dump in an unexpected format from flooding the log.
	const maxLines = 60
	var records []string
	logged, paths := 0, 0
	// Records are separated by lines of dashes.
	for record := range strings.SplitSeq(string(dump), "\n----") {
		if !strings.Contains(record, scheme) && !strings.Contains(record, bundleID) && !strings.Contains(record, strings.TrimSuffix(appName, ".app")) {
			continue
		}
		records = append(records, record)
		for line := range strings.Lines(record) {
			if strings.HasPrefix(strings.TrimSpace(line), "path:") && paths < maxLines {
				paths++
				t.Logf("record %d %s", len(records), strings.TrimSpace(line))
			}
		}
		for line := range strings.Lines(record) {
			if logged == maxLines {
				break
			}
			t.Logf("record %d | %s", len(records), strings.TrimRight(line, "\n"))
			logged++
		}
	}
	t.Logf("%d Launch Services records mention the handler", len(records))
	return records
}
