package repos

import (
	"net/url"
	"strings"
)

// Limits GitHub enforces on account and repository names.
const (
	maxOwnerBytes = 39
	maxNameBytes  = 100
)

// githubRepo returns the lowercase owner/name a remote URL fetches from
// github.com, or false for any other remote. GitHub matches both parts
// case-insensitively.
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
	owner, name, ok := strings.Cut(path, "/")
	if !ok || !validOwner(owner) || !validName(name) {
		return "", false
	}
	return strings.ToLower(path), true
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

func validOwner(s string) bool {
	if len(s) == 0 || len(s) > maxOwnerBytes || s[0] == '-' {
		return false
	}
	for i := range len(s) {
		if !isAlphanumeric(s[i]) && s[i] != '-' {
			return false
		}
	}
	return true
}

func validName(s string) bool {
	if len(s) == 0 || len(s) > maxNameBytes || s == "." || s == ".." {
		return false
	}
	for i := range len(s) {
		if !isAlphanumeric(s[i]) && !strings.ContainsRune("._-", rune(s[i])) {
			return false
		}
	}
	return true
}

func isAlphanumeric(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9'
}
