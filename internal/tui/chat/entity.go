package chat

import (
	"net/url"
	"strings"

	"github.com/datadog-labs/bits-cli/internal/tui/cards"
)

// A tag carries its entity in the OSC 8 hyperlink params, so a cell knows
// what it shows after glamour wraps and indents the line. Params are
// colon-separated key=value pairs, so the tag is query-escaped.
const refParamKey = "bits-entity="

func refParam(r cards.Ref) string { return refParamKey + url.QueryEscape(r.Tag()) }

// refFromParams returns the entity a cell's hyperlink params carry.
func refFromParams(params string) cards.Ref {
	for param := range strings.SplitSeq(params, ":") {
		value, ok := strings.CutPrefix(param, refParamKey)
		if !ok {
			continue
		}
		tag, err := url.QueryUnescape(value)
		if err != nil {
			return cards.Ref{}
		}
		r, _ := cards.ParseTag(tag)
		return r
	}
	return cards.Ref{}
}
