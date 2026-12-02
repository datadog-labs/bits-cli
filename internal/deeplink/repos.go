package deeplink

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/datadog-labs/bits-cli/internal/config"
	"github.com/gofrs/flock"
)

const (
	indexFile = "repos.json"
	// maxCheckouts bounds the folders in the index across all repositories,
	// so it stays small however many folders Bits starts in.
	maxCheckouts = 256
)

// clone is one local checkout of a repository in the index.
type clone struct {
	Path     string    `json:"path"`
	Worktree bool      `json:"worktree"`
	LastSeen time.Time `json:"last_seen"`
}

// RememberCheckout records the GitHub checkout workDir is in, so a link
// naming one of its repositories can open it. A folder outside a GitHub
// checkout records nothing.
func RememberCheckout(workDir string, now time.Time) error {
	dir, err := config.Dir()
	if err != nil {
		return err
	}
	return remember(dir, workDir, now)
}

// Clones returns the recorded folders that are still clones of repo, a
// lowercase owner/name, in the order a link should try them.
func Clones(repo string) ([]string, error) {
	dir, err := config.Dir()
	if err != nil {
		return nil, err
	}
	return clones(dir, repo)
}

func remember(dir, workDir string, now time.Time) (err error) {
	co, err := findCheckout(workDir)
	if err != nil || co == nil {
		return err
	}
	repos, err := githubRepos(co.config)
	// A worktree whose main repository was deleted has no config; it is no
	// clone to record, and reporting it would repeat at every exit.
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil || len(repos) == 0 {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// Another chat recording at the same moment has the index; this one never
	// waits and records again at its next start.
	lock := flock.New(filepath.Join(dir, indexFile+".lock"))
	locked, err := lock.TryLock()
	if err != nil {
		return fmt.Errorf("lock repository index: %w", err)
	}
	if !locked {
		return nil
	}
	defer func() {
		if unlockErr := lock.Unlock(); unlockErr != nil {
			err = errors.Join(err, fmt.Errorf("unlock repository index: %w", unlockErr))
		}
	}()

	path := filepath.Join(dir, indexFile)
	index, err := loadIndex(path)
	if err != nil {
		return err
	}
	type entry struct {
		repo  string
		clone clone
	}
	var entries []entry
	for repo, clones := range index {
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
	// The cap counts folders, so a folder keeps all its slugs or goes.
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
	index = map[string][]clone{}
	for _, e := range entries {
		if _, ok := lastSeen[e.clone.Path]; ok {
			index[e.repo] = append(index[e.repo], e.clone)
		}
	}
	raw, err := json.Marshal(index)
	if err != nil {
		return err
	}
	return writeReposFile(path, raw)
}

// clones prefers a main clone to a worktree, since a worktree is often
// checked out for one branch, then the most recently used. Each candidate is
// checked again because its folder or remotes may have changed since.
func clones(dir, repo string) ([]string, error) {
	index, err := loadIndex(filepath.Join(dir, indexFile))
	if err != nil {
		return nil, err
	}
	candidates := index[repo]
	slices.SortStableFunc(candidates, func(a, b clone) int {
		if a.Worktree != b.Worktree {
			if b.Worktree {
				return -1
			}
			return 1
		}
		return b.LastSeen.Compare(a.LastSeen)
	})
	var paths []string
	for _, c := range candidates {
		if isClone(c.Path, repo) {
			paths = append(paths, c.Path)
		}
	}
	return paths, nil
}

// isClone reports whether path is still the top of a checkout with a remote
// on repo.
func isClone(path, repo string) bool {
	co, err := findCheckout(path)
	if err != nil || co == nil || co.root != path {
		return false
	}
	repos, err := githubRepos(co.config)
	return err == nil && slices.Contains(repos, repo)
}

// loadIndex treats a missing or corrupt index as empty, so the next record
// replaces it. Any other read error is returned: rewriting an index that
// could not be read would wipe it.
func loadIndex(path string) (map[string][]clone, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string][]clone{}, nil
	}
	if err != nil {
		return nil, err
	}
	var index map[string][]clone
	if json.Unmarshal(raw, &index) != nil || index == nil {
		return map[string][]clone{}, nil
	}
	return index, nil
}

// writeReposFile replaces path atomically, so readers need no lock and an
// abandoned write leaves the old index.
// NOTE: link handler registration needs the same atomic write; share one
// helper once both exist.
func writeReposFile(path string, data []byte) (err error) {
	f, err := os.CreateTemp(filepath.Dir(path), ".repos-*.tmp")
	if err != nil {
		return err
	}
	defer func() {
		if err == nil {
			return
		}
		if removeErr := os.Remove(f.Name()); removeErr != nil {
			err = errors.Join(err, removeErr)
		}
	}()
	if _, err := f.Write(data); err != nil {
		return errors.Join(err, f.Close())
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
