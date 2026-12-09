package deeplink

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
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
// config.worktree are ignored; links need only ordinary clones.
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
	raw, err := os.ReadFile(dotGit)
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
	common, err := os.ReadFile(filepath.Join(gitDir, "commondir"))
	if errors.Is(err, fs.ErrNotExist) {
		return &checkout{root: root, config: filepath.Join(gitDir, "config")}, nil
	}
	if err != nil {
		return nil, err
	}
	commonDir := resolve(gitDir, strings.TrimSpace(string(common)))
	return &checkout{root: root, worktree: true, config: filepath.Join(commonDir, "config")}, nil
}

// resolve interprets path relative to base, as git does for gitdir and
// commondir.
func resolve(base, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(base, path)
}

// githubRepos returns the sorted GitHub slugs that the remotes in the git
// config at path fetch from.
// NOTE: include, includeIf, insteadOf, legacy [remote.name] sections, and
// continuation lines are not read; ordinary clones do not use them.
func githubRepos(path string) ([]string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	repos := map[string]bool{}
	inRemote := false
	for line := range strings.Lines(string(raw)) {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if line[0] == '[' {
			inRemote = isRemoteSection(line)
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !inRemote || !ok || !strings.EqualFold(strings.TrimSpace(key), "url") {
			continue
		}
		if repo, ok := githubRepo(configValue(value)); ok {
			repos[repo] = true
		}
	}
	return slices.Sorted(maps.Keys(repos)), nil
}

// isRemoteSection reports whether line opens a [remote "name"] section.
// Section names are case-insensitive.
func isRemoteSection(line string) bool {
	name, rest, ok := strings.Cut(line[1:], " ")
	if !ok {
		name, rest, ok = strings.Cut(line[1:], "\t")
	}
	return ok && strings.EqualFold(name, "remote") && strings.HasPrefix(strings.TrimSpace(rest), `"`)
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
// fails validation instead of becoming a letter.
func unescape(c byte) byte {
	switch c {
	case 'n':
		return '\n'
	case 't':
		return '\t'
	case 'b':
		return '\b'
	}
	return c
}

// githubRepo returns the lowercase owner/name a remote URL fetches from
// github.com, or false for any other remote.
func githubRepo(remote string) (string, bool) {
	if strings.ContainsAny(remote, "?#") {
		return "", false
	}
	var host, path string
	if strings.Contains(remote, "://") {
		u, err := url.Parse(remote)
		if err != nil {
			return "", false
		}
		host, path = strings.ToLower(u.Hostname()), u.Path
		switch u.Scheme {
		case "https", "http", "git":
			if u.Port() != "" || host != "github.com" && host != "www.github.com" {
				return "", false
			}
		case "ssh":
			if !githubSSHHost(host) {
				return "", false
			}
		default:
			return "", false
		}
	} else {
		// scp-like syntax, [user@]host:path. A slash before the colon makes
		// it a local path, as git decides.
		hostPart, rest, ok := strings.Cut(remote, ":")
		if !ok || strings.Contains(hostPart, "/") {
			return "", false
		}
		if at := strings.LastIndex(hostPart, "@"); at >= 0 {
			hostPart = hostPart[at+1:]
		}
		host, path = strings.ToLower(hostPart), rest
		if !githubSSHHost(host) {
			return "", false
		}
	}
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	repo, err := validRepo(path)
	return repo, err == nil
}

// githubSSHHost accepts github.com and a one-label alias under it, such as
// ssh.github.com or an SSO alias like org.github.com. Over HTTPS those names
// are other services (gist.github.com), so only SSH accepts them.
// NOTE: aliases from ~/.ssh/config (github-work:o/n) cannot be mapped
// without reading it, so they are not recorded.
func githubSSHHost(host string) bool {
	if host == "github.com" {
		return true
	}
	label, ok := strings.CutSuffix(host, ".github.com")
	if !ok || label == "" {
		return false
	}
	for i := range len(label) {
		if !isAlphanumeric(label[i]) && label[i] != '-' {
			return false
		}
	}
	return true
}
