package deeplink

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestDesktopEntry(t *testing.T) {
	got, err := desktopEntry("/opt/my apps/bits")
	if err != nil {
		t.Fatal(err)
	}
	want := `[Desktop Entry]
Type=Application
Name=Bits CLI
Exec="/opt/my apps/bits" deep-link %u
Terminal=true
NoDisplay=true
MimeType=x-scheme-handler/datadog-bits-cli;
`
	if got != want {
		t.Fatalf("desktop entry =\n%s\nwant\n%s", got, want)
	}
}

func TestExecArg(t *testing.T) {
	cases := []struct {
		path string
		want string
	}{
		{`/usr/local/bin/bits`, `/usr/local/bin/bits`},
		{`/opt/my apps/bits`, `"/opt/my apps/bits"`},
		{`/opt/a"b/bits`, `"/opt/a\\"b/bits"`},
		{`/opt/$HOME/bits`, `"/opt/\\$HOME/bits"`},
		{"/opt/a`id`/bits", "\"/opt/a\\\\`id\\\\`/bits\""},
		{`/opt/a\b/bits`, `"/opt/a\\\\b/bits"`},
		{`/opt/it's/bits`, `"/opt/it's/bits"`},
		{`/opt/build[1]/bits`, `"/opt/build[1]/bits"`},
		{`/opt/{a,b}/bits`, `"/opt/{a,b}/bits"`},
	}
	for _, tc := range cases {
		got, err := execArg(tc.path)
		if err != nil || got != tc.want {
			t.Errorf("execArg(%q) = %q, %v; want %q", tc.path, got, err, tc.want)
		}
	}
	// Every reserved character forces quoting.
	for _, r := range execReserved {
		path := "/opt/a" + string(r) + "b/bits"
		if got, err := execArg(path); err != nil || !strings.HasPrefix(got, `"`) {
			t.Errorf("execArg(%q) = %q, %v; want it quoted", path, got, err)
		}
	}
	for _, path := range []string{"/opt/a\nb/bits", "/opt/a\tb/bits", "/opt/\xff/bits", "/opt/100%/bits", "/opt/pct%u/bits", "/opt/a=b/bits"} {
		if got, err := execArg(path); err == nil {
			t.Errorf("execArg(%q) = %q, want an error", path, got)
		}
	}
}

// fakeTool is a tool script that logs its arguments, prints stderr on
// standard error, and exits with status, except for xdg-mime query, which it
// answers with query and queryStatus.
type fakeTool struct {
	status      int
	stderr      string
	query       string
	queryStatus int
}

// installTools puts tools on a PATH of their own, logging to the returned
// file.
func installTools(t *testing.T, tools map[string]fakeTool) string {
	t.Helper()
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	log := filepath.Join(root, "argv.log")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, tool := range tools {
		script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' %s \"$@\" >> %s\nprintf '%%s' '%s' >&2\nif [ \"$1\" = query ]; then printf '%%s\\n' '%s'; exit %d; fi\nexit %d\n",
			name, log, tool.stderr, tool.query, tool.queryStatus, tool.status)
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	return log
}

// workingTools set the default as asked.
var workingTools = map[string]fakeTool{
	"xdg-mime":                {query: desktopFile},
	"update-desktop-database": {},
}

