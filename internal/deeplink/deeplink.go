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
	"github.com/datadog-labs/bits-cli/internal/auth"
	"github.com/datadog-labs/bits-cli/internal/textsafe"
)

const (
	scheme = "datadog-bits-cli"
	host   = "open"
	// maxPromptRunes keeps a draft short enough to review before sending.
	maxPromptRunes = 5000
	// maxPromptLines keeps a draft no taller than the composer lets the user
	// type, which bounds the cost of redrawing it on every key.
	maxPromptLines = 500
)

// Link is what a deep link asks Bits to open. A new parameter becomes a new
// field.
type Link struct {
	Conversation string
	OrgUUID      string
	Site         string
	DraftPrompt  string
}

var (
	errInvalidLink         = errors.New("invalid link")
	errInvalidConversation = errors.New("invalid conversation id")
	errOrgUUIDCount        = errors.New("link must have at most one org_uuid parameter")
	errInvalidOrgUUID      = errors.New("invalid org uuid")
	errSiteCount           = errors.New("link must have at most one site parameter")
	errInvalidSite         = errors.New("invalid site")
	errInvalidPrompt       = errors.New("invalid prompt")
)

// Parse validates raw as datadog-bits-cli://open?conversation=<id>[&q=<prompt>]
// or datadog-bits-cli://open?q=<prompt>, either optionally with org_uuid and
// site, and returns its link. Unknown query parameters are ignored. It returns
// "invalid conversation id" when the conversation is not a conversation ID,
// "invalid prompt" when q is repeated or not a prompt, an org_uuid or site
// error when either is repeated or invalid, and "invalid link" for anything
// else, including a repeated conversation or a link with neither a
// conversation nor a prompt. Errors never echo raw: the link comes from
// outside and may be crafted to mislead.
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
	if len(query["q"]) > 1 {
		return Link{}, errInvalidPrompt
	}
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
	link := Link{Conversation: conversation}
	if orgUUIDs := query["org_uuid"]; len(orgUUIDs) > 0 {
		if len(orgUUIDs) > 1 {
			return Link{}, errOrgUUIDCount
		}
		if !auth.ValidOrgUUID(orgUUIDs[0]) {
			return Link{}, errInvalidOrgUUID
		}
		link.OrgUUID = orgUUIDs[0]
	}
	if sites := query["site"]; len(sites) > 0 {
		if len(sites) > 1 {
			return Link{}, errSiteCount
		}
		siteHost, err := auth.ValidateSiteHost(sites[0])
		if err != nil {
			if errors.Is(err, auth.ErrSiteConfiguration) {
				return Link{}, err
			}
			return Link{}, errInvalidSite
		}
		link.Site = siteHost
	}
	if !validPrompt(prompt) {
		return Link{}, errInvalidPrompt
	}
	link.DraftPrompt = prompt
	return link, nil
}

// validPrompt checks the decoded value, which percent-encoding hides from the
// raw-string check. Invisible characters would let the model read text the
// user cannot see: format characters, default-ignorable marks, variation
// selectors, whose runs can hide a payload behind one glyph, and line and
// paragraph separators, which render as nothing. Newlines are the only
// control characters allowed, and a plain space the only space separator: the
// composer draws every other space, such as a no-break space, as a plain one,
// turns a tab into spaces and drops the replacement character U+FFFD, which
// valid UTF-8 may encode, so the draft sent would differ from the one
// reviewed, or one holding U+FFFD would never load.
func validPrompt(prompt string) bool {
	if !utf8.ValidString(prompt) || utf8.RuneCountInString(prompt) > maxPromptRunes || strings.Count(prompt, "\n") >= maxPromptLines {
		return false
	}
	var previous rune // 0 at the start, where nothing precedes
	for _, r := range prompt {
		// A Braille blank is a symbol, not a space, but can draw as one.
		if (unicode.IsControl(r) && r != '\n') || (unicode.Is(unicode.Zs, r) && r != ' ') || r == '\u2800' || r == utf8.RuneError {
			return false
		}
		invisible := unicode.In(r, unicode.Cf, unicode.Other_Default_Ignorable_Code_Point, unicode.Variation_Selector, unicode.Zl, unicode.Zp)
		// Bidi controls are format characters too, and none composes.
		if invisible && !composes(previous, r) {
			return false
		}
		previous = r
	}
	return true
}

// composes allows the invisible characters that emoji sequences and some
// scripts need, one at a time, so that no run of them can hide text: a joiner,
// as in the technologist emoji or after a virama, and a text or emoji
// presentation selector, as in a red heart (U+2764 U+FE0F). Neither may start
// the prompt, follow whitespace or follow a joiner. A selector may not follow
// a mark either, which variation selectors also are; a joiner may, as in the
// heart on fire (U+2764 U+FE0F U+200D U+1F525).
//
// NOTE: whether the characters around them actually form a sequence is not
// checked, so a single one between unrelated characters renders as nothing.
// Flag emoji built from tag characters, such as England's, are rejected.
func composes(previous, r rune) bool {
	if previous == 0 || unicode.Is(unicode.White_Space, previous) || joiner(previous) {
		return false
	}
	switch {
	case joiner(r):
		return true
	case r == '\ufe0e' || r == '\ufe0f':
		return !unicode.Is(unicode.M, previous)
	}
	return false
}

func joiner(r rune) bool { return r == '\u200c' || r == '\u200d' }

// Build returns the canonical link for l.
func Build(l Link) string {
	values := url.Values{}
	if l.Conversation != "" {
		values.Set("conversation", l.Conversation)
	}
	if l.OrgUUID != "" {
		values.Set("org_uuid", l.OrgUUID)
	}
	if l.Site != "" {
		values.Set("site", l.Site)
	}
	if l.DraftPrompt != "" {
		values.Set("q", l.DraftPrompt)
	}
	u := url.URL{
		Scheme:   scheme,
		Host:     host,
		RawQuery: values.Encode(),
	}
	return u.String()
}
