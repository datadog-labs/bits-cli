package repos

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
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

func TestRecord(t *testing.T) {
	cases := []struct {
		name string
		// setup builds the fixture in base and the index in dir, and returns
		// the folder Bits starts in.
		setup func(t *testing.T, base, dir string) string
		// unreadable denies reading the index file while record runs.
		unreadable bool
		// locked holds the index lock while record runs, as another chat
		// recording would. The row hangs, not fails, if record waits.
		locked bool
		// want is the index afterwards; nil means no index file.
		want    func(base string) map[string][]clone
		wantErr bool
	}{
		{name: "main", setup: func(t *testing.T, base, _ string) string {
			return makeClone(t, filepath.Join(base, "widgets"), "git@github.com:acme/widgets.git")
		}, want: func(base string) map[string][]clone {
			return map[string][]clone{"github.com/acme/widgets": {{filepath.Join(base, "widgets"), false, now}}}
		}},
		{name: "subfolder records the root", setup: func(t *testing.T, base, _ string) string {
			sub := filepath.Join(makeClone(t, filepath.Join(base, "widgets"), "git@github.com:acme/widgets.git"), "a", "b")
			mkdirForTest(t, sub)
			return sub
		}, want: func(base string) map[string][]clone {
			return map[string][]clone{"github.com/acme/widgets": {{filepath.Join(base, "widgets"), false, now}}}
		}},
		{name: "worktree", setup: func(t *testing.T, base, _ string) string {
			main := makeClone(t, filepath.Join(base, "widgets"), "git@github.com:acme/widgets.git")
			return makeWorktree(t, main, filepath.Join(base, "wt"))
		}, want: func(base string) map[string][]clone {
			return map[string][]clone{"github.com/acme/widgets": {{filepath.Join(base, "wt"), true, now}}}
		}},
		{name: "two remotes", setup: func(t *testing.T, base, _ string) string {
			return makeClone(t, filepath.Join(base, "widgets"), "git@github.com:me/widgets.git", "https://github.com/Acme/Widgets")
		}, want: func(base string) map[string][]clone {
			return map[string][]clone{
				"github.com/acme/widgets": {{filepath.Join(base, "widgets"), false, now}},
				"github.com/me/widgets":   {{filepath.Join(base, "widgets"), false, now}},
			}
		}},
		{name: "repeat updates last seen", setup: func(t *testing.T, base, dir string) string {
			work := makeClone(t, filepath.Join(base, "widgets"), "git@github.com:acme/widgets.git")
			recordForTest(t, dir, work, earlier)
			return work
		}, want: func(base string) map[string][]clone {
			return map[string][]clone{"github.com/acme/widgets": {{filepath.Join(base, "widgets"), false, now}}}
		}},
		{name: "changed remote replaces the old key", setup: func(t *testing.T, base, dir string) string {
			work := makeClone(t, filepath.Join(base, "widgets"), "git@github.com:acme/old.git")
			recordForTest(t, dir, work, earlier)
			return makeClone(t, work, "git@github.com:acme/widgets.git")
		}, want: func(base string) map[string][]clone {
			return map[string][]clone{"github.com/acme/widgets": {{filepath.Join(base, "widgets"), false, now}}}
		}},
		{name: "other clones kept", setup: func(t *testing.T, base, dir string) string {
			recordForTest(t, dir, makeClone(t, filepath.Join(base, "fork"), "git@github.com:acme/widgets.git"), earlier)
			return makeClone(t, filepath.Join(base, "widgets"), "git@github.com:acme/widgets.git")
		}, want: func(base string) map[string][]clone {
			return map[string][]clone{"github.com/acme/widgets": {
				{filepath.Join(base, "widgets"), false, now},
				{filepath.Join(base, "fork"), false, earlier},
			}}
		}},
		{name: "lock held skips", locked: true, setup: func(t *testing.T, base, _ string) string {
			return makeClone(t, filepath.Join(base, "widgets"), "git@github.com:acme/widgets.git")
		}},
		{name: "GitLab nested group", setup: func(t *testing.T, base, _ string) string {
			return makeClone(t, filepath.Join(base, "widgets"), "git@gitlab.com:group/sub/widgets.git")
		}, want: func(base string) map[string][]clone {
			return map[string][]clone{"gitlab.com/group/sub/widgets": {{filepath.Join(base, "widgets"), false, now}}}
		}},
		{name: "unrecognized remote", setup: func(t *testing.T, base, _ string) string {
			return makeClone(t, filepath.Join(base, "widgets"), "/srv/git/widgets.git")
		}},
		{name: "no remote", setup: func(t *testing.T, base, _ string) string {
			return makeClone(t, filepath.Join(base, "widgets"))
		}},
		{name: "unrecognized remote keeps the index", setup: func(t *testing.T, base, dir string) string {
			recordForTest(t, dir, makeClone(t, filepath.Join(base, "fork"), "git@github.com:acme/widgets.git"), earlier)
			return makeClone(t, filepath.Join(base, "widgets"), "/srv/git/widgets.git")
		}, want: func(base string) map[string][]clone {
			return map[string][]clone{"github.com/acme/widgets": {{filepath.Join(base, "fork"), false, earlier}}}
		}},
		{name: "removed remote drops the checkout", setup: func(t *testing.T, base, dir string) string {
			recordForTest(t, dir, makeClone(t, filepath.Join(base, "fork"), "git@github.com:acme/widgets.git"), earlier)
			work := makeClone(t, filepath.Join(base, "widgets"), "git@github.com:acme/widgets.git", "git@gitlab.com:acme/widgets.git")
			recordForTest(t, dir, work, earlier)
			return makeClone(t, work)
		}, want: func(base string) map[string][]clone {
			return map[string][]clone{"github.com/acme/widgets": {{filepath.Join(base, "fork"), false, earlier}}}
		}},
		{name: "remote changed to an unrecognized one drops the checkout", setup: func(t *testing.T, base, dir string) string {
			work := makeClone(t, filepath.Join(base, "widgets"), "git@github.com:acme/widgets.git")
			recordForTest(t, dir, work, earlier)
			return makeClone(t, work, "/srv/git/widgets.git")
		}, want: func(string) map[string][]clone {
			return map[string][]clone{}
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
			recordForTest(t, dir, makeClone(t, filepath.Join(base, "fork"), "git@github.com:acme/widgets.git"), earlier)
			return makeClone(t, filepath.Join(base, "widgets"), "git@github.com:acme/widgets.git")
		}, want: func(base string) map[string][]clone {
			return map[string][]clone{"github.com/acme/widgets": {{filepath.Join(base, "fork"), false, earlier}}}
		}, wantErr: true},
		{name: "deleted clone pruned", setup: func(t *testing.T, base, dir string) string {
			gone := makeClone(t, filepath.Join(base, "gone"), "git@github.com:acme/gone.git")
			recordForTest(t, dir, gone, earlier)
			if err := os.RemoveAll(gone); err != nil {
				t.Fatal(err)
			}
			return makeClone(t, filepath.Join(base, "widgets"), "git@github.com:acme/widgets.git")
		}, want: func(base string) map[string][]clone {
			return map[string][]clone{"github.com/acme/widgets": {{filepath.Join(base, "widgets"), false, now}}}
		}},
		{name: "corrupt index replaced", setup: func(t *testing.T, base, dir string) string {
			mkdirForTest(t, dir)
			writeFileForTest(t, filepath.Join(dir, indexFile), "{")
			return makeClone(t, filepath.Join(base, "widgets"), "git@github.com:acme/widgets.git")
		}, want: func(base string) map[string][]clone {
			return map[string][]clone{"github.com/acme/widgets": {{filepath.Join(base, "widgets"), false, now}}}
		}},
		{name: "cap drops the oldest folder with all its keys", setup: func(t *testing.T, base, dir string) string {
			writeIndexForTest(t, dir, oldIndex(t, base))
			return makeClone(t, filepath.Join(base, "widgets"), "git@github.com:acme/widgets.git")
		}, want: func(base string) map[string][]clone {
			index := oldIndex(t, base)
			delete(index, "git.example.com/old/r0")
			delete(index, "git.example.com/fork/r0")
			index["github.com/acme/widgets"] = []clone{{filepath.Join(base, "widgets"), false, now}}
			return index
		}},
		{name: "cap counts folders, not keys", setup: func(t *testing.T, base, dir string) string {
			index := oldIndex(t, base)
			delete(index, "git.example.com/old/r0")
			delete(index, "git.example.com/fork/r0")
			writeIndexForTest(t, dir, index)
			return makeClone(t, filepath.Join(base, "widgets"), "git@github.com:acme/widgets.git", "git@github.com:me/widgets.git")
		}, want: func(base string) map[string][]clone {
			index := oldIndex(t, base)
			delete(index, "git.example.com/old/r0")
			delete(index, "git.example.com/fork/r0")
			index["github.com/acme/widgets"] = []clone{{filepath.Join(base, "widgets"), false, now}}
			index["github.com/me/widgets"] = []clone{{filepath.Join(base, "widgets"), false, now}}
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
			if tc.locked {
				holdLock(t, dir)
			}
			if err := record(dir, work, now); (err != nil) != tc.wantErr {
				t.Fatalf("record error = %v, want error %t", err, tc.wantErr)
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
				// Nothing to record creates no folder or lock either.
				if _, err := os.Stat(dir); !tc.locked && !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("config folder stat = %v, want no folder", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if want := (index{Repos: tc.want(base)}); !reflect.DeepEqual(got, want) {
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
// oldest, old0, has a second key, git.example.com/fork/r0. The folders exist
// so pruning keeps them.
func oldIndex(t *testing.T, base string) map[string][]clone {
	t.Helper()
	index := map[string][]clone{}
	for i := range maxCheckouts {
		folder := filepath.Join(base, fmt.Sprintf("old%d", i))
		mkdirForTest(t, folder)
		index[fmt.Sprintf("git.example.com/old/r%d", i)] = []clone{{folder, false, earlier.Add(time.Duration(i) * time.Second)}}
	}
	index["git.example.com/fork/r0"] = index["git.example.com/old/r0"]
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

// A failure is reported by the first chat it happens in, not by the next
// ones, until a record in a checkout that works forgets it.
func TestRecordReportsOnce(t *testing.T) {
	type step struct {
		// folder is where the chat starts, relative to base: broken and
		// broken2 are checkouts with malformed .git files, widgets a clone,
		// noremote a clone without remotes, plain no checkout.
		folder  string
		wantErr bool
	}
	cases := []struct {
		name  string
		steps []step
	}{
		{"first failure reported", []step{{"broken", true}}},
		{"same failure not repeated", []step{{"broken", true}, {"broken", false}}},
		{"other failure reported", []step{{"broken", true}, {"broken2", true}, {"broken", true}}},
		{"record in a clone forgets it", []step{{"broken", true}, {"widgets", false}, {"broken", true}}},
		// Outside a checkout nothing is touched, the failure included.
		{"chat outside a checkout keeps it", []step{{"broken", true}, {"plain", false}, {"broken", false}}},
		// A checkout with nothing to record and nothing recorded touches
		// nothing either.
		{"chat in a checkout without remotes keeps it", []step{{"broken", true}, {"noremote", false}, {"broken", false}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := tempDir(t)
			dir := filepath.Join(base, "config")
			for _, name := range []string{"broken", "broken2"} {
				mkdirForTest(t, filepath.Join(base, name))
				writeFileForTest(t, filepath.Join(base, name, ".git"), "not a gitdir\n")
			}
			makeClone(t, filepath.Join(base, "widgets"), "git@github.com:acme/widgets.git")
			makeClone(t, filepath.Join(base, "noremote"))
			mkdirForTest(t, filepath.Join(base, "plain"))
			for i, s := range tc.steps {
				if err := record(dir, filepath.Join(base, s.folder), now); (err != nil) != s.wantErr {
					t.Fatalf("step %d in %s: record error = %v, want error %t", i, s.folder, err, s.wantErr)
				}
			}
		})
	}
}

func TestRecordConcurrent(t *testing.T) {
	base := tempDir(t)
	dir := filepath.Join(base, "config")
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := range 8 {
		work := makeClone(t, filepath.Join(base, fmt.Sprintf("w%d", i)), "git@github.com:acme/widgets.git")
		wg.Go(func() { errs <- record(dir, work, now) })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	// A busy lock skips a record, so at least the first one landed.
	got, err := readIndexForTest(dir)
	if err != nil || len(got.Repos["github.com/acme/widgets"]) == 0 {
		t.Fatalf("index = %v, %v; want a decodable index with entries", got, err)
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

// holdLock holds the index lock in dir until the test ends, as another chat
// recording would.
func holdLock(t *testing.T, dir string) {
	t.Helper()
	mkdirForTest(t, dir)
	lock := flock.New(filepath.Join(dir, indexFile+".lock"))
	if err := lock.Lock(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := lock.Unlock(); err != nil {
			t.Error(err)
		}
	})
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

func recordForTest(t *testing.T, dir, work string, at time.Time) {
	t.Helper()
	if err := record(dir, work, at); err != nil {
		t.Fatal(err)
	}
}

func readIndexForTest(dir string) (index, error) {
	raw, err := os.ReadFile(filepath.Join(dir, indexFile))
	if err != nil {
		return index{}, err
	}
	var idx index
	return idx, json.Unmarshal(raw, &idx)
}

func writeIndexForTest(t *testing.T, dir string, repos map[string][]clone) {
	t.Helper()
	raw, err := json.Marshal(index{Repos: repos})
	if err != nil {
		t.Fatal(err)
	}
	mkdirForTest(t, dir)
	writeFileForTest(t, filepath.Join(dir, indexFile), string(raw))
}
