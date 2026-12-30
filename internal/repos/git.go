// Package repos records where the git repositories Bits starts in are
// checked out.
package repos

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// checkout is a git working tree found from its files alone. Running git
// would run the repository's hooks and fsmonitor on every chat start.
type checkout struct {
	// root is the symlink-free top folder of the working tree.
	root string
	// worktree is set for a linked worktree (git worktree add).
	worktree bool
	// config is the repository's config file, shared by its worktrees.
	config string
}

// findCheckout returns the checkout dir is in, or nil when it is in none.
// NOTE: GIT_DIR, GIT_CEILING_DIRECTORIES, bare repositories, and
// config.worktree are ignored; ordinary clones and worktrees use none of them.
func findCheckout(dir string) (*checkout, error) {
	d, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	for {
		dotGit := filepath.Join(d, ".git")
		info, err := os.Stat(dotGit)
		switch {
		case err == nil && info.IsDir():
			return &checkout{root: d, config: filepath.Join(dotGit, "config")}, nil
		case err == nil:
			return linkedCheckout(d, dotGit)
		case !errors.Is(err, fs.ErrNotExist):
			return nil, err
		}
		parent := filepath.Dir(d)
		if parent == d {
			return nil, nil
		}
		d = parent
	}
}

// linkedCheckout reads a .git file, which worktrees, submodules, and
// separate git dirs use to point at their git directory.
func linkedCheckout(root, dotGit string) (*checkout, error) {
	raw, err := readGitFile(dotGit)
	if err != nil {
		return nil, err
	}
	gitDir, ok := strings.CutPrefix(strings.TrimSpace(string(raw)), "gitdir:")
	gitDir = strings.TrimSpace(gitDir)
	if !ok || gitDir == "" {
		return nil, fmt.Errorf("%s is not a gitdir file", dotGit)
	}
	gitDir = resolve(root, gitDir)
	// Deleting a main repository leaves its worktrees' .git files pointing
	// nowhere; those folders are no longer checkouts.
	_, err = os.Stat(gitDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// Only a worktree's git directory has a commondir, naming the main one.
	common, err := readGitFile(filepath.Join(gitDir, "commondir"))
	if errors.Is(err, fs.ErrNotExist) {
		return &checkout{root: root, config: filepath.Join(gitDir, "config")}, nil
	}
	if err != nil {
		return nil, err
	}
	commonDir := resolve(gitDir, strings.TrimSpace(string(common)))
	return &checkout{root: root, worktree: true, config: filepath.Join(commonDir, "config")}, nil
}

// maxGitFileBytes bounds what is read of each git file. Real ones are far
// smaller; the bound stops a file that never ends, such as a link to
// /dev/zero in an extracted archive, from exhausting memory.
const maxGitFileBytes = 256 << 10

// readGitFile reads the regular file at path, failing on anything else or on
// a file larger than maxGitFileBytes rather than reading part of it.
func readGitFile(path string) (_ []byte, err error) {
	// Checked before opening, since opening a FIFO waits for a writer, and
	// again once open, since path may have been replaced in between.
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := f.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()
	if info, err := f.Stat(); err != nil {
		return nil, err
	} else if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxGitFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxGitFileBytes {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, maxGitFileBytes)
	}
	return raw, nil
}

// resolve interprets path relative to base, as git does for gitdir and
// commondir.
func resolve(base, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(base, path)
}

// repoKeys returns the sorted keys of the repositories that the remotes in
// the git config at path fetch from. Git fetches from the first url of a
// remote, across repeated sections; the others are push destinations.
// NOTE: include, includeIf, insteadOf, legacy [remote.name] sections, a key
// on its section's line, continuation lines, and a leading byte order mark
// are not read; ordinary clones do not use them.
func repoKeys(path string) ([]string, error) {
	raw, err := readGitFile(path)
	if err != nil {
		return nil, err
	}
	fetchURLs := map[string]string{}
	remote, inRemote := "", false
	for line := range strings.Lines(string(raw)) {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if line[0] == '[' {
			remote, inRemote = remoteName(line)
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !inRemote || !ok || !strings.EqualFold(strings.TrimSpace(key), "url") {
			continue
		}
		u := configValue(value)
		if u == "" {
			// An empty url resets the remote's list, as git 2.46 does.
			delete(fetchURLs, remote)
		} else if _, ok := fetchURLs[remote]; !ok {
			fetchURLs[remote] = u
		}
	}
	keys := map[string]bool{}
	for _, u := range fetchURLs {
		if key, ok := repoKey(u); ok {
			keys[key] = true
		}
	}
	return slices.Sorted(maps.Keys(keys)), nil
}

// remoteName returns the name of the remote whose section line opens, as in
// [remote "name"], or false for any other section. Section names are
// case-insensitive; remote names are not.
func remoteName(line string) (string, bool) {
	i := strings.IndexAny(line, " \t")
	if i < 0 || !strings.EqualFold(line[1:i], "remote") {
		return "", false
	}
	quoted, ok := strings.CutPrefix(strings.TrimLeft(line[i:], " \t"), `"`)
	if !ok {
		return "", false
	}
	var b strings.Builder
	for j := 0; j < len(quoted); j++ {
		switch c := quoted[j]; {
		case c == '\\' && j+1 < len(quoted):
			j++
			b.WriteByte(quoted[j])
		case c == '"':
			return b.String(), strings.HasPrefix(quoted[j+1:], "]")
		default:
			b.WriteByte(c)
		}
	}
	return "", false
}

// configValue decodes a git config value: quotes group, backslash escapes,
// and an unquoted # or ; starts a comment.
func configValue(raw string) string {
	var b strings.Builder
	quoted := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		switch {
		case c == '"':
			quoted = !quoted
		case c == '\\' && i+1 < len(raw):
			i++
			b.WriteByte(unescape(raw[i]))
		case !quoted && (c == '#' || c == ';'):
			return strings.TrimSpace(b.String())
		default:
			b.WriteByte(c)
		}
	}
	return strings.TrimSpace(b.String())
}

// unescape maps git's escapes to their bytes, so an escaped newline or tab
// fails validation instead of becoming a letter. Git refuses a config with
// any other escape, so those map to NUL, which fails validation too.
func unescape(c byte) byte {
	switch c {
	case 'n':
		return '\n'
	case 't':
		return '\t'
	case 'b':
		return '\b'
	case '"', '\\':
		return c
	}
	return 0
}