func TestInstallHandler(t *testing.T) {
	const exe = "/usr/local/bin/bits"
	cases := []struct {
		name        string
		tools       map[string]fakeTool
		relativeXDG bool
		wantMime    bool
		wantErr     string
		wantArgs    func(apps string) []string
	}{
		{
			name:     "both tools",
			tools:    workingTools,
			wantMime: true,
			wantArgs: func(apps string) []string {
				return []string{
					"xdg-mime", "default", desktopFile, "x-scheme-handler/datadog-bits-cli",
					"update-desktop-database", apps,
					"xdg-mime", "query", "default", "x-scheme-handler/datadog-bits-cli",
				}
			},
		},
		{name: "no tools", wantMime: false},
		{name: "only xdg-mime", tools: map[string]fakeTool{"xdg-mime": {query: desktopFile}}, wantMime: true},
		{name: "default not applied", tools: map[string]fakeTool{"xdg-mime": {query: "other.desktop"}}, wantMime: false},
		{name: "no default", tools: map[string]fakeTool{"xdg-mime": {}}, wantMime: false},
		{name: "query fails", tools: map[string]fakeTool{"xdg-mime": {query: desktopFile, queryStatus: 4}}, wantMime: false},
		{name: "query warns", tools: map[string]fakeTool{"xdg-mime": {query: desktopFile, stderr: "warning: deprecated"}}, wantMime: true},
		{name: "xdg-mime fails", tools: map[string]fakeTool{"xdg-mime": {status: 1, stderr: "no write access"}, "update-desktop-database": {}}, wantErr: "xdg-mime: exit status 1: no write access"},
		{
			name:    "update-desktop-database fails",
			tools:   map[string]fakeTool{"xdg-mime": {query: desktopFile}, "update-desktop-database": {status: 1, stderr: "cannot write cache"}},
			wantErr: "update-desktop-database: exit status 1: cannot write cache",
		},
		{name: "relative XDG_DATA_HOME", relativeXDG: true, wantMime: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			log := installTools(t, tc.tools)
			root := t.TempDir()
			home := filepath.Join(root, "home")
			t.Setenv("HOME", home)
			apps := filepath.Join(root, "data", "applications")
			t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
			if tc.relativeXDG {
				t.Setenv("XDG_DATA_HOME", "relative/data")
				apps = filepath.Join(home, ".local", "share", "applications")
			}

			target, entry, err := prepareHandler(exe)
			if err != nil {
				t.Fatal(err)
			}
			if want := filepath.Join(apps, desktopFile); target != want {
				t.Fatalf("target = %q, want %q", target, want)
			}
			mime, err := installHandler(context.Background(), target, entry)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("installHandler error = %v, want it to mention %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || mime != tc.wantMime {
				t.Fatalf("installHandler = %v, %v; want %v, nil", mime, err, tc.wantMime)
			}
			got, err := os.ReadFile(target)
			if err != nil {
				t.Fatal(err)
			}
			if want := "\nExec=/usr/local/bin/bits deep-link %u\n"; !strings.Contains(string(got), want) {
				t.Fatalf("desktop file = %q, want it to contain %q", got, want)
			}
			if tc.wantArgs != nil {
				logged, err := os.ReadFile(log)
				if err != nil {
					t.Fatal(err)
				}
				if args := strings.Split(strings.TrimSuffix(string(logged), "\n"), "\n"); !slices.Equal(args, tc.wantArgs(apps)) {
					t.Fatalf("tool arguments = %q, want %q", args, tc.wantArgs(apps))
				}
			}
		})
	}
}

// A new data directory needs its own desktop entry, even for the same binary.
func TestEnsureReinstallsWhenDataDirectoryChanges(t *testing.T) {
	installTools(t, workingTools)
	dir := filepath.Join(t.TempDir(), "cfg")
	h := handler{prepare: prepareHandler, install: installHandler}
	for _, data := range []string{t.TempDir(), t.TempDir()} {
		t.Setenv("XDG_DATA_HOME", data)
		if err := ensure(context.Background(), dir, "/usr/local/bin/bits", h); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(data, "applications", desktopFile)
		if _, err := os.Stat(target); err != nil {
			t.Fatalf("desktop entry in %s: %v", data, err)
		}
		if got := loadStamp(filepath.Join(dir, stampFile)).Target; got != target {
			t.Fatalf("stamp target = %q, want %q", got, target)
		}
	}
}

// Warnings a tool prints on standard error do not hide that the default took
// effect, so the next chat has nothing to do.
func TestEnsureIgnoresToolWarnings(t *testing.T) {
	log := installTools(t, map[string]fakeTool{
		"xdg-mime":                {query: desktopFile, stderr: "warning: deprecated"},
		"update-desktop-database": {},
	})
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	dir := filepath.Join(t.TempDir(), "cfg")
	h := handler{prepare: prepareHandler, install: installHandler}
	if err := ensure(context.Background(), dir, "/usr/local/bin/bits", h); err != nil {
		t.Fatal(err)
	}
	if s := loadStamp(filepath.Join(dir, stampFile)); !s.MimeDefault {
		t.Fatalf("stamp = %+v, want the default recorded", s)
	}
	ran, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if err := ensure(context.Background(), dir, "/usr/local/bin/bits", h); err != nil {
		t.Fatal(err)
	}
	rerun, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(rerun, ran) {
		t.Fatalf("the second chat installed again, running %q", rerun[len(ran):])
	}
}

// A binary that cannot be registered leaves the entry of the one before it as
// it was, so that one need not register again, and its failure is reported
// once.
func TestEnsureUnregistrablePathKeepsEntry(t *testing.T) {
	log := installTools(t, workingTools)
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	dir := filepath.Join(t.TempDir(), "cfg")
	h := handler{prepare: prepareHandler, install: installHandler}
	if err := ensure(context.Background(), dir, "/usr/local/bin/bits", h); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(data, "applications", desktopFile)
	before, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/opt/a=b/bits", "/opt/100%/bits"} {
		if err := ensure(context.Background(), dir, path, h); err == nil {
			t.Fatalf("ensure(%q) succeeded", path)
		}
		if err := ensure(context.Background(), dir, path, h); err != nil {
			t.Fatalf("second ensure(%q) = %v, want the failure reported once", path, err)
		}
		after, err := os.ReadFile(target)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(after, before) {
			t.Fatalf("ensure(%q) changed the entry to %q", path, after)
		}
	}
	ran, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if err := ensure(context.Background(), dir, "/usr/local/bin/bits", h); err != nil {
		t.Fatal(err)
	}
	rerun, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(rerun, ran) {
		t.Fatalf("the registered binary installed again, running %q", rerun[len(ran):])
	}
}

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
