package cards

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"unicode"

	"github.com/datadog-labs/bits-cli/internal/agent"
)

// Kind is a kind of Datadog entity the assistant tags in its answers.
type Kind uint8

const (
	Service Kind = iota
	Team
	Host
	Monitor
	Incident
)

// kinds is indexed by Kind. The server's prompt asks the model to write
// entities as inline code tags such as `service:checkout-api`; key is the tag
// key. page is the entity's web route built from the tag alone, nil when the
// route needs a lookup. missing says what a lookup that found nothing means:
// a tag can name a service the catalog lacks, and a catalog owner can be text
// that is no team. numeric kinds are keyed by a number.
var kinds = [...]struct {
	key     string
	page    func(key string) string
	missing string
	numeric bool
}{
	Service: {key: "service", missing: "not in the Software Catalog", page: func(name string) string {
		return "/apm/entity/" + url.PathEscape("service:"+name)
	}},
	// A team page is /teams/{uuid}/{handle}: the tag has no uuid.
	Team: {key: "team", missing: "no Datadog team has this handle"},
	Host: {key: "host", page: func(name string) string {
		return "/infrastructure?" + url.Values{"host": {name}}.Encode()
	}},
	Monitor: {key: "monitor", missing: "no monitor has this id", numeric: true, page: func(id string) string {
		return "/monitors/" + id
	}},
	Incident: {key: "incident", missing: "no incident has this id", numeric: true, page: func(id string) string {
		return "/incidents/" + id
	}},
}

// Key returns the tag key of the kind, such as "service".
func (k Kind) Key() string { return kinds[k].key }

// Ref names one entity. It is comparable; the zero value is no entity.
type Ref struct {
	Kind Kind
	// Key is the tag value: a service name, a team handle, a host name.
	Key string
	// ID is what Datadog's context and search call the entity when that is
	// not Key, such as a team's UUID; "" from a tag, known once looked up.
	ID string
}

// ParseTag reads a tag such as service:checkout-api. Values with spaces are
// prose in code, not tags.
func ParseTag(tag string) (Ref, bool) {
	key, value, ok := strings.Cut(tag, ":")
	if !ok {
		return Ref{}, false
	}
	for kind, k := range kinds {
		if k.key == key {
			return parseKey(Kind(kind), value)
		}
	}
	return Ref{}, false
}

// parseKey returns the entity of kind keyed by key, or false when key cannot
// name one. A number is written one way, so one entity has one Ref.
func parseKey(kind Kind, key string) (Ref, bool) {
	if key == "" || strings.ContainsFunc(key, unicode.IsSpace) {
		return Ref{}, false
	}
	if kinds[kind].numeric {
		if n, err := strconv.ParseUint(key, 10, 63); err != nil || strconv.FormatUint(n, 10) != key || n == 0 {
			return Ref{}, false
		}
	}
	return Ref{Kind: kind, Key: key}, true
}

// Tag returns the entity as the assistant writes it.
func (r Ref) Tag() string { return r.Kind.Key() + ":" + r.Key }

// lookup returns how to look up an entity of the kind for its card, or nil
// when the kind has no card. A switch, not a kinds field: builders read
// kinds, so the table cannot hold them.
func (k Kind) lookup() func(context.Context, *agent.Engine, string) (Card, error) {
	switch k {
	case Service:
		return lookupService
	case Team:
		return lookupTeam
	case Monitor:
		return lookupMonitor
	case Incident:
		return lookupIncident
	case Host:
	}
	return nil
}

// HasCard reports whether the entity has a card; one without opens its page.
// No entity has none.
func (r Ref) HasCard() bool { return r != Ref{} && r.Kind.lookup() != nil }

// Lookup looks the entity up through engine and builds its card.
func Lookup(ctx context.Context, engine *agent.Engine, r Ref) (Card, error) {
	lookup := r.Kind.lookup()
	if lookup == nil {
		return Card{}, fmt.Errorf("%s has no card", r.Tag())
	}
	return lookup(ctx, engine, r.Key)
}

// Page returns the entity's root-relative web route, or "" when it has none
// without a lookup.
func (r Ref) Page() string {
	if page := kinds[r.Kind].page; page != nil {
		return page(r.Key)
	}
	return ""
}
