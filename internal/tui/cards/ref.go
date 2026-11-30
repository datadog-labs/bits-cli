package cards

import (
	"net/url"
	"strings"
	"unicode"
)

// Kind is a kind of Datadog entity the assistant tags in its answers.
type Kind uint8

const (
	Service Kind = iota
	Team
	Host
)

// kinds is indexed by Kind. The server's prompt asks the model to write
// entities as inline code tags such as `service:checkout-api`; key is the tag
// key. page is the entity's web route built from the tag alone, nil when the
// route needs a lookup.
var kinds = [...]struct {
	key  string
	page func(key string) string
}{
	Service: {key: "service", page: func(name string) string {
		return "/apm/entity/" + url.PathEscape("service:"+name)
	}},
	// A team page is /teams/{uuid}/{handle}: the tag has no uuid.
	Team: {key: "team"},
	Host: {key: "host", page: func(name string) string {
		return "/infrastructure?" + url.Values{"host": {name}}.Encode()
	}},
}

// Key returns the tag key of the kind, such as "service".
func (k Kind) Key() string { return kinds[k].key }

// Ref names one entity. It is comparable; the zero value is no entity.
type Ref struct {
	Kind Kind
	// Key is the tag value: a service name, a team handle, a host name.
	Key string
}

// ParseTag reads a tag such as service:checkout-api. Values with spaces are
// prose in code, not tags.
func ParseTag(tag string) (Ref, bool) {
	key, value, ok := strings.Cut(tag, ":")
	if !ok || value == "" || strings.ContainsFunc(value, unicode.IsSpace) {
		return Ref{}, false
	}
	for kind, k := range kinds {
		if k.key == key {
			return Ref{Kind: Kind(kind), Key: value}, true
		}
	}
	return Ref{}, false
}

// Tag returns the entity as the assistant writes it.
func (r Ref) Tag() string { return r.Kind.Key() + ":" + r.Key }

// Page returns the entity's root-relative web route, or "" when it has none
// without a lookup.
func (r Ref) Page() string {
	if page := kinds[r.Kind].page; page != nil {
		return page(r.Key)
	}
	return ""
}
