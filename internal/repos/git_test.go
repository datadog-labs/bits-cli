package repos

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRepoKeys(t *testing.T) {
	cases := []struct {
		name   string
		config string
		want   []string
	}{
		{"origin and labs", `[core]
	repositoryformatversion = 0
	bare = false
[remote "origin"]
	url = git@github.com:DataDog/bits-cli.git
	fetch = +refs/heads/*:refs/remotes/origin/*
[remote "labs"]
	url = https://github.com/datadog-labs/bits-cli.git
	fetch = +refs/heads/*:refs/remotes/labs/*
[branch "main"]
	remote = origin
`, []string{"github.com/datadog-labs/bits-cli", "github.com/datadog/bits-cli"}},
		{"uppercase section and key", "[REMOTE \"origin\"]\n\tURL = git@github.com:acme/widgets.git\n", []string{"github.com/acme/widgets"}},
		{"tab before subsection", "[remote\t\"origin\"]\nurl = git@github.com:acme/widgets.git\n", []string{"github.com/acme/widgets"}},
		{"quoted value", "[remote \"origin\"]\n\turl = \"git@github.com:acme/widgets.git\"\n", []string{"github.com/acme/widgets"}},
		{"quoted subsection with escapes", "[remote \"a \\\"b\\\"\"]\n\turl = git@github.com:acme/widgets.git\n", []string{"github.com/acme/widgets"}},
		{"inline comment", "[remote \"origin\"]\n\turl = git@github.com:acme/widgets.git # fork\n", []string{"github.com/acme/widgets"}},
		{"semicolon comment", "[remote \"origin\"]\n\turl = git@github.com:acme/widgets.git ; fork\n", []string{"github.com/acme/widgets"}},
		{"commented out", "[remote \"origin\"]\n\t# url = git@github.com:acme/widgets.git\n\t; url = git@github.com:acme/other.git\n", nil},
		{"escaped newline", "[remote \"origin\"]\n\turl = git@github.com:acme/wid\\ngets.git\n", nil},
		// Git fetches from the first url of a remote only; the others are
		// push destinations.
		{"several urls", "[remote \"origin\"]\n\turl = git@github.com:acme/widgets.git\n\turl = git@github.com:acme/mirror.git\n", []string{"github.com/acme/widgets"}},
		{"unrecognized first url", "[remote \"origin\"]\n\turl = /srv/git/widgets.git\n\turl = git@github.com:acme/widgets.git\n", nil},
		{"repeated section", "[remote \"origin\"]\n\turl = git@gitlab.com:acme/widgets.git\n[core]\n\tbare = false\n[remote \"origin\"]\n\turl = git@github.com:acme/widgets.git\n", []string{"gitlab.com/acme/widgets"}},
		{"repeated section with escapes", "[remote \"a\\\"b\"]\n\turl = git@gitlab.com:acme/widgets.git\n[remote \"a\\\"b\"]\n\turl = git@github.com:acme/widgets.git\n", []string{"gitlab.com/acme/widgets"}},
		// Subsection names are case-sensitive, so these are two remotes.
		{"subsections differing in case", "[remote \"origin\"]\n\turl = git@gitlab.com:acme/widgets.git\n[remote \"Origin\"]\n\turl = git@github.com:acme/widgets.git\n", []string{"github.com/acme/widgets", "gitlab.com/acme/widgets"}},
		// An empty url resets the remote's list, as git 2.46 does.
		{"empty url resets", "[remote \"origin\"]\n\turl = /srv/git/widgets.git\n\turl =\n\turl = git@github.com:acme/widgets.git\n\turl = git@github.com:acme/mirror.git\n", []string{"github.com/acme/widgets"}},
		// Git refuses a config with an unknown escape.
		{"unknown escape", "[remote \"origin\"]\n\turl = git@github.com:acme/wid\\gets.git\n", nil},
		{"escaped backslash", "[remote \"origin\"]\n\turl = git@github.com:acme/wid\\\\gets.git\n", nil},
		{"escaped quote", "[remote \"origin\"]\n\turl = git@github.com:acme/\\\"widgets.git\n", nil},
		{"pushurl only", "[remote \"origin\"]\n\tpushurl = git@github.com:acme/widgets.git\n", nil},
		{"submodule url", "[submodule \"lib\"]\n\turl = git@github.com:acme/lib.git\n", nil},
		{"insteadOf section", "[url \"git@github.com:acme/widgets.git\"]\n\tinsteadOf = gh\n", nil},
		{"legacy section", "[remote.origin]\n\turl = git@github.com:acme/widgets.git\n", nil},
		{"remote without subsection", "[remote]\n\turl = git@github.com:acme/widgets.git\n", nil},
		{"no url", "[remote \"origin\"]\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n", nil},
		{"duplicate key", "[remote \"origin\"]\n\turl = git@github.com:Acme/Widgets.git\n[remote \"https\"]\n\turl = https://github.com/acme/widgets\n", []string{"github.com/acme/widgets"}},
		{"GitLab nested group", "[remote \"origin\"]\n\turl = git@gitlab.com:group/sub/project.git\n", []string{"gitlab.com/group/sub/project"}},
		{"local path", "[remote \"origin\"]\n\turl = /srv/git/widgets.git\n", nil},
		{"remote after other section", "[branch \"main\"]\n\turl = git@github.com:acme/branch.git\n[remote \"origin\"]\n\turl = git@github.com:acme/widgets.git\n[core]\n\turl = git@github.com:acme/core.git\n", []string{"github.com/acme/widgets"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config")
			writeFileForTest(t, path, tc.config)
			got, err := repoKeys(path)
			if err != nil || !slices.Equal(got, tc.want) {
				t.Fatalf("repoKeys = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
	if _, err := repoKeys(filepath.Join(t.TempDir(), "missing")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing config: error = %v, want fs.ErrNotExist", err)
	}
	if _, err := repoKeys(t.TempDir()); err == nil {
		t.Fatal("config that is a folder: want an error")
	}
}

func TestReadGitFile(t *testing.T) {
	cases := []struct {
		name string
		// setup creates the file to read at path.
		setup   func(t *testing.T, path string)
		wantErr bool
	}{
		{name: "regular", setup: func(t *testing.T, path string) {
			writeFileForTest(t, path, "gitdir: x\n")
		}},
		{name: "at the cap", setup: func(t *testing.T, path string) {
			writeFileForTest(t, path, strings.Repeat("#", maxGitFileBytes))
		}},
		{name: "over the cap", setup: func(t *testing.T, path string) {
			writeFileForTest(t, path, strings.Repeat("#", maxGitFileBytes+1))
		}, wantErr: true},
		{name: "folder", setup: func(t *testing.T, path string) {
			mkdirForTest(t, path)
		}, wantErr: true},
		{name: "missing", setup: func(*testing.T, string) {}, wantErr: true},
		// A file that never ends would exhaust memory if read whole.
		{name: "link to an endless device", setup: func(t *testing.T, path string) {
			if runtime.GOOS == "windows" {
				t.Skip("no /dev/zero")
			}
			if err := os.Symlink("/dev/zero", path); err != nil {
				t.Skipf("cannot create a symlink: %v", err)
			}
		}, wantErr: true},
		// Opening a FIFO waits for a writer.
		{name: "FIFO", setup: func(t *testing.T, path string) {
			// Git Bash's mkfifo makes an ordinary file on Windows.
			if runtime.GOOS == "windows" {
				t.Skip("no FIFOs")
			}
			if out, err := exec.Command("mkfifo", path).CombinedOutput(); err != nil {
				t.Skipf("cannot create a FIFO: %v: %s", err, out)
			}
		}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config")
			tc.setup(t, path)
			done := make(chan error, 1)
			go func() {
				_, err := readGitFile(path)
				done <- err
			}()
			select {
			case err := <-done:
				if (err != nil) != tc.wantErr {
					t.Fatalf("readGitFile error = %v, want error %t", err, tc.wantErr)
				}
			case <-time.After(10 * time.Second):
				// Opening the FIFO for writing releases the read waiting on it.
				if w, err := os.OpenFile(path, os.O_WRONLY, 0); err == nil {
					if err := w.Close(); err != nil {
						t.Error(err)
					}
				}
				t.Fatal("readGitFile is still waiting")
			}
		})
	}
}

func TestFindCheckout(t *testing.T) {
	cases := []struct {
		name string
		// setup builds the fixture in base and returns the folder to search
		// from, relative to base.
		setup func(t *testing.T, base string) string
		// want is the checkout found, with paths relative to base; nil
		// means none, and wantErr means findCheckout fails.
		want    *checkout
		wantErr bool
	}{
		{name: "main", setup: func(t *testing.T, base string) string {
			mkdirForTest(t, filepath.Join(base, "repo", ".git"))
			return "repo"
		}, want: &checkout{root: "repo", config: "repo/.git/config"}},
		{name: "subfolder", setup: func(t *testing.T, base string) string {
			mkdirForTest(t, filepath.Join(base, "repo", ".git"))
			mkdirForTest(t, filepath.Join(base, "repo", "a", "b"))
			return "repo/a/b"
		}, want: &checkout{root: "repo", config: "repo/.git/config"}},
		{name: "worktree with relative commondir", setup: func(t *testing.T, base string) string {
			gitDir := filepath.Join(base, "repo", ".git", "worktrees", "wt")
			mkdirForTest(t, gitDir)
			writeFileForTest(t, filepath.Join(gitDir, "commondir"), "../..\n")
			mkdirForTest(t, filepath.Join(base, "wt"))
			writeFileForTest(t, filepath.Join(base, "wt", ".git"), "gitdir: "+gitDir+"\n")
			return "wt"
		}, want: &checkout{root: "wt", worktree: true, config: "repo/.git/config"}},
		{name: "worktree with absolute commondir", setup: func(t *testing.T, base string) string {
			gitDir := filepath.Join(base, "repo", ".git", "worktrees", "wt")
			mkdirForTest(t, gitDir)
			writeFileForTest(t, filepath.Join(gitDir, "commondir"), filepath.Join(base, "repo", ".git"))
			mkdirForTest(t, filepath.Join(base, "wt", "sub"))
			writeFileForTest(t, filepath.Join(base, "wt", ".git"), "gitdir: "+gitDir)
			return "wt/sub"
		}, want: &checkout{root: "wt", worktree: true, config: "repo/.git/config"}},
		{name: "worktree with relative gitdir", setup: func(t *testing.T, base string) string {
			gitDir := filepath.Join(base, "repo", ".git", "worktrees", "wt")
			mkdirForTest(t, gitDir)
			writeFileForTest(t, filepath.Join(gitDir, "commondir"), "../..")
			mkdirForTest(t, filepath.Join(base, "wt"))
			writeFileForTest(t, filepath.Join(base, "wt", ".git"), "gitdir: ../repo/.git/worktrees/wt\n")
			return "wt"
		}, want: &checkout{root: "wt", worktree: true, config: "repo/.git/config"}},
		{name: "submodule", setup: func(t *testing.T, base string) string {
			mkdirForTest(t, filepath.Join(base, "repo", ".git", "modules", "lib"))
			mkdirForTest(t, filepath.Join(base, "repo", "lib"))
			writeFileForTest(t, filepath.Join(base, "repo", "lib", ".git"), "gitdir: ../.git/modules/lib\n")
			return "repo/lib"
		}, want: &checkout{root: "repo/lib", config: "repo/.git/modules/lib/config"}},
		{name: "malformed .git file", setup: func(t *testing.T, base string) string {
			mkdirForTest(t, filepath.Join(base, "repo"))
			writeFileForTest(t, filepath.Join(base, "repo", ".git"), "not a gitdir\n")
			return "repo"
		}, wantErr: true},
		{name: "empty gitdir", setup: func(t *testing.T, base string) string {
			mkdirForTest(t, filepath.Join(base, "repo"))
			writeFileForTest(t, filepath.Join(base, "repo", ".git"), "gitdir: \n")
			writeFileForTest(t, filepath.Join(base, "repo", "config"), "[remote \"origin\"]\n\turl = git@github.com:acme/widgets.git\n")
			return "repo"
		}, wantErr: true},
		{name: ".git file over the cap", setup: func(t *testing.T, base string) string {
			mkdirForTest(t, filepath.Join(base, "repo"))
			writeFileForTest(t, filepath.Join(base, "repo", ".git"), "gitdir: x"+strings.Repeat(" ", maxGitFileBytes))
			return "repo"
		}, wantErr: true},
		{name: "commondir is a folder", setup: func(t *testing.T, base string) string {
			gitDir := filepath.Join(base, "repo", ".git", "worktrees", "wt")
			mkdirForTest(t, filepath.Join(gitDir, "commondir"))
			mkdirForTest(t, filepath.Join(base, "wt"))
			writeFileForTest(t, filepath.Join(base, "wt", ".git"), "gitdir: "+gitDir+"\n")
			return "wt"
		}, wantErr: true},
		{name: "worktree of a deleted repository", setup: func(t *testing.T, base string) string {
			mkdirForTest(t, filepath.Join(base, "wt"))
			writeFileForTest(t, filepath.Join(base, "wt", ".git"), "gitdir: "+filepath.Join(base, "gone", ".git", "worktrees", "wt")+"\n")
			return "wt"
		}},
		{name: "none", setup: func(t *testing.T, base string) string {
			mkdirForTest(t, filepath.Join(base, "plain"))
			return "plain"
		}},
		{name: "symlinked start", setup: func(t *testing.T, base string) string {
			mkdirForTest(t, filepath.Join(base, "repo", ".git"))
			if err := os.Symlink(filepath.Join(base, "repo"), filepath.Join(base, "link")); err != nil {
				t.Skipf("cannot create a symlink: %v", err)
			}
			return "link"
		}, want: &checkout{root: "repo", config: "repo/.git/config"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := tempDir(t)
			start := tc.setup(t, base)
			got, err := findCheckout(filepath.Join(base, filepath.FromSlash(start)))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("findCheckout = %+v, want an error", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var want *checkout
			if tc.want != nil {
				want = &checkout{
					root:     filepath.Join(base, filepath.FromSlash(tc.want.root)),
					worktree: tc.want.worktree,
					config:   filepath.Join(base, filepath.FromSlash(tc.want.config)),
				}
			}
			if (got == nil) != (want == nil) || got != nil && *got != *want {
				t.Fatalf("findCheckout = %+v, want %+v", got, want)
			}
		})
	}
}

// tempDir returns a symlink-free temporary folder, as findCheckout reports
// paths.
func tempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func mkdirForTest(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
}

func writeFileForTest(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}
