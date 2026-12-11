package cards

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"uuid"

	"github.com/datadog-labs/bits-cli/internal/assistant"
)

// Catalog reads Datadog entity details for entity cards and their expanded views.
type Catalog interface {
	LookupService(ctx context.Context, name string) (assistant.Service, error)
	LookupServiceHealth(ctx context.Context, name string) (assistant.ServiceHealth, error)
	CountMonitors(ctx context.Context, tag string) ([]assistant.MonitorCount, error)
	AlertingMonitors(ctx context.Context, tag string) (assistant.MonitorMatches, error)
	LookupTeam(ctx context.Context, handle string) (assistant.Team, error)
	LookupTeamByID(ctx context.Context, id string) (assistant.Team, error)
	LookupHost(ctx context.Context, name string) (assistant.Host, error)
	LookupMonitor(ctx context.Context, id string) (assistant.Monitor, error)
	LookupIncident(ctx context.Context, id string) (assistant.Incident, error)
	IncidentMessages(ctx context.Context, id string) ([]assistant.IncidentMessage, error)
	LookupInvestigation(ctx context.Context, id string) (assistant.Investigation, error)
	IncidentInvestigations(ctx context.Context, id string) ([]assistant.InvestigationSummary, error)
	MonitorInvestigations(ctx context.Context, id string, limit int) ([]assistant.InvestigationSummary, int, error)
}

// Kind is a kind of Datadog entity the assistant tags in its answers.
type Kind uint8

const (
	Service Kind = iota
	Team
	Host
	Monitor
	Incident
	Investigation
)

// kinds is indexed by Kind. The server's prompt asks the model to write
// entities as inline code tags such as `service:checkout-api`; key is the tag
// key. page is the entity's web route built from the tag alone, nil when the
// route needs a lookup. missing says what a lookup that found nothing means:
// a tag can name a service the catalog lacks, and a catalog owner can be text
// that is no team. numeric kinds are keyed by a number, uuid kinds by a
// canonical hyphenated UUID. route is the page of a kind whose page is the
// route and the key, such as /monitors/12345, which ParseLink reads back.
// byID kinds are named by their ID, not their key, in search results and
// message context.
var kinds = [...]struct {
	key     string
	page    func(key string) string
	route   string
	missing string
	numeric bool
	uuid    bool
	byID    bool
}{
	Service: {key: "service", missing: "not in the Software Catalog", page: func(name string) string {
		return "/apm/entity/" + url.PathEscape("service:"+name)
	}},
	// A team page is /teams/{uuid}/{handle}: the tag has no uuid.
	// Search names a team by its UUID and has no handle.
	Team: {key: "team", missing: "not a Datadog team", byID: true},
	// The host list opens one host's details in its resource side panel, sp,
	// which looks the host up by hostname when resourceId is "na".
	Host: {key: "host", missing: "host not found in inventory", page: func(name string) string {
		hostname, err := json.Marshal(name)
		if err != nil {
			return ""
		}
		sp := `[{"i":"resource-catalog-main-panel","p":{"resourceType":"host","resourceId":"na","hostname":` + string(hostname) + `}}]`
		return "/infrastructure/hosts?" + url.Values{"sp": {sp}}.Encode()
	}},
	Monitor:  {key: "monitor", route: "/monitors/", missing: "no monitor has this id", numeric: true},
	Incident: {key: "incident", route: "/incidents/", missing: "no incident has this id", numeric: true},
	Investigation: {key: "investigation", missing: "no investigation has this id", uuid: true, page: func(id string) string {
		return "/bits-ai/investigations/" + id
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
	if kinds[kind].uuid {
		u, err := uuid.Parse(key)
		if err != nil || !strings.EqualFold(u.String(), key) {
			return Ref{}, false
		}
		key = u.String()
	}
	return Ref{Kind: kind, Key: key}, true
}

// ParseLink reads the entity the Datadog web page u shows: a monitor
// (/monitors/{id}), an incident (/incidents/{id}), an investigation
// (/bits-ai/investigations/{uuid} or /bits/investigations/{uuid}), or a
// service (/apm/entity/service:{name}, /apm/services/{name}, or the legacy
// /apm/service/{name}). Pages within one, such as a monitor's editor, and
// other routes are no entity. It reads the path alone: browser.Links.Route
// says whether a link is a route of the org.
func ParseLink(u *url.URL) (Ref, bool) {
	var segments []string
	for s := range strings.SplitSeq(strings.Trim(u.EscapedPath(), "/"), "/") {
		segment, err := url.PathUnescape(s)
		if err != nil || segment == "" {
			return Ref{}, false
		}
		segments = append(segments, segment)
	}
	for kind, k := range kinds {
		if k.route != "" && len(segments) == 2 && "/"+segments[0]+"/" == k.route {
			return parseKey(Kind(kind), segments[1])
		}
	}
	switch {
	case len(segments) == 3 && (segments[0] == "bits-ai" || segments[0] == "bits") && segments[1] == "investigations":
		return parseKey(Investigation, segments[2])
	case len(segments) == 3 && segments[0] == "apm" && (segments[1] == "services" || segments[1] == "service"):
		return parseKey(Service, segments[2])
	case len(segments) == 3 && segments[0] == "apm" && segments[1] == "entity":
		return serviceIdentity(segments[2])
	}
	return Ref{}, false
}

// serviceIdentity reads the service an APM entity page's identity tags name,
// such as "service:checkout-api,env:prod". Tags of a peer, such as
// peer.db.name, make the entity what the service calls, not the service.
func serviceIdentity(identityTags string) (Ref, bool) {
	var service string
	for tag := range strings.SplitSeq(identityTags, ",") {
		key, value, _ := strings.Cut(strings.TrimSpace(tag), ":")
		switch {
		case strings.HasPrefix(key, "peer."):
			return Ref{}, false
		case key == "service":
			service = value
		}
	}
	if service == "" {
		return Ref{}, false
	}
	return parseKey(Service, service)
}

// SearchRef returns the entity a search result or a message's context entity
// of entityType names by id, such as a team by its UUID, or false when the
// type names no kind or id names no entity of it.
func SearchRef(entityType, id string) (Ref, bool) {
	for kind, k := range kinds {
		if k.key != entityType {
			continue
		}
		if !k.byID {
			return parseKey(Kind(kind), id)
		}
		if id == "" {
			return Ref{}, false
		}
		return Ref{Kind: Kind(kind), ID: id}, true
	}
	return Ref{}, false
}

// Tag returns the entity as the assistant writes it.
func (r Ref) Tag() string { return r.Kind.Key() + ":" + r.Key }

// Lookup looks up the entity named by r and builds its card.
func Lookup(ctx context.Context, catalog Catalog, r Ref) (Card, error) {
	switch r.Kind {
	case Service:
		return lookupService(ctx, catalog, r)
	case Team:
		return lookupTeam(ctx, catalog, r)
	case Monitor:
		return lookupMonitor(ctx, catalog, r)
	case Incident:
		return lookupIncident(ctx, catalog, r)
	case Investigation:
		return lookupInvestigation(ctx, catalog, r)
	case Host:
		return lookupHost(ctx, catalog, r)
	}
	return Card{}, fmt.Errorf("unknown entity kind %d", r.Kind)
}

// Page returns the entity's root-relative web route, or "" when it has none
// without a lookup.
func (r Ref) Page() string {
	switch k := kinds[r.Kind]; {
	case k.route != "":
		return k.route + r.Key
	case k.page != nil:
		return k.page(r.Key)
	}
	return ""
}
