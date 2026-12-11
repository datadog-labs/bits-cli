package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Git hooks and rebase --exec export repository paths that override cmd.Dir.
// Isolate the whole package so Git called by production code is covered too.
func TestMain(m *testing.M) {
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(strings.ToUpper(key), "GIT_") {
			if err := os.Unsetenv(key); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
		}
	}
	for key, value := range map[string]string{
		"GIT_CONFIG_GLOBAL":   os.DevNull,
		"GIT_CONFIG_NOSYSTEM": "1",
		"GIT_TEMPLATE_DIR":    "",
	} {
		if err := os.Setenv(key, value); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	os.Exit(m.Run())
}

func TestEnvironmentSnapshotCapturesGitSummaryWithoutFilenames(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	runGit(t, repo, "init", "-b", "main")
	writeSnapshotTestFile(t, repo, "committed.txt", "one\n")
	writeSnapshotTestFile(t, repo, "staged.txt", "one\n")
	runGit(t, repo, "add", ".")
	runGit(t, repo, "-c", "user.name=Bits Test", "-c", "user.email=bits@example.com", "commit", "-m", "initial")

	writeSnapshotTestFile(t, repo, "committed.txt", "two\n")
	writeSnapshotTestFile(t, repo, "staged.txt", "two\n")
	runGit(t, repo, "add", "staged.txt")
	writeSnapshotTestFile(t, repo, "untracked-secret-name.txt", "three\n")

	ws := openSnapshotTestWorkspace(t, repo)
	snapshot := ws.Snapshot(context.Background())
	if snapshot.Path != ws.Path() {
		t.Fatalf("workspace path = %q, want %q", snapshot.Path, ws.Path())
	}
	resolvedRepo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Repository.State != RepositoryPresent || snapshot.Repository.Root != filepath.ToSlash(resolvedRepo) || snapshot.Repository.Name != filepath.Base(resolvedRepo) {
		t.Fatalf("repository = %+v", snapshot.Repository)
	}
	if snapshot.Repository.Branch != "main" || snapshot.Repository.Commit == "" || snapshot.Repository.Detached || snapshot.Repository.Unborn {
		t.Fatalf("git identity = %+v", snapshot.Repository)
	}
	if got := snapshot.Repository.Changes; !got.Known || !got.Staged || !got.Unstaged || !got.Untracked || got.Conflicted {
		t.Fatalf("changes = %+v", got)
	}
}

func TestSnapshotHandlesNonGitAndDetachedRepositories(t *testing.T) {
	t.Parallel()
	t.Run("non git", func(t *testing.T) {
		t.Parallel()
		ws := openSnapshotTestWorkspace(t, t.TempDir())
		snapshot := ws.Snapshot(context.Background())
		if snapshot.Repository.State != RepositoryAbsent || snapshot.Path != ws.Path() {
			t.Fatalf("snapshot = %+v", snapshot)
		}
	})

	t.Run("detached", func(t *testing.T) {
		t.Parallel()
		repo := t.TempDir()
		runGit(t, repo, "init", "-b", "main")
		writeSnapshotTestFile(t, repo, "file.txt", "one\n")
		runGit(t, repo, "add", ".")
		runGit(t, repo, "-c", "user.name=Bits Test", "-c", "user.email=bits@example.com", "commit", "-m", "initial")
		runGit(t, repo, "checkout", "--detach")

		snapshot := openSnapshotTestWorkspace(t, repo).Snapshot(context.Background())
		if snapshot.Repository.State != RepositoryPresent || !snapshot.Repository.Detached || snapshot.Repository.Branch != "" || snapshot.Repository.Commit == "" {
			t.Fatalf("detached repository = %+v", snapshot.Repository)
		}
	})
}

func TestSnapshotMarksUnbornRepositoryExplicitly(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	runGit(t, repo, "init", "-b", "future")
	snapshot := openSnapshotTestWorkspace(t, repo).Snapshot(context.Background())
	if snapshot.Repository.State != RepositoryPresent || snapshot.Repository.Branch != "future" || !snapshot.Repository.Unborn || snapshot.Repository.Commit != "" {
		t.Fatalf("unborn repository = %+v", snapshot.Repository)
	}
}

func TestParsePorcelainTracksConflictWithoutRetainingPaths(t *testing.T) {
	changes := parsePorcelain([]byte("UU private/customer-name.txt\x00R  renamed.txt\x00old-secret.txt\x00?? scratch.txt\x00"))
	if !changes.Known || !changes.Conflicted || !changes.Staged || !changes.Untracked {
		t.Fatalf("changes = %+v", changes)
	}
}

func TestRepositoryStateForRootErrorOnlyCallsExplicitNonRepositoryAbsent(t *testing.T) {
	notRepository := &exec.ExitError{Stderr: []byte("fatal: not a git repository (or any of the parent directories): .git")}
	gitFailure := &exec.ExitError{Stderr: []byte("fatal: detected dubious ownership in repository")}

	if got := repositoryStateForRootError(notRepository, nil); got != RepositoryAbsent {
		t.Fatalf("explicit non-repository state = %v, want absent", got)
	}
	for name, test := range map[string]struct {
		err        error
		contextErr error
	}{
		"other git failure":  {err: gitFailure},
		"missing executable": {err: &exec.Error{Name: "git", Err: exec.ErrNotFound}},
		"deadline":           {err: gitFailure, contextErr: context.DeadlineExceeded},
		"unknown":            {err: errors.New("unexpected git failure")},
	} {
		t.Run(name, func(t *testing.T) {
			if got := repositoryStateForRootError(test.err, test.contextErr); got != RepositoryUnavailable {
				t.Fatalf("repository state = %v, want unavailable", got)
			}
		})
	}
}

