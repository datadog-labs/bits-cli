package deeplink

import (
	"bufio"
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
	}
	for _, tc := range cases {
		got, err := execArg(tc.path)
		if err != nil || got != tc.want {
			t.Errorf("execArg(%q) = %q, %v; want %q", tc.path, got, err, tc.want)
		}
	}
	for _, path := range []string{"/opt/a\nb/bits", "/opt/a\tb/bits", "/opt/\xff/bits", "/opt/100%/bits", "/opt/pct%u/bits"} {
		if got, err := execArg(path); err == nil {
			t.Errorf("execArg(%q) = %q, want an error", path, got)
		}
	}
}

func TestInstallHandler(t *testing.T) {
	const exe = "/usr/local/bin/bits"
	cases := []struct {
		name        string
		tools       map[string]int // installed tool and its exit status
		relativeXDG bool
		wantMime    bool
		wantErr     string
		wantArgs    func(apps string) []string
	}{
		{
			name:     "both tools",
			tools:    map[string]int{"xdg-mime": 0, "update-desktop-database": 0},
			wantMime: true,
			wantArgs: func(apps string) []string {
				return []string{
					"xdg-mime", "default", desktopFile, "x-scheme-handler/datadog-bits-cli",
					"update-desktop-database", apps,
				}
			},
		},
		{name: "no tools", wantMime: false},
		{name: "only xdg-mime", tools: map[string]int{"xdg-mime": 0}, wantMime: true},
		{name: "xdg-mime fails", tools: map[string]int{"xdg-mime": 1, "update-desktop-database": 0}, wantErr: "xdg-mime"},
		{name: "relative XDG_DATA_HOME", relativeXDG: true, wantMime: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			home := filepath.Join(root, "home")
			bin := filepath.Join(root, "bin")
			log := filepath.Join(root, "argv.log")
			if err := os.MkdirAll(bin, 0o700); err != nil {
				t.Fatal(err)
			}
			for name, status := range tc.tools {
				script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' %s \"$@\" >> %s\nexit %d\n", name, log, status)
				if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", bin)
			t.Setenv("HOME", home)
			apps := filepath.Join(root, "data", "applications")
			t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
			if tc.relativeXDG {
				t.Setenv("XDG_DATA_HOME", "relative/data")
				apps = filepath.Join(home, ".local", "share", "applications")
			}

			mime, err := installHandler(context.Background(), exe)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("installHandler error = %v, want it to mention %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || mime != tc.wantMime {
				t.Fatalf("installHandler = %v, %v; want %v, nil", mime, err, tc.wantMime)
			}
			got, err := os.ReadFile(filepath.Join(apps, desktopFile))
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

// A script can leave a child holding its output, whether it is killed or
// exits; runTool must neither wait for that child nor fail a tool that worked.
func TestRunToolDoesNotWaitForChildren(t *testing.T) {
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		then    string // what the script does after starting the child
		cancel  bool
		wantErr bool
	}{
		{name: "cancelled", then: "wait", cancel: true, wantErr: true},
		{name: "exited", then: "exit 0", wantErr: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			bin := filepath.Join(root, "bin")
			if err := os.MkdirAll(bin, 0o700); err != nil {
				t.Fatal(err)
			}
			started := filepath.Join(root, "started")
			if err := syscall.Mkfifo(started, 0o600); err != nil {
				t.Fatal(err)
			}
			// The child inherits only the output pipe, then the script
			// reports its pid.
			script := fmt.Sprintf("#!/bin/sh\n%s 30 &\necho $! > %s\n%s\n", sleep, started, tc.then)
			if err := os.WriteFile(filepath.Join(bin, "xdg-mime"), []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("PATH", bin)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- runTool(ctx, "xdg-mime") }()
			type child struct {
				pid int
				err error
			}
			children := make(chan child, 1)
			go func() {
				fifo, err := os.Open(started) // blocks until the script writes
				if err != nil {
					children <- child{err: err}
					return
				}
				line, err := bufio.NewReader(fifo).ReadString('\n')
				if closeErr := fifo.Close(); err == nil {
					err = closeErr
				}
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
				t.Fatalf("runTool returned %v before the script started its child", err)
			}
			if c.err != nil {
				t.Fatalf("read child pid: %v", c.err)
			}
			t.Cleanup(func() {
				if err := syscall.Kill(c.pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
					t.Error(err)
				}
			})

			begin := time.Now()
			if tc.cancel {
				cancel()
			}
			if err := <-result; (err != nil) != tc.wantErr {
				t.Fatalf("runTool error = %v, want error %v", err, tc.wantErr)
			}
			if elapsed := time.Since(begin); elapsed >= 10*time.Second {
				t.Fatalf("runTool returned after %v, want it bounded by the wait delay", elapsed)
			}
		})
	}
}
