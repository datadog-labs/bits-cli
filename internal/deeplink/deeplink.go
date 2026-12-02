// Package deeplink parses and builds the datadog-bits-cli:// links that open
// Bits from outside the terminal.
package deeplink

import (
	"errors"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/textsafe"
)

const (
	scheme = "datadog-bits-cli"
	host   = "open"
	// maxPromptRunes bounds a prefilled prompt to what a person can review
	// before sending it.
	maxPromptRunes = 5000
)

// Link is what a deep link asks Bits to open. A new parameter becomes a new
// field.
type Link struct {
	Conversation string
	// Prompt is a draft for the composer; it is never sent without the user.
	Prompt string
}

var (
	errInvalidLink         = errors.New("invalid link")
	errConversationCount   = errors.New("link needs exactly one conversation parameter")
	errInvalidConversation = errors.New("invalid conversation id")
	errInvalidPrompt       = errors.New("invalid prompt")
)

// Parse validates raw as datadog-bits-cli://open?conversation=<id>[&q=<prompt>]
// and returns its link. Unknown query parameters are ignored. It returns one of
// four errors: "invalid link" when raw is not a datadog-bits-cli://open link,
// "link needs exactly one conversation parameter" when the conversation
// parameter is missing or repeated, "invalid conversation id" when its value
// is not a conversation ID, and "invalid prompt" when q is repeated or not a
// prompt. Errors never echo raw: the link comes from outside and may be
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
	prompt := query.Get("q")
	if len(query["q"]) > 1 || !validPrompt(prompt) {
		return Link{}, errInvalidPrompt
	}
	return Link{Conversation: ids[0], Prompt: prompt}, nil
}

// validPrompt checks the decoded prompt, which the raw-string check cannot
// see: percent-encoding can carry any byte. Newlines and tabs are ordinary
// prompt text; invisible format characters are not, since the model would
// read text the user cannot see.
func validPrompt(prompt string) bool {
	if !utf8.ValidString(prompt) || utf8.RuneCountInString(prompt) > maxPromptRunes {
		return false
	}
	for _, r := range prompt {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return false
		}
		if textsafe.IsBidiControl(r) || (unicode.Is(unicode.Cf, r) && !joiner(r)) {
			return false
		}
	}
	return true
}

// joiner reports whether r is a zero-width joiner or non-joiner, the format
// characters that emoji sequences and some scripts need.
//
// NOTE: flag emoji built from tag characters, such as England's, are
// rejected with the other tag characters.
func joiner(r rune) bool { return r == '\u200c' || r == '\u200d' }

// Build returns the canonical link for l.
func Build(l Link) string {
	query := url.Values{"conversation": {l.Conversation}}
	if l.Prompt != "" {
		query.Set("q", l.Prompt)
	}
	u := url.URL{
		Scheme:   scheme,
		Host:     host,
		RawQuery: query.Encode(),
	}
	return u.String()
}
