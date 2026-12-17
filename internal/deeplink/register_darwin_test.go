package deeplink

import (
	"context"
	"errors"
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

func TestBuildApp(t *testing.T) {
	root := t.TempDir()
	// Quotes, guillemets and ¬ mean something to AppleScript.
	dir := filepath.Join(root, `it's "é" “q” ¬ «x»`)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "bits")
	log := exe + ".log"
	if err := os.WriteFile(exe, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$0.log\"\n"), 0o700); err != nil {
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
	for _, accepted := range []string{
		link,
		"DATADOG-BITS-CLI://OPEN?conversation=" + id,
		link + "&q=a%0Ab+c%27%24%28id%29",
	} {
		command, err := callApplet(app, "commandFor(item 2 of argv)", accepted)
		if err != nil {
			t.Fatalf("commandFor(%q): %v", accepted, err)
		}
		for _, shell := range []string{"/bin/sh", "/bin/bash", "/bin/zsh"} {
			if err := os.Remove(log); err != nil && !errors.Is(err, fs.ErrNotExist) {
				t.Fatal(err)
			}
			if out, err := exec.Command(shell, "-c", command).CombinedOutput(); err != nil {
				t.Fatalf("%s -c %q: %v: %s", shell, command, err, out)
			}
			got, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			if args := strings.Split(strings.TrimSuffix(string(got), "\n"), "\n"); !slices.Equal(args, []string{"deep-link", "--", accepted}) {
				t.Errorf("%s ran bits with %q, want deep-link -- %q", shell, args, accepted)
			}
		}
	}
	for _, rejected := range []string{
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
	} {
		if command, err := callApplet(app, "commandFor(item 2 of argv)", rejected); err == nil {
			t.Errorf("commandFor(%q) = %q, want an error", rejected, command)
		}
	}
	// A Terminal launch window is reused only for a fresh local shell.
	for _, tc := range []struct {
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
	} {
		if got, err := callApplet(app, "idleShell("+tc.procs+")"); err != nil || got != tc.want {
			t.Errorf("idleShell(%s) = %q, %v; want %s", tc.procs, got, err, tc.want)
		}
	}
	// Once bits is gone, the applet opens no terminal.
	if got, err := callApplet(app, "bitsInstalled()"); err != nil || got != "true" {
		t.Fatalf("bitsInstalled() = %q, %v; want true", got, err)
	}
	if err := os.Remove(exe); err != nil {
		t.Fatal(err)
	}
	if got, err := callApplet(app, "bitsInstalled()"); err != nil || got != "false" {
		t.Fatalf("bitsInstalled() after removing bits = %q, %v; want false", got, err)
	}
}

// The applets of terminals run with do shell script compile without the
// terminal installed. Each still refuses bad links, and the command it builds
// with AppleScript's own quoted form starts the terminal with the login
// shell command that runs bits.
func TestBuildLaunchApp(t *testing.T) {
	root := t.TempDir()
	// The paths cannot hold ', which loginParts refuses.
	dir := filepath.Join(root, `"é" “q” ¬ «x» $(id) `+"`id`")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "bits")
	loggingTool(t, exe)
	login := filepath.Join(root, "login-shell")
	loggingTool(t, login)
	ctx := context.Background()
	link := Build(Link{Conversation: id})
	for _, tc := range launches {
		script, err := handlerScript(exe, tc.terminal, login)
		if err != nil {
			t.Fatal(err)
		}
		app := filepath.Join(root, tc.terminal, appName)
		// osacompile does not create the folder it writes the applet in.
		if err := os.MkdirAll(filepath.Dir(app), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := buildApp(ctx, app, []byte(script)); err != nil {
			t.Fatalf("build the %s applet: %v", tc.terminal, err)
		}
		for _, accepted := range []string{link, link + "&q=a%0Ab+c%27%24%28id%29&q=--&q=-e"} {
			command, err := callApplet(app, "commandFor(item 2 of argv)", accepted)
			if err != nil {
				t.Fatalf("commandFor(%q): %v", accepted, err)
			}
			checkLoginCommand(t, launchCommand(t, shellLine(t, tc.terminal, command), tc.program, tc.args, login), exe, login, accepted)
		}
		for _, rejected := range []string{link + "&q=$(touch canary)", link + "&q='", link + "&q=a b", "https://open?conversation=" + id} {
			if command, err := callApplet(app, "commandFor(item 2 of argv)", rejected); err == nil {
				t.Errorf("%s commandFor(%q) = %q, want an error", tc.terminal, rejected, command)
			}
		}
	}
	// The applet falls back to Terminal when installed answers false, which
	// it must do for a missing app rather than raise an error, and, for a
	// terminal whose bundled program it runs, for a missing program.
	for _, tc := range []struct {
		terminal, id, want string
	}{
		{kitty, "com.example.none", "false"},
		{kitty, appleTerminal, "true"},
		{rex, "com.example.none", "false"},
		{rex, appleTerminal, "false"},
	} {
		app := filepath.Join(root, tc.terminal, appName)
		if got, err := callApplet(app, "installed(item 2 of argv)", tc.id); err != nil || got != tc.want {
			t.Errorf("%s installed(%q) = %q, %v; want %s", tc.terminal, tc.id, got, err, tc.want)
		}
	}
	// installed finds a bundled program that exists, here a file every
	// Terminal.app holds.
	for _, tc := range []struct{ binary, want string }{{"Contents/Info.plist", "true"}, {"Contents/MacOS/none", "false"}} {
		app := filepath.Join(root, "installed", tc.want, appName)
		if err := os.MkdirAll(filepath.Dir(app), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := buildApp(ctx, app, []byte(installedHandler(tc.binary))); err != nil {
			t.Fatal(err)
		}
		if got, err := callApplet(app, "installed(item 2 of argv)", appleTerminal); err != nil || got != tc.want {
			t.Errorf("installed(%q) with %s = %q, %v; want %s", appleTerminal, tc.binary, got, err, tc.want)
		}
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
		target, script, _, err := prepareHandler(exe, "")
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
	h := handler{prepare: prepareHandler, install: installHandler}
	for i := range 2 {
		if i > 0 {
			if err := os.RemoveAll(app); err != nil {
				t.Fatal(err)
			}
		}
		if err := ensure(context.Background(), cfg, "/usr/local/bin/bits", "", h); err != nil {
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
