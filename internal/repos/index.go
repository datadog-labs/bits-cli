package repos

import (
	"cmp"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/datadog-labs/bits-cli/internal/config"
)

const (
	indexFile = "repos.json"
	// maxCheckouts bounds the folders in the index across all repositories,
	// so it stays small however many folders Bits starts in.
	maxCheckouts = 256
)

// index is what the index file holds.
type index struct {
	// Repos maps each repository's key, its lowercase host/path such as
	// github.com/acme/widgets, to its checkouts, the most recently seen first.
	Repos map[string][]clone `json:"repos"`
	// Failure identifies the last failure already reported, so the next
	// chats retry it without printing it again.
	Failure string `json:"failure,omitempty"`
}

// clone is one local checkout of a repository in the index.
type clone struct {
	Path     string    `json:"path"`
	Worktree bool      `json:"worktree"`
	LastSeen time.Time `json:"last_seen"`
}

// Record records the git checkout workDir is in as seen at now, under the
// repositories its remotes fetch from. A folder outside a checkout, or in one
// whose remotes name none, records nothing. It returns an error only the
// first time a given failure happens; a record in a checkout that works
// forgets it, so it is reported again if it comes back.
func Record(workDir string, now time.Time) error {
	dir, err := config.Dir()
	if err != nil {
		return err
	}
	return record(dir, workDir, now)
}

// record records workDir's checkout in the index in dir. Another chat
// recording at the same moment holds the index; this one never waits and
// records again at its next start.
//
// NOTE: a failure to create, lock, read or write the index is reported at
// every exit: there is nowhere to remember it was reported. That is the case
// of a read-only config folder.
//
// NOTE: on a case-insensitive file system, a checkout opened through
// differently cased paths is recorded once for each.
func record(dir, workDir string, now time.Time) error {
	co, findErr := findCheckout(workDir)
	var repos []string
	if findErr == nil && co != nil {
		repos, findErr = repoKeys(co.config)
		// A worktree whose main repository was deleted has no config; it is
		// no clone to record, and reporting it would repeat at every exit.
		if errors.Is(findErr, fs.ErrNotExist) {
			findErr = nil
		}
	}
	// Without a repository to record nothing is touched, so a failure reported
	// before stays reported until a record in a checkout works.
	if findErr == nil && len(repos) == 0 {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(dir, indexFile)
	return config.TryLocked(path+".lock", func() error {
		idx, err := loadIndex(path)
		if err != nil {
			return err
		}
		if findErr != nil {
			// Only the first line identifies the failure: errors joined after
			// it, such as failing to remove a temporary file, name random
			// files. JSON would replace invalid UTF-8, and the key would
			// never match again.
			failure, _, _ := strings.Cut(findErr.Error(), "\n")
			failure = strings.ToValidUTF8(failure, "")
			if failure == idx.Failure {
				return nil
			}
			idx.Failure = failure
			return errors.Join(findErr, saveIndex(path, idx))
		}
		idx.Failure = ""
		idx.Repos = add(idx.Repos, co, repos, now)
		return saveIndex(path, idx)
	})
}

// add returns the index with co recorded for repos as seen at now, replacing
// what was recorded for co before, dropping folders known to be gone, and
// keeping the maxCheckouts most recently seen folders.
func add(prev map[string][]clone, co *checkout, repos []string, now time.Time) map[string][]clone {
	type entry struct {
		repo  string
		clone clone
	}
	var entries []entry
	for repo, clones := range prev {
		for _, c := range clones {
			// This checkout is replaced below by what its config says now.
			if c.Path == co.root {
				continue
			}
			// Only a folder known to be gone is dropped: an unmounted disk or
			// a locked folder may come back.
			if _, err := os.Stat(c.Path); errors.Is(err, fs.ErrNotExist) {
				continue
			}
			entries = append(entries, entry{repo, c})
		}
	}
	for _, repo := range repos {
		entries = append(entries, entry{repo, clone{Path: co.root, Worktree: co.worktree, LastSeen: now}})
	}
	// The cap counts folders, so a folder keeps all its keys or goes.
	lastSeen := map[string]time.Time{}
	for _, e := range entries {
		if e.clone.LastSeen.After(lastSeen[e.clone.Path]) {
			lastSeen[e.clone.Path] = e.clone.LastSeen
		}
	}
	folders := slices.SortedFunc(maps.Keys(lastSeen), func(a, b string) int {
		return cmp.Or(lastSeen[b].Compare(lastSeen[a]), strings.Compare(a, b))
	})
	for _, folder := range folders[min(len(folders), maxCheckouts):] {
		delete(lastSeen, folder)
	}
	slices.SortStableFunc(entries, func(a, b entry) int { return b.clone.LastSeen.Compare(a.clone.LastSeen) })
	next := map[string][]clone{}
	for _, e := range entries {
		if _, ok := lastSeen[e.clone.Path]; ok {
			next[e.repo] = append(next[e.repo], e.clone)
		}
	}
	return next
}

// loadIndex treats a missing or corrupt index as empty, so the next record
// replaces it. Any other read error is returned: rewriting an index that
// could not be read would wipe it.
func loadIndex(path string) (index, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return index{Repos: map[string][]clone{}}, nil
	}
	if err != nil {
		return index{}, err
	}
	var idx index
	if json.Unmarshal(raw, &idx) != nil {
		return index{Repos: map[string][]clone{}}, nil
	}
	if idx.Repos == nil {
		idx.Repos = map[string][]clone{}
	}
	return idx, nil
}

// saveIndex replaces the index atomically, so readers never see a partial
// index and an abandoned write leaves the previous one.
func saveIndex(path string, idx index) error {
	raw, err := json.Marshal(idx)
	if err != nil {
		return err
	}
	return config.WriteFile(path, raw)
}
