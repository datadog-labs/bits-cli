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
)

// Link is what a deep link asks Bits to open. A new parameter becomes a new
// field.
type Link struct {
	Conversation string
	OrgUUID      string
	Site         string
}

var (
	errInvalidLink         = errors.New("invalid link")
	errConversationCount   = errors.New("link needs exactly one conversation parameter")
	errInvalidConversation = errors.New("invalid conversation id")
	errOrgUUIDCount        = errors.New("link must have at most one org_uuid parameter")
	errInvalidOrgUUID      = errors.New("invalid org uuid")
	errSiteCount           = errors.New("link must have at most one site parameter")
	errInvalidSite         = errors.New("invalid site")
)

// Parse validates raw as datadog-bits-cli://open?conversation=<id> and returns
// its link. Unknown query parameters are ignored. It returns one of three
// errors: "invalid link" when raw is not a datadog-bits-cli://open link,
// "link needs exactly one conversation parameter" when the conversation
// parameter is missing or repeated, and "invalid conversation id" when its
// value is not a conversation ID. Errors never echo raw: the link comes from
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
	if len(ids) != 1 {
		return Link{}, errConversationCount
	}
	if !agent.ValidConversationID(ids[0]) {
		return Link{}, errInvalidConversation
	}
	link := Link{Conversation: ids[0]}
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
	return link, nil
}

// Build returns the canonical link for l.
func Build(l Link) string {
	values := url.Values{"conversation": {l.Conversation}}
	if l.OrgUUID != "" {
		values.Set("org_uuid", l.OrgUUID)
	}
	if l.Site != "" {
		values.Set("site", l.Site)
	}
	u := url.URL{
		Scheme:   scheme,
		Host:     host,
		RawQuery: values.Encode(),
	}
	return u.String()
}
