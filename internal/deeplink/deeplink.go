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
	// maxPromptRunes keeps a draft short enough to review before sending.
	maxPromptRunes = 5000
)

// Link is what a deep link asks Bits to open. A new parameter becomes a new
// field.
type Link struct {
	Conversation string
	DraftPrompt  string
}

var (
	errInvalidLink         = errors.New("invalid link")
	errInvalidConversation = errors.New("invalid conversation id")
	errInvalidPrompt       = errors.New("invalid prompt")
)

// Parse validates raw as datadog-bits-cli://open?conversation=<id>[&q=<prompt>]
// or datadog-bits-cli://open?q=<prompt> and returns its link. Unknown query
// parameters are ignored. It returns one of three errors: "invalid conversation
// id" when the conversation is not a conversation ID, "invalid prompt" when q
// is repeated or not a prompt, and "invalid link" for anything else,
// including a repeated conversation or a link with neither a conversation nor
// a prompt. Errors never echo raw: the link comes from outside and may be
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
	prompt := query.Get("q")
	// A link without a conversation starts a new one, which only a draft
	// gives a reason to open.
	if len(ids) > 1 || (len(ids) == 0 && prompt == "") {
		return Link{}, errInvalidLink
	}
	conversation := query.Get("conversation")
	if len(ids) == 1 && !agent.ValidConversationID(conversation) {
		return Link{}, errInvalidConversation
	}
	if len(query["q"]) > 1 || !validPrompt(prompt) {
		return Link{}, errInvalidPrompt
	}
	return Link{Conversation: conversation, DraftPrompt: prompt}, nil
}

// validPrompt checks the decoded value, which percent-encoding hides from the
// raw-string check. Invisible characters would let the model read text the
// user cannot see.
func validPrompt(prompt string) bool {
	if !utf8.ValidString(prompt) || utf8.RuneCountInString(prompt) > maxPromptRunes {
		return false
	}
	for _, r := range prompt {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return false
		}
		if textsafe.IsBidiControl(r) || (unicode.In(r, unicode.Cf, unicode.Other_Default_Ignorable_Code_Point) && !joiner(r)) {
			return false
		}
	}
	return true
}

// joiner allows the invisible characters emoji sequences need.
//
// NOTE: flag emoji built from tag characters, such as England's, are rejected.
func joiner(r rune) bool { return r == '\u200c' || r == '\u200d' }

// Build returns the canonical link for l.
func Build(l Link) string {
	query := url.Values{}
	if l.Conversation != "" {
		query.Set("conversation", l.Conversation)
	}
	if l.DraftPrompt != "" {
		query.Set("q", l.DraftPrompt)
	}
	u := url.URL{
		Scheme:   scheme,
		Host:     host,
		RawQuery: query.Encode(),
	}
	return u.String()
}
