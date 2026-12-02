package deeplink

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gofrs/flock"
)

var (
	earlier = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now     = earlier.Add(time.Hour)
)

func TestRemember(t *testing.T) {
	cases := []struct {
		name string
		// setup builds the fixture in base and the index in dir, and returns
		// the folder Bits starts in.
		setup func(t *testing.T, base, dir string) string
		// unreadable denies reading the index file while remember runs.
		unreadable bool
		// want is the index afterwards; nil means no index file.
		want    func(base string) map[string][]clone
		wantErr bool
	}{
		{name: "main", setup: func(t *testing.T, base, _ string) string {
			return makeClone(t, filepath.Join(base, "widgets"), "git@github.com:acme/widgets.git")
		}, want: func(base string) map[string][]clone {
			return map[string][]clone{"acme/widgets": {{filepath.Join(base, "widgets"), false, now}}}
		}},
		{name: "subfolder records the root", setup: func(t *testing.T, base, _ string) string {
			sub := filepath.Join(makeClone(t, filepath.Join(base, "widgets"), "git@github.com:acme/widgets.git"), "a", "b")
			mkdirForTest(t, sub)
			return sub
		}, want: func(base string) map[string][]clone {
			return map[string][]clone{"acme/widgets": {{filepath.Join(base, "widgets"), false, now}}}
		}},
		{name: "worktree", setup: func(t *testing.T, base, _ string) string {
			main := makeClone(t, filepath.Join(base, "widgets"), "git@github.com:acme/widgets.git")
			return makeWorktree(t, main, filepath.Join(base, "wt"))
		}, want: func(base string) map[string][]clone {
			return map[string][]clone{"acme/widgets": {{filepath.Join(base, "wt"), true, now}}}
		}},
		{name: "two remotes", setup: func(t *testing.T, base, _ string) string {
			return makeClone(t, filepath.Join(base, "widgets"), "git@github.com:me/widgets.git", "https://github.com/Acme/Widgets")
		}, want: func(base string) map[string][]clone {
			return map[string][]clone{
				"acme/widgets": {{filepath.Join(base, "widgets"), false, now}},
				"me/widgets":   {{filepath.Join(base, "widgets"), false, now}},
			}
		}},
		{name: "repeat updates last seen", setup: func(t *testing.T, base, dir string) string {
			work := makeClone(t, filepath.Join(base, "widgets"), "git@github.com:acme/widgets.git")
			rememberForTest(t, dir, work, earlier)
			return work
		}, want: func(base string) map[string][]clone {
			return map[string][]clone{"acme/widgets": {{filepath.Join(base, "widgets"), false, now}}}
		}},
		{name: "changed remote replaces the old slug", setup: func(t *testing.T, base, dir string) string {
			work := makeClone(t, filepath.Join(base, "widgets"), "git@github.com:acme/old.git")
			rememberForTest(t, dir, work, earlier)
			return makeClone(t, work, "git@github.com:acme/widgets.git")
		}, want: func(base string) map[string][]clone {
			return map[string][]clone{"acme/widgets": {{filepath.Join(base, "widgets"), false, now}}}
		}},
		{name: "other clones kept", setup: func(t *testing.T, base, dir string) string {
			rememberForTest(t, dir, makeClone(t, filepath.Join(base, "fork"), "git@github.com:acme/widgets.git"), earlier)
			return makeClone(t, filepath.Join(base, "widgets"), "git@github.com:acme/widgets.git")
		}, want: func(base string) map[string][]clone {
			return map[string][]clone{"acme/widgets": {
				{filepath.Join(base, "widgets"), false, now},
				{filepath.Join(base, "fork"), false, earlier},
			}}
		}},
		{name: "non-GitHub", setup: func(t *testing.T, base, _ string) string {
			return makeClone(t, filepath.Join(base, "widgets"), "git@gitlab.com:acme/widgets.git")
		}},
		{name: "not a checkout", setup: func(t *testing.T, base, _ string) string {
			return base
		}},
		{name: "worktree of a deleted repository", setup: func(t *testing.T, base, _ string) string {
			main := makeClone(t, filepath.Join(base, "widgets"), "git@github.com:acme/widgets.git")
			wt := makeWorktree(t, main, filepath.Join(base, "wt"))
			if err := os.RemoveAll(main); err != nil {
				t.Fatal(err)
			}
			return wt
		}},
		{name: "worktree whose main config is gone", setup: func(t *testing.T, base, _ string) string {
			main := makeClone(t, filepath.Join(base, "widgets"), "git@github.com:acme/widgets.git")
			wt := makeWorktree(t, main, filepath.Join(base, "wt"))
			if err := os.Remove(filepath.Join(main, ".git", "config")); err != nil {
				t.Fatal(err)
			}
			return wt
		}},
		{name: "unreadable index kept", unreadable: true, setup: func(t *testing.T, base, dir string) string {
			rememberForTest(t, dir, makeClone(t, filepath.Join(base, "fork"), "git@github.com:acme/widgets.git"), earlier)
			return makeClone(t, filepath.Join(base, "widgets"), "git@github.com:acme/widgets.git")
		}, want: func(base string) map[string][]clone {
			return map[string][]clone{"acme/widgets": {{filepath.Join(base, "fork"), false, earlier}}}
		}, wantErr: true},
		{name: "deleted clone pruned", setup: func(t *testing.T, base, dir string) string {
			gone := makeClone(t, filepath.Join(base, "gone"), "git@github.com:acme/gone.git")
			rememberForTest(t, dir, gone, earlier)
			if err := os.RemoveAll(gone); err != nil {
				t.Fatal(err)
			}
			return makeClone(t, filepath.Join(base, "widgets"), "git@github.com:acme/widgets.git")
		}, want: func(base string) map[string][]clone {
			return map[string][]clone{"acme/widgets": {{filepath.Join(base, "widgets"), false, now}}}
		}},
		{name: "corrupt index replaced", setup: func(t *testing.T, base, dir string) string {
			mkdirForTest(t, dir)
			writeFileForTest(t, filepath.Join(dir, indexFile), "{")
			return makeClone(t, filepath.Join(base, "widgets"), "git@github.com:acme/widgets.git")
		}, want: func(base string) map[string][]clone {
			return map[string][]clone{"acme/widgets": {{filepath.Join(base, "widgets"), false, now}}}
		}},
		{name: "cap drops the oldest folder with all its slugs", setup: func(t *testing.T, base, dir string) string {
			writeIndexForTest(t, dir, oldIndex(t, base))
			return makeClone(t, filepath.Join(base, "widgets"), "git@github.com:acme/widgets.git")
		}, want: func(base string) map[string][]clone {
			index := oldIndex(t, base)
			delete(index, "old/r0")
			delete(index, "fork/r0")
			index["acme/widgets"] = []clone{{filepath.Join(base, "widgets"), false, now}}
			return index
		}},
		{name: "cap counts folders, not slugs", setup: func(t *testing.T, base, dir string) string {
			index := oldIndex(t, base)
			delete(index, "old/r0")
			delete(index, "fork/r0")
			writeIndexForTest(t, dir, index)
			return makeClone(t, filepath.Join(base, "widgets"), "git@github.com:acme/widgets.git", "git@github.com:me/widgets.git")
		}, want: func(base string) map[string][]clone {
			index := oldIndex(t, base)
			delete(index, "old/r0")
			delete(index, "fork/r0")
			index["acme/widgets"] = []clone{{filepath.Join(base, "widgets"), false, now}}
			index["me/widgets"] = []clone{{filepath.Join(base, "widgets"), false, now}}
			return index
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := tempDir(t)
			dir := filepath.Join(base, "config")
			work := tc.setup(t, base, dir)
			if tc.unreadable {
				denyReading(t, filepath.Join(dir, indexFile))
			}
			if err := remember(dir, work, now); (err != nil) != tc.wantErr {
				t.Fatalf("remember error = %v, want error %t", err, tc.wantErr)
			}
			if tc.unreadable {
				if err := os.Chmod(filepath.Join(dir, indexFile), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			got, err := readIndexForTest(dir)
			if tc.want == nil {
				if !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("index = %v, %v; want no file", got, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if want := tc.want(base); !reflect.DeepEqual(got, want) {
				t.Fatalf("index = %v, want %v", got, want)
			}
			info, err := os.Stat(filepath.Join(dir, indexFile))
			if err != nil {
				t.Fatal(err)
			}
			if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
				t.Fatalf("index mode = %v, want 0600", info.Mode().Perm())
			}
		})
	}
}

// oldIndex fills the index to its cap with folders seen before now. The
// oldest, old0, has a second slug, fork/r0. The folders exist so pruning
// keeps them.
func oldIndex(t *testing.T, base string) map[string][]clone {
	t.Helper()
	index := map[string][]clone{}
	for i := range maxCheckouts {
		folder := filepath.Join(base, fmt.Sprintf("old%d", i))
		mkdirForTest(t, folder)
		index[fmt.Sprintf("old/r%d", i)] = []clone{{folder, false, earlier.Add(time.Duration(i) * time.Second)}}
	}
	index["fork/r0"] = index["old/r0"]
	return index
}

// denyReading makes path unreadable, skipping the test where the mode is
// not enforced, as for root.
func denyReading(t *testing.T, path string) {
	t.Helper()
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(path, 0o600); err != nil {
			t.Error(err)
		}
	})
	f, err := os.Open(path)
	if err == nil {
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		t.Skip("mode 0 does not deny reading here")
	}
}

func TestRememberSkipsWhileLocked(t *testing.T) {
	base := tempDir(t)
	dir := filepath.Join(base, "config")
	mkdirForTest(t, dir)
	work := makeClone(t, filepath.Join(base, "widgets"), "git@github.com:acme/widgets.git")
	lock := flock.New(filepath.Join(dir, indexFile+".lock"))
	if err := lock.Lock(); err != nil {
		t.Fatal(err)
	}
	if err := remember(dir, work, now); err != nil {
		t.Fatal(err)
	}
	if _, err := readIndexForTest(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("index read = %v, want no file while locked", err)
	}
	if err := lock.Unlock(); err != nil {
		t.Fatal(err)
	}
	rememberForTest(t, dir, work, now)
	if got, err := clones(dir, "acme/widgets"); err != nil || !slices.Equal(got, []string{work}) {
		t.Fatalf("clones after unlock = %q, %v; want %q", got, err, work)
	}
}

func TestRememberConcurrent(t *testing.T) {
	base := tempDir(t)
	dir := filepath.Join(base, "config")
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := range 8 {
		work := makeClone(t, filepath.Join(base, fmt.Sprintf("w%d", i)), "git@github.com:acme/widgets.git")
		wg.Go(func() { errs <- remember(dir, work, now) })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	// A busy lock skips a record, so at least the first one landed.
	index, err := readIndexForTest(dir)
	if err != nil || len(index["acme/widgets"]) == 0 {
		t.Fatalf("index = %v, %v; want a decodable index with entries", index, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("temporary file %s left behind", e.Name())
		}
	}
}

func TestClones(t *testing.T) {
	cases := []struct {
		name string
		repo string
		// setup builds the fixture in base and the index in dir.
		setup func(t *testing.T, base, dir string)
		// want are the folders, relative to base, in order.
		want    []string
		wantErr bool
	}{
		{name: "main before newer worktree", repo: "acme/widgets", setup: func(t *testing.T, base, dir string) {
			main := makeClone(t, filepath.Join(base, "main"), "git@github.com:acme/widgets.git")
			rememberForTest(t, dir, main, earlier)
			rememberForTest(t, dir, makeWorktree(t, main, filepath.Join(base, "wt")), now)
		}, want: []string{"main", "wt"}},
		{name: "most recent main first", repo: "acme/widgets", setup: func(t *testing.T, base, dir string) {
			rememberForTest(t, dir, makeClone(t, filepath.Join(base, "old"), "git@github.com:acme/widgets.git"), earlier)
			rememberForTest(t, dir, makeClone(t, filepath.Join(base, "new"), "git@github.com:acme/widgets.git"), now)
		}, want: []string{"new", "old"}},
		{name: "worktree when no main", repo: "acme/gadgets", setup: func(t *testing.T, base, dir string) {
			main := makeClone(t, filepath.Join(base, "main"), "git@ddoghq.github.com:acme/gadgets.git")
			wt := makeWorktree(t, main, filepath.Join(base, "wt"))
			rememberForTest(t, dir, wt, now)
		}, want: []string{"wt"}},
		{name: "deleted skipped", repo: "acme/widgets", setup: func(t *testing.T, base, dir string) {
			rememberForTest(t, dir, makeClone(t, filepath.Join(base, "kept"), "git@github.com:acme/widgets.git"), earlier)
			gone := makeClone(t, filepath.Join(base, "gone"), "git@github.com:acme/widgets.git")
			rememberForTest(t, dir, gone, now)
			if err := os.RemoveAll(gone); err != nil {
				t.Fatal(err)
			}
		}, want: []string{"kept"}},
		{name: "folder now another repo skipped", repo: "acme/widgets", setup: func(t *testing.T, base, dir string) {
			rememberForTest(t, dir, makeClone(t, filepath.Join(base, "kept"), "git@github.com:acme/widgets.git"), earlier)
			moved := makeClone(t, filepath.Join(base, "moved"), "git@github.com:acme/widgets.git")
			rememberForTest(t, dir, moved, now)
			makeClone(t, moved, "git@github.com:acme/other.git")
		}, want: []string{"kept"}},
		{name: "folder no longer a checkout skipped", repo: "acme/widgets", setup: func(t *testing.T, base, dir string) {
			plain := makeClone(t, filepath.Join(base, "plain"), "git@github.com:acme/widgets.git")
			rememberForTest(t, dir, plain, now)
			if err := os.RemoveAll(filepath.Join(plain, ".git")); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "unknown", repo: "acme/unknown", setup: func(t *testing.T, base, dir string) {
			rememberForTest(t, dir, makeClone(t, filepath.Join(base, "main"), "git@github.com:acme/widgets.git"), now)
		}},
		{name: "no index", repo: "acme/widgets", setup: func(*testing.T, string, string) {}},
		{name: "unreadable index", repo: "acme/widgets", setup: func(t *testing.T, base, dir string) {
			rememberForTest(t, dir, makeClone(t, filepath.Join(base, "main"), "git@github.com:acme/widgets.git"), now)
			denyReading(t, filepath.Join(dir, indexFile))
		}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := tempDir(t)
			dir := filepath.Join(base, "config")
			tc.setup(t, base, dir)
			var want []string
			for _, rel := range tc.want {
				want = append(want, filepath.Join(base, rel))
			}
			got, err := clones(dir, tc.repo)
			if (err != nil) != tc.wantErr || !slices.Equal(got, want) {
				t.Fatalf("clones = %q, %v; want %q, error %t", got, err, want, tc.wantErr)
			}
		})
	}
}

// makeClone writes the files of a main clone at path whose remotes fetch
// from urls, replacing any remotes it had, and returns path.
func makeClone(t *testing.T, path string, urls ...string) string {
	t.Helper()
	mkdirForTest(t, filepath.Join(path, ".git"))
	config := "[core]\n\tbare = false\n"
	for i, u := range urls {
		config += fmt.Sprintf("[remote \"r%d\"]\n\turl = %s\n", i, u)
	}
	writeFileForTest(t, filepath.Join(path, ".git", "config"), config)
	return path
}

// makeWorktree writes the files of a linked worktree of main at path and
// returns path.
func makeWorktree(t *testing.T, main, path string) string {
	t.Helper()
	gitDir := filepath.Join(main, ".git", "worktrees", filepath.Base(path))
	mkdirForTest(t, gitDir)
	writeFileForTest(t, filepath.Join(gitDir, "commondir"), "../..\n")
	mkdirForTest(t, path)
	writeFileForTest(t, filepath.Join(path, ".git"), "gitdir: "+gitDir+"\n")
	return path
}

func rememberForTest(t *testing.T, dir, work string, at time.Time) {
	t.Helper()
	if err := remember(dir, work, at); err != nil {
		t.Fatal(err)
	}
}

func readIndexForTest(dir string) (map[string][]clone, error) {
	raw, err := os.ReadFile(filepath.Join(dir, indexFile))
	if err != nil {
		return nil, err
	}
	var index map[string][]clone
	return index, json.Unmarshal(raw, &index)
}

func writeIndexForTest(t *testing.T, dir string, index map[string][]clone) {
	t.Helper()
	raw, err := json.Marshal(index)
	if err != nil {
		t.Fatal(err)
	}
	mkdirForTest(t, dir)
	writeFileForTest(t, filepath.Join(dir, indexFile), string(raw))
}