func TestSnapshotUsesStableGitLocaleForNonRepositoryDetection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test helper uses a POSIX executable script")
	}
	bin := t.TempDir()
	gitPath := filepath.Join(bin, "git")
	script := `#!/bin/sh
if [ "$LC_ALL" = "C" ]; then
	echo "fatal: not a git repository (or any of the parent directories): .git" >&2
else
	echo "fatal: pas un dépôt git" >&2
fi
exit 128
`
	if err := os.WriteFile(gitPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("LC_ALL", "fr_FR.UTF-8")

	snapshot := openSnapshotTestWorkspace(t, t.TempDir()).Snapshot(context.Background())
	if snapshot.Repository.State != RepositoryAbsent {
		t.Fatalf("repository state = %v, want absent under a localized parent environment", snapshot.Repository.State)
	}
}

func TestInspectRepositoryLayout(t *testing.T) {
	t.Parallel()
	t.Run("non git", func(t *testing.T) {
		t.Parallel()
		if got := InspectRepositoryLayout(context.Background(), t.TempDir()); got != (RepositoryLayout{}) {
			t.Fatalf("layout = %+v, want empty", got)
		}
	})

	t.Run("repository and linked worktree", func(t *testing.T) {
		t.Parallel()
		repo := t.TempDir()
		runGit(t, repo, "init", "-b", "main")
		writeSnapshotTestFile(t, repo, "file.txt", "one\n")
		runGit(t, repo, "add", ".")
		runGit(t, repo, "-c", "user.name=Bits Test", "-c", "user.email=bits@example.com", "commit", "-m", "initial")

		resolvedRepo, err := filepath.EvalSymlinks(repo)
		if err != nil {
			t.Fatal(err)
		}
		wantCommon := filepath.Join(resolvedRepo, ".git")

		nested := filepath.Join(repo, "a", "b")
		if err := os.MkdirAll(nested, 0o755); err != nil {
			t.Fatal(err)
		}
		if got := InspectRepositoryLayout(context.Background(), nested); got.Root != resolvedRepo || got.CommonDir != wantCommon {
			t.Fatalf("nested layout = %+v, want Root=%q CommonDir=%q", got, resolvedRepo, wantCommon)
		}

		linked := filepath.Join(t.TempDir(), "linked")
		runGit(t, repo, "worktree", "add", "-b", "linked", linked)
		resolvedLinked, err := filepath.EvalSymlinks(linked)
		if err != nil {
			t.Fatal(err)
		}
		if got := InspectRepositoryLayout(context.Background(), linked); got.Root != resolvedLinked || got.CommonDir != wantCommon {
			t.Fatalf("worktree layout = %+v, want Root=%q CommonDir=%q", got, resolvedLinked, wantCommon)
		}

		linkDir := filepath.Join(t.TempDir(), "link-to-nested")
		if err := os.Symlink(nested, linkDir); err != nil {
			t.Logf("symlinks unavailable: %v", err)
			return
		}
		if got := InspectRepositoryLayout(context.Background(), linkDir); got.Root != resolvedRepo || got.CommonDir != wantCommon {
			t.Fatalf("symlink layout = %+v, want Root=%q CommonDir=%q", got, resolvedRepo, wantCommon)
		}
	})
}

func TestInspectRepositoryLayoutSkipsGitWithoutMarker(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test helper uses a POSIX executable script")
	}
	directory := t.TempDir()
	resolvedDir, err := filepath.EvalSymlinks(directory)
	if err != nil {
		t.Fatal(err)
	}
	for dir := resolvedDir; ; dir = filepath.Dir(dir) {
		for _, name := range []string{".git", "HEAD"} {
			if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
				t.Skipf("temporary directory %q is under a %s marker in %q", directory, name, dir)
			} else if !os.IsNotExist(err) {
				t.Skipf("cannot check for a %s marker in %q: %v", name, dir, err)
			}
		}
		if filepath.Dir(dir) == dir {
			break
		}
	}

	bin := t.TempDir()
	fakeRoot := t.TempDir()
	fakeCommon := t.TempDir()
	script := fmt.Sprintf("#!/bin/sh\necho %q\necho %q\n", fakeRoot, fakeCommon)
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)

	if got := InspectRepositoryLayout(context.Background(), directory); got != (RepositoryLayout{}) {
		t.Fatalf("layout = %+v, want empty without spawning git", got)
	}
}

func TestInspectRepositoryLayoutHonorsGitWorkTree(t *testing.T) {
	worktree := t.TempDir()
	gitDir := filepath.Join(worktree, "repo.git")
	runGit(t, worktree, "init", "--bare", gitDir)
	runGit(t, gitDir, "config", "core.bare", "false")

	resolvedWorktree, err := filepath.EvalSymlinks(worktree)
	if err != nil {
		t.Fatal(err)
	}
	resolvedGitDir, err := filepath.EvalSymlinks(gitDir)
	if err != nil {
		t.Fatal(err)
	}

	t.Setenv("GIT_WORK_TREE", worktree)
	if got := InspectRepositoryLayout(context.Background(), gitDir); got.Root != resolvedWorktree || got.CommonDir != resolvedGitDir {
		t.Fatalf("layout = %+v, want Root=%q CommonDir=%q", got, resolvedWorktree, resolvedGitDir)
	}
}

func openSnapshotTestWorkspace(t *testing.T, path string) *Workspace {
	t.Helper()
	ws, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ws.Close() })
	return ws
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	commandArgs := append([]string{"-c", "commit.gpgsign=false"}, args...)
	cmd := exec.CommandContext(t.Context(), "git", commandArgs...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func writeSnapshotTestFile(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
