package deeplink

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestGithubRepo(t *testing.T) {
	cases := []struct {
		remote string
		// want is the slug; empty means the remote is not a GitHub repository.
		want string
	}{
		{"git@github.com:acme/widgets.git", "acme/widgets"},
		{"git@github.com:acme/widgets", "acme/widgets"},
		{"github.com:acme/widgets.git", "acme/widgets"},
		{"git@GitHub.COM:Acme/Widgets.git", "acme/widgets"},
		{"ssh://git@github.com/acme/widgets.git", "acme/widgets"},
		{"ssh://git@github.com:22/acme/widgets", "acme/widgets"},
		{"ssh://git@ssh.github.com:443/acme/widgets.git", "acme/widgets"},
		{"git@ddoghq.github.com:acme/gadgets.git", "acme/gadgets"},
		{"ssh://git@ddoghq.github.com/acme/gadgets", "acme/gadgets"},
		{"https://github.com/acme/widgets.git", "acme/widgets"},
		{"https://github.com/acme/widgets", "acme/widgets"},
		{"https://github.com/acme/widgets/", "acme/widgets"},
		{"https://github.com/acme/widgets.git/", "acme/widgets"},
		{"HTTPS://GITHUB.COM/Acme/Widgets", "acme/widgets"},
		{"http://github.com/acme/widgets", "acme/widgets"},
		{"git://github.com/acme/widgets.git", "acme/widgets"},
		{"https://user@github.com/acme/widgets", "acme/widgets"},
		{"https://user:token@github.com/acme/widgets.git", "acme/widgets"},
		{"https://www.github.com/acme/widgets", "acme/widgets"},
		{"git@github.com:acme/.github.git", "acme/.github"},

		{"", ""},
		{"https://gist.github.com/acme/widgets", ""},
		{"https://work.github.com/acme/widgets", ""},
		{"https://github.com:443/acme/widgets", ""},
		{"https://github.com.evil.com/acme/widgets", ""},
		{"git@github.com.evil.com:acme/widgets", ""},
		{"https://evil.com/github.com/acme/widgets", ""},
		{"evil.com/github.com/acme/widgets", ""},
		{"git@a.b.github.com:acme/widgets", ""},
		{"git@.github.com:acme/widgets", ""},
		{"git@github-work:acme/widgets.git", ""},
		{"git@gitlab.com:acme/widgets.git", ""},
		{"https://gitlab.com/acme/widgets", ""},
		{"https://github.com/acme", ""},
		{"git@github.com:acme", ""},
		{"https://github.com/acme/widgets/tree/main", ""},
		{"https://github.com/acme/widgets?x=1", ""},
		{"https://github.com/acme/widgets#main", ""},
		{"https://github.com/-acme/widgets", ""},
		{"https://github.com/acme/..", ""},
		{"/home/me/widgets", ""},
		{"./widgets", ""},
		{"../acme/widgets", ""},
		{"file:///home/me/github.com/acme/widgets", ""},
		{"ext::ssh github.com acme/widgets", ""},
		{`C:\work\widgets`, ""},
		{"ftp://github.com/acme/widgets", ""},
	}
	for _, tc := range cases {
		got, ok := githubRepo(tc.remote)
		if got != tc.want || ok != (tc.want != "") {
			t.Errorf("githubRepo(%q) = %q, %t; want %q", tc.remote, got, ok, tc.want)
		}
	}
}

func TestGithubRepos(t *testing.T) {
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
`, []string{"datadog-labs/bits-cli", "datadog/bits-cli"}},
		{"uppercase section and key", "[REMOTE \"origin\"]\n\tURL = git@github.com:acme/widgets.git\n", []string{"acme/widgets"}},
		{"tab before subsection", "[remote\t\"origin\"]\nurl = git@github.com:acme/widgets.git\n", []string{"acme/widgets"}},
		{"quoted value", "[remote \"origin\"]\n\turl = \"git@github.com:acme/widgets.git\"\n", []string{"acme/widgets"}},
		{"quoted subsection with escapes", "[remote \"a \\\"b\\\"\"]\n\turl = git@github.com:acme/widgets.git\n", []string{"acme/widgets"}},
		{"inline comment", "[remote \"origin\"]\n\turl = git@github.com:acme/widgets.git # fork\n", []string{"acme/widgets"}},
		{"semicolon comment", "[remote \"origin\"]\n\turl = git@github.com:acme/widgets.git ; fork\n", []string{"acme/widgets"}},
		{"commented out", "[remote \"origin\"]\n\t# url = git@github.com:acme/widgets.git\n\t; url = git@github.com:acme/other.git\n", nil},
		{"escaped newline", "[remote \"origin\"]\n\turl = git@github.com:acme/wid\\ngets.git\n", nil},
		{"several urls", "[remote \"origin\"]\n\turl = git@github.com:acme/widgets.git\n\turl = git@github.com:acme/mirror.git\n", []string{"acme/mirror", "acme/widgets"}},
		{"pushurl only", "[remote \"origin\"]\n\tpushurl = git@github.com:acme/widgets.git\n", nil},
		{"submodule url", "[submodule \"lib\"]\n\turl = git@github.com:acme/lib.git\n", nil},
		{"insteadOf section", "[url \"git@github.com:acme/widgets.git\"]\n\tinsteadOf = gh\n", nil},
		{"legacy section", "[remote.origin]\n\turl = git@github.com:acme/widgets.git\n", nil},
		{"remote without subsection", "[remote]\n\turl = git@github.com:acme/widgets.git\n", nil},
		{"no url", "[remote \"origin\"]\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n", nil},
		{"duplicate slug", "[remote \"origin\"]\n\turl = git@github.com:Acme/Widgets.git\n[remote \"https\"]\n\turl = https://github.com/acme/widgets\n", []string{"acme/widgets"}},
		{"non-GitHub", "[remote \"origin\"]\n\turl = git@gitlab.com:acme/widgets.git\n", nil},
		{"remote after other section", "[branch \"main\"]\n\turl = git@github.com:acme/branch.git\n[remote \"origin\"]\n\turl = git@github.com:acme/widgets.git\n[core]\n\turl = git@github.com:acme/core.git\n", []string{"acme/widgets"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config")
			writeFileForTest(t, path, tc.config)
			got, err := githubRepos(path)
			if err != nil || !slices.Equal(got, tc.want) {
				t.Fatalf("githubRepos = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
	if _, err := githubRepos(filepath.Join(t.TempDir(), "missing")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing config: error = %v, want fs.ErrNotExist", err)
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
