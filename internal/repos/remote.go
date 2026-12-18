package repos

import (
	"net/url"
	"strings"
)

const (
	// maxPathSegments leaves room for GitLab's 20 levels of subgroups.
	maxPathSegments = 32
	// maxKeyBytes bounds a key, host included.
	maxKeyBytes = 512
	// maxHostBytes and maxLabelBytes are DNS's limits.
	maxHostBytes  = 253
	maxLabelBytes = 63
)

// repoKey returns the lowercase host/path of the repository a remote URL
// fetches from, such as github.com/acme/widgets or gitlab.com/group/sub/app,
// or false for a remote that names no repository on a host. The user, port
// and a trailing .git are dropped.
//
// NOTE: the whole key is lowercased, as GitHub, GitLab and Bitbucket match
// paths case-insensitively and a link may name a repository in any case. On a
// case-sensitive server, repositories differing only in case share a key.
func repoKey(remote string) (string, bool) {
	if strings.ContainsAny(remote, "?#") {
		return "", false
	}
	var host, path string
	ssh := true
	if scheme, _, ok := strings.Cut(remote, "://"); ok {
		u, err := url.Parse(remote)
		if err != nil {
			return "", false
		}
		// Matched as written, as git does; url.Parse lowercases it.
		switch scheme {
		case "https", "http", "git":
			ssh = false
		case "ssh", "git+ssh", "ssh+git":
		default:
			return "", false
		}
		// The path as written: git sends it so, and a decoded one could
		// name a path the server never sees. Its escapes then fail
		// validation. Percent-encoded credentials are dropped.
		host, path = u.Hostname(), u.EscapedPath()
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
		host, path = hostPart, rest
	}
	path = strings.TrimSuffix(strings.TrimRight(strings.TrimPrefix(path, "/"), "/"), ".git")
	// Validated before lowercasing: strings.ToLower maps some non-ASCII
	// letters, such as the Kelvin sign, to ASCII ones.
	if len(host)+1+len(path) > maxKeyBytes || !validHost(host) || !validPath(path) {
		return "", false
	}
	host = strings.ToLower(host)
	if host == "www.github.com" || ssh && githubSSHHost(host) {
		host = "github.com"
	}
	return host + "/" + strings.ToLower(path), true
}

// githubSSHHost accepts a one-label alias under github.com, such as
// ssh.github.com or an SSO alias like org.github.com. Over HTTPS those names
// are other services, so only SSH maps them; gist.github.com is one over SSH
// too.
// NOTE: aliases from ~/.ssh/config cannot be mapped without reading it; one
// without a dot (github-work:o/n) is not recorded, one with a dot is
// recorded under the alias.
func githubSSHHost(host string) bool {
	label, ok := strings.CutSuffix(host, ".github.com")
	return ok && label != "gist" && !strings.Contains(label, ".") && validLabel(label)
}

// validHost accepts a DNS name of at least two labels. A single
// label is no host a remote can name without ~/.ssh/config, but it is what
// a Windows drive (C:/work) or an SSH alias looks like in scp-like syntax.
func validHost(host string) bool {
	if len(host) > maxHostBytes || !strings.Contains(host, ".") {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if !validLabel(label) {
			return false
		}
	}
	return true
}

func validLabel(label string) bool {
	if len(label) == 0 || len(label) > maxLabelBytes || label[0] == '-' || label[len(label)-1] == '-' {
		return false
	}
	for i := range len(label) {
		if !isAlphanumeric(label[i]) && label[i] != '-' {
			return false
		}
	}
	return true
}

// validPath accepts up to maxPathSegments segments of letters, digits, '.',
// '_' and '-', none empty, "." or "..".
func validPath(path string) bool {
	segments := strings.Split(path, "/")
	if len(segments) > maxPathSegments {
		return false
	}
	for _, s := range segments {
		if s == "" || s == "." || s == ".." {
			return false
		}
		for i := range len(s) {
			if !isAlphanumeric(s[i]) && !strings.ContainsRune("._-", rune(s[i])) {
				return false
			}
		}
	}
	return true
}

func isAlphanumeric(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9'
}
