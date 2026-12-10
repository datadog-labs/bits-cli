package cmd

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/deeplink"
	"github.com/datadog-labs/bits-cli/internal/tui/chat"
)

// A link comes from outside Bits, so the chat it opens must ask before running
// tools.
func TestDeepLinkStartsInManualPermissions(t *testing.T) {
	clearStagingEnv(t)
	t.Setenv("BITS_FAKE_BACKEND", "1")
	t.Setenv("DD_API_KEY", "")
	t.Setenv("DD_APP_KEY", "")
	const id = "0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0"
	store := &observedStore{err: errors.New("must not load")}
	engine, err := newEngine(context.Background(), deepLinkOptions(deeplink.Link{Conversation: id}), nil, store)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(engine.Close)
	if store.loads != 0 {
		t.Fatalf("store loads = %d, want the fake backend", store.loads)
	}
	if got := engine.PermissionsMode(); got != agent.ModeManual {
		t.Fatalf("permissions mode = %q, want %q", got, agent.ModeManual)
	}
	if got := engine.State().ConversationID; got != id {
		t.Fatalf("conversation ID = %q, want %q", got, id)
	}
}

func TestDeepLinkChangesToHomeOnlyAfterValidLink(t *testing.T) {
	start := t.TempDir()
	t.Chdir(start)
	cwd := func() string {
		t.Helper()
		dir, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		return dir
	}
	before := cwd()

	for _, link := range []string{
		"datadog-bits-cli://open?conversation=not-a-uuid",
		"datadog-bits-cli://open?conversation=0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0&cwd=relative",
		"datadog-bits-cli://open?conversation=0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0&cwd=%2Ftmp%00",
	} {
		_, _, err := executeForTest(t, []string{"deep-link", link})
		var exit *ExitError
		if !errors.As(err, &exit) || exit.Code != ExitUsage {
			t.Fatalf("deep-link %q: error = %v, want a usage error", link, err)
		}
		if got := cwd(); got != before {
			t.Fatalf("deep-link %q changed directory to %q, want %q", link, got, before)
		}
	}

	home := filepath.Join(start, "missing-home")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	_, _, err := executeForTest(t, []string{"deep-link", "datadog-bits-cli://open?conversation=0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0"})
	if err == nil || !strings.Contains(err.Error(), home) {
		t.Fatalf("error = %v, want it to name %q", err, home)
	}
	var exit *ExitError
	if errors.As(err, &exit) && exit.Code == ExitUsage {
		t.Fatalf("error = %v, want a runtime failure, not a usage error", err)
	}
}

func TestEnterLinkDirectory(t *testing.T) {
	cases := []struct {
		name string
		// cwd is the link's folder relative to the test's base; empty means none.
		cwd   string
		setup func(t *testing.T, base string)
		// dir is where the session runs, relative to base.
		dir string
		// reason explains a fallback; empty means none happened.
		reason string
	}{
		{name: "none", dir: "home"},
		{name: "folder", cwd: "project", setup: mkdir("project"), dir: "project"},
		{name: "missing", cwd: "missing", dir: "home", reason: "not found"},
		{name: "missing with a bidi override", cwd: "gone\u202eaway", dir: "home", reason: "not found"},
		{name: "file", cwd: "file", setup: func(t *testing.T, base string) {
			if err := os.WriteFile(filepath.Join(base, "file"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}, dir: "home", reason: "not a folder"},
		{name: "path through a file", cwd: filepath.Join("file", "sub"), setup: func(t *testing.T, base string) {
			if runtime.GOOS == "windows" {
				t.Skip("Windows reports a path through a file as not found")
			}
			if err := os.WriteFile(filepath.Join(base, "file"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}, dir: "home", reason: "not a folder"},
		// Opening a FIFO blocks, so this row hangs, not fails, if the type
		// check ever moves after the open.
		{name: "FIFO", cwd: "fifo", setup: func(t *testing.T, base string) {
			// Git Bash on Windows ships a mkfifo that succeeds without
			// creating anything.
			if runtime.GOOS == "windows" {
				t.Skip("Windows has no FIFOs")
			}
			if out, err := exec.Command("mkfifo", filepath.Join(base, "fifo")).CombinedOutput(); err != nil {
				t.Skipf("cannot create a FIFO: %v: %s", err, out)
			}
		}, dir: "home", reason: "not a folder"},
		{name: "symlink", cwd: "link", setup: func(t *testing.T, base string) {
			mkdir("project")(t, base)
			if err := os.Symlink(filepath.Join(base, "project"), filepath.Join(base, "link")); err != nil {
				t.Skipf("cannot create a symlink: %v", err)
			}
		}, dir: "project"},
		{name: "unreadable", cwd: "locked", setup: func(t *testing.T, base string) {
			locked := filepath.Join(base, "locked")
			mkdir("locked")(t, base)
			if err := os.Chmod(locked, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.Chmod(locked, 0o700); err != nil {
					t.Error(err)
				}
			})
			f, err := os.Open(locked)
			if err == nil {
				if err := f.Close(); err != nil {
					t.Fatal(err)
				}
				t.Skip("mode 0 does not deny reading here")
			}
		}, dir: "home", reason: "not readable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Chdir(base)
			mkdir("home")(t, base)
			t.Setenv("HOME", filepath.Join(base, "home"))
			t.Setenv("USERPROFILE", filepath.Join(base, "home"))
			if tc.setup != nil {
				tc.setup(t, base)
			}
			link := deeplink.Link{Conversation: "0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0"}
			if tc.cwd != "" {
				link.Cwd = filepath.Join(base, tc.cwd)
			}

			got, err := enterLinkDirectory(link)
			if err != nil {
				t.Fatal(err)
			}
			var want chat.Notice
			switch {
			case tc.reason != "":
				shown := strings.ReplaceAll(link.Cwd, "\u202e", "")
				want = chat.Notice{Level: chat.NoticeWarn, Text: "Could not open " + shown + " (" + tc.reason + "). This session runs in your home folder."}
			case tc.cwd != "":
				want = chat.Notice{Level: chat.NoticeInfo, Text: "Opened " + filepath.Join(base, tc.dir) + " from a link."}
			}
			if got.Level != want.Level || got.Text != want.Text {
				t.Fatalf("notice = %+v, want %+v", got, want)
			}
			dir, err := os.Getwd()
			if err != nil {
				t.Fatal(err)
			}
			if want := filepath.Join(base, tc.dir); dir != want {
				t.Fatalf("directory = %q, want %q", dir, want)
			}
		})
	}
}

func mkdir(name string) func(*testing.T, string) {
	return func(t *testing.T, base string) {
		t.Helper()
		if err := os.Mkdir(filepath.Join(base, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
}
