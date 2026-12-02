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
	"time"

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

func TestEnterLinkDirectoryRepo(t *testing.T) {
	earlier := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	later := earlier.Add(time.Hour)
	widgets := func(t *testing.T, base, name string, at time.Time) string {
		t.Helper()
		return rememberForTest(t, makeGitHubClone(t, filepath.Join(base, name), "git@github.com:acme/widgets.git"), at)
	}
	cases := []struct {
		name string
		// cwd is the link's folder relative to base; empty means none.
		cwd   string
		repo  string
		setup func(t *testing.T, base string)
		// dir is where the session runs, relative to base.
		dir   string
		level chat.NoticeLevel
		// text is the notice, with $B/ standing for base and a separator.
		text string
	}{
		{name: "main clone", repo: "acme/widgets", setup: func(t *testing.T, base string) {
			widgets(t, base, "main", later)
		}, dir: "main", level: chat.NoticeInfo, text: "Opened $B/main (acme/widgets) from a link."},
		{name: "main beats newer worktree", repo: "acme/widgets", setup: func(t *testing.T, base string) {
			main := widgets(t, base, "main", earlier)
			rememberForTest(t, makeWorktreeForTest(t, main, filepath.Join(base, "wt")), later)
		}, dir: "main", level: chat.NoticeInfo, text: "Opened $B/main (acme/widgets) from a link."},
		{name: "only worktree", repo: "acme/widgets", setup: func(t *testing.T, base string) {
			main := makeGitHubClone(t, filepath.Join(base, "main"), "git@github.com:acme/widgets.git")
			rememberForTest(t, makeWorktreeForTest(t, main, filepath.Join(base, "wt")), later)
		}, dir: "wt", level: chat.NoticeInfo, text: "Opened $B/wt (acme/widgets) from a link."},
		// Mode 0300 keeps the remote check working but fails enterDirectory,
		// so the next clone is tried.
		{name: "unlistable newest skipped", repo: "acme/widgets", setup: func(t *testing.T, base string) {
			widgets(t, base, "old", earlier)
			locked := widgets(t, base, "locked", later)
			if err := os.Chmod(locked, 0o300); err != nil {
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
				t.Skip("mode 0300 does not deny listing here")
			}
			if got, err := deeplink.Clones("acme/widgets"); err != nil || len(got) != 2 || got[0] != locked {
				t.Fatalf("clones = %q, %v; want %s to pass the remote check first", got, err, locked)
			}
		}, dir: "old", level: chat.NoticeInfo, text: "Opened $B/old (acme/widgets) from a link."},
		{name: "deleted skipped", repo: "acme/widgets", setup: func(t *testing.T, base string) {
			widgets(t, base, "old", earlier)
			if err := os.RemoveAll(widgets(t, base, "gone", later)); err != nil {
				t.Fatal(err)
			}
		}, dir: "old", level: chat.NoticeInfo, text: "Opened $B/old (acme/widgets) from a link."},
		{name: "uppercase remote matches", repo: "acme/widgets", setup: func(t *testing.T, base string) {
			rememberForTest(t, makeGitHubClone(t, filepath.Join(base, "main"), "https://github.com/Acme/Widgets"), later)
		}, dir: "main", level: chat.NoticeInfo, text: "Opened $B/main (acme/widgets) from a link."},
		{name: "unknown repo", repo: "acme/unknown", setup: func(t *testing.T, base string) {
			widgets(t, base, "main", later)
		}, dir: "home", level: chat.NoticeWarn, text: "No local clone of acme/unknown found. This session runs in your home folder."},
		{name: "no index", repo: "acme/widgets", dir: "home", level: chat.NoticeWarn, text: "No local clone of acme/widgets found. This session runs in your home folder."},
		{name: "cwd wins", cwd: "project", repo: "acme/widgets", setup: func(t *testing.T, base string) {
			mkdir("project")(t, base)
			widgets(t, base, "main", later)
		}, dir: "project", level: chat.NoticeInfo, text: "Opened $B/project from a link."},
		{name: "bad cwd falls back to repo", cwd: "missing", repo: "acme/widgets", setup: func(t *testing.T, base string) {
			widgets(t, base, "main", later)
		}, dir: "main", level: chat.NoticeWarn, text: "Could not open $B/missing (not found). Opened $B/main (acme/widgets) from a link."},
		{
			name: "bad cwd and unknown repo", cwd: "missing", repo: "acme/unknown", dir: "home", level: chat.NoticeWarn,
			text: "Could not open $B/missing (not found). No local clone of acme/unknown found. This session runs in your home folder.",
		},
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
			t.Setenv("BITS_CONFIG_DIR", filepath.Join(base, "config"))
			if tc.setup != nil {
				tc.setup(t, base)
			}
			link := deeplink.Link{Conversation: "0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0", Repo: tc.repo}
			if tc.cwd != "" {
				link.Cwd = filepath.Join(base, tc.cwd)
			}

			got, err := enterLinkDirectory(link)
			if err != nil {
				t.Fatal(err)
			}
			want := strings.ReplaceAll(tc.text, "$B/", base+string(filepath.Separator))
			if got.Level != tc.level || got.Text != want {
				t.Fatalf("notice = %+v, want %v %q", got, tc.level, want)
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

// makeGitHubClone writes the files of a clone at path whose only remote
// fetches from url, and returns path. Tests build checkouts from files so
// they never run git.
func makeGitHubClone(t *testing.T, path, url string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(path, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	config := "[remote \"origin\"]\n\turl = " + url + "\n"
	if err := os.WriteFile(filepath.Join(path, ".git", "config"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// makeWorktreeForTest writes the files of a linked worktree of main at path
// and returns path.
func makeWorktreeForTest(t *testing.T, main, path string) string {
	t.Helper()
	gitDir := filepath.Join(main, ".git", "worktrees", filepath.Base(path))
	if err := os.MkdirAll(gitDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "commondir"), []byte("../..\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, ".git"), []byte("gitdir: "+gitDir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// rememberForTest records the checkout at path in the index BITS_CONFIG_DIR
// names, and returns path.
func rememberForTest(t *testing.T, path string, at time.Time) string {
	t.Helper()
	if err := deeplink.RememberCheckout(path, at); err != nil {
		t.Fatal(err)
	}
	return path
}
