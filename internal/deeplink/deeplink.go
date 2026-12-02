// Package deeplink parses and builds the datadog-bits-cli:// links that open
// Bits from outside the terminal.
package deeplink

import (
	"errors"
	"fmt"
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
)

// Link is what a deep link asks Bits to open. A new parameter becomes a new
// field.
type Link struct {
	Conversation string
}

// Parse validates raw as datadog-bits-cli://open?conversation=<id> and returns
// its link. Unknown query parameters are ignored. Errors never echo raw: the
// link comes from outside and may be crafted to mislead.
func Parse(raw string) (Link, error) {
	// This check runs on the raw string, before decoding. Parameters added
	// later must also validate their decoded values.
	if !utf8.ValidString(raw) {
		return Link{}, errors.New("link is not valid UTF-8")
	}
	for _, r := range raw {
		if unicode.IsControl(r) || textsafe.IsBidiControl(r) {
			return Link{}, errors.New("link contains control characters")
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return Link{}, errors.New("link is not a valid URL")
	}
	// net/url lowercases the scheme, which RFC 3986 makes case-insensitive.
	if u.Scheme != scheme {
		return Link{}, fmt.Errorf("link scheme is %q, want %q", u.Scheme, scheme)
	}
	if u.Opaque != "" {
		return Link{}, fmt.Errorf("link must start with %s://", scheme)
	}
	if u.User != nil {
		return Link{}, errors.New("link must not contain user information")
	}
	if !strings.EqualFold(u.Host, host) {
		return Link{}, fmt.Errorf("link host is %q, want %q", u.Host, host)
	}
	if u.Path != "" && u.Path != "/" {
		return Link{}, fmt.Errorf("link path is %q, want none", u.Path)
	}
	if strings.Contains(raw, "#") {
		return Link{}, errors.New("link must not contain a fragment")
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return Link{}, errors.New("link query is malformed")
	}
	ids := query["conversation"]
	if len(ids) != 1 {
		return Link{}, fmt.Errorf("link needs exactly one conversation parameter, got %d", len(ids))
	}
	if !agent.ValidConversationID(ids[0]) {
		return Link{}, fmt.Errorf("conversation %q is not a lowercase UUID", ids[0])
	}
	return Link{Conversation: ids[0]}, nil
}

// Build returns the canonical link for l.
func Build(l Link) string {
	u := url.URL{
		Scheme:   scheme,
		Host:     host,
		RawQuery: url.Values{"conversation": {l.Conversation}}.Encode(),
	}
	return u.String()
}
