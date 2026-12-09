// Package deeplink parses and builds the datadog-bits-cli:// links that open
// Bits from outside the terminal.
package deeplink

import (
	"errors"
	"net/url"
	"path/filepath"
	"runtime"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/textsafe"
)

const (
	scheme = "datadog-bits-cli"
	host   = "open"
)

// Link is what a deep link asks Bits to open. A new parameter becomes a new
// field.
type Link struct {
	Conversation string
	// Cwd is an absolute, clean local folder to run the session in; empty
	// means the link names none.
	Cwd string
	// Repo is a lowercase GitHub owner/name whose local clone the session
	// runs in when Cwd is unusable; empty means the link names none.
	Repo string
}

var (
	errInvalidLink         = errors.New("invalid link")
	errConversationCount   = errors.New("link needs exactly one conversation parameter")
	errInvalidConversation = errors.New("invalid conversation id")
	errInvalidCwd          = errors.New("invalid cwd")
	errInvalidRepo         = errors.New("invalid repo")
)

// Parse validates raw as
// datadog-bits-cli://open?conversation=<id>[&cwd=<path>][&repo=<owner/name>]
// and returns its link. Unknown query parameters are ignored. It returns one of
// five errors: "invalid link" when raw is not a datadog-bits-cli://open link,
// "link needs exactly one conversation parameter" when the conversation
// parameter is missing or repeated, "invalid conversation id" when its value is
// not a conversation ID, "invalid cwd" when cwd is repeated or not a path
// validCwd accepts, and "invalid repo" when repo is repeated or not a GitHub
// owner/name. Errors never echo raw: the link comes from outside and may be
// crafted to mislead.
func Parse(raw string) (Link, error) {
	// This check runs on the raw string, before decoding. Parameters added
	// later must also validate their decoded values.
	if !utf8.ValidString(raw) {
		return Link{}, errInvalidLink
	}
	for _, r := range raw {
		if unicode.IsControl(r) || textsafe.IsBidiControl(r) {
			return Link{}, errInvalidLink
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return Link{}, errInvalidLink
	}
	// net/url lowercases the scheme, which RFC 3986 makes case-insensitive.
	if u.Scheme != scheme || u.Opaque != "" || u.User != nil ||
		!strings.EqualFold(u.Host, host) ||
		(u.Path != "" && u.Path != "/") ||
		strings.Contains(raw, "#") {
		return Link{}, errInvalidLink
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return Link{}, errInvalidLink
	}
	ids := query["conversation"]
	if len(ids) != 1 {
		return Link{}, errConversationCount
	}
	if !agent.ValidConversationID(ids[0]) {
		return Link{}, errInvalidConversation
	}
	link := Link{Conversation: ids[0]}
	cwds := query["cwd"]
	if len(cwds) > 1 {
		return Link{}, errInvalidCwd
	}
	if len(cwds) == 1 {
		if !validCwd(cwds[0]) {
			return Link{}, errInvalidCwd
		}
		link.Cwd = filepath.Clean(cwds[0])
	}
	repos := query["repo"]
	if len(repos) > 1 {
		return Link{}, errInvalidRepo
	}
	if len(repos) == 1 {
		repo, err := validRepo(repos[0])
		if err != nil {
			return Link{}, err
		}
		link.Repo = repo
	}
	return link, nil
}

// Limits GitHub enforces on account and repository names.
const (
	maxOwnerBytes = 39
	maxNameBytes  = 100
)

// validRepo accepts a GitHub owner/name and returns it lowercase, because
// GitHub matches both case-insensitively.
func validRepo(s string) (string, error) {
	owner, name, ok := strings.Cut(s, "/")
	if !ok || !validOwner(owner) || !validName(name) {
		return "", errInvalidRepo
	}
	return strings.ToLower(s), nil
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

// maxCwdBytes is PATH_MAX on Linux; no usable folder needs more.
const maxCwdBytes = 4096

// validCwd accepts only an absolute local path that needs no interpretation,
// so the folder the link names is the folder Bits shows.
func validCwd(p string) bool {
	if len(p) > maxCwdBytes || !utf8.ValidString(p) {
		return false
	}
	for _, r := range p {
		// Format and separator runes are invisible once the notice escapes
		// them, so it would show a different path from the one opened.
		if unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp) {
			return false
		}
	}
	// Checked by hand so UNC and device paths are rejected on every GOOS;
	// filepath.IsAbs accepts them on Windows.
	if len(p) >= 2 && isSeparator(rune(p[0])) && isSeparator(rune(p[1])) {
		return false
	}
	if !filepath.IsAbs(p) || (runtime.GOOS == "windows" && len(filepath.VolumeName(p)) != 2) {
		return false
	}
	for _, segment := range strings.FieldsFunc(p, isSeparator) {
		if segment == ".." {
			return false
		}
	}
	clean := filepath.Clean(p)
	return p == clean || p == clean+string(filepath.Separator)
}

// isSeparator matches both separators on every GOOS so a link is judged the
// same wherever it is opened.
func isSeparator(r rune) bool { return r == '/' || r == '\\' }

// Build returns the canonical link for l.
func Build(l Link) string {
	query := url.Values{"conversation": {l.Conversation}}
	if l.Cwd != "" {
		query.Set("cwd", l.Cwd)
	}
	if l.Repo != "" {
		query.Set("repo", l.Repo)
	}
	u := url.URL{
		Scheme:   scheme,
		Host:     host,
		RawQuery: query.Encode(),
	}
	return u.String()
}
