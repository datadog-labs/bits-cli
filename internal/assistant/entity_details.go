package assistant

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"
)

// Entity details are what a client shows about one Datadog entity the
// assistant tagged in its answer, such as service:checkout-api. Each lookup
// takes the tag's value and reports a missing entity as ErrNotFound.

// Link is a labeled URL an entity points to, such as a runbook or a repo.
type Link struct {
	Name string `json:"name"`
	Type string `json:"type"` // the catalog's link type (repo, doc, runbook…); "" for team and incident links
	URL  string `json:"url"`
}

// Contact is a way to reach a service's owners.
type Contact struct {
	Name    string `json:"name"`
	Type    string `json:"type"` // email, slack, microsoft-teams…
	Contact string `json:"contact"`
}

// Service is a service from the Software Catalog. Services APM discovered
// without a definition carry only their name.
type Service struct {
	Name        string
	DisplayName string
	Description string
	Owner       string // usually a team handle, but the catalog accepts any text
	Tags        []string
	Lifecycle   string
	Tier        string
	Type        string
	Languages   []string
	Links       []Link
	Contacts    []Contact
}

// LookupService fetches the catalog entry of the service named name.
func (c *Client) LookupService(ctx context.Context, name string) (Service, error) {
	// The catalog reads each include from its own parameter: a comma list
	// silently includes nothing. includeDiscovered returns services APM sees
	// but no definition declares.
	query := url.Values{
		"filter[ref]":       {"service:" + name},
		"include":           {"schema"},
		"includeDiscovered": {"true"},
	}
	var document struct {
		Data []struct {
			Attributes struct {
				Name        string   `json:"name"`
				DisplayName string   `json:"displayName"`
				Description string   `json:"description"`
				Owner       string   `json:"owner"`
				Tags        []string `json:"tags"`
			} `json:"attributes"`
		} `json:"data"`
		Included []struct {
			Type       string `json:"type"`
			Attributes struct {
				Schema struct {
					Metadata struct {
						Links    []Link    `json:"links"`
						Contacts []Contact `json:"contacts"`
					} `json:"metadata"`
					Spec struct {
						Lifecycle string   `json:"lifecycle"`
						Tier      string   `json:"tier"`
						Type      string   `json:"type"`
						Languages []string `json:"languages"`
					} `json:"spec"`
				} `json:"schema"`
			} `json:"attributes"`
		} `json:"included"`
	}
	if err := c.getJSON(ctx, "/api/v2/catalog/entity", query, &document); err != nil {
		return Service{}, fmt.Errorf("look up service %q: %w", name, err)
	}
	if len(document.Data) == 0 {
		return Service{}, fmt.Errorf("look up service %q: %w", name, ErrNotFound)
	}
	entity := document.Data[0].Attributes
	out := Service{
		Name: entity.Name, DisplayName: entity.DisplayName, Description: entity.Description,
		Owner: entity.Owner, Tags: entity.Tags,
	}
	for _, included := range document.Included {
		if included.Type != "schema" {
			continue
		}
		schema := included.Attributes.Schema
		out.Lifecycle, out.Tier, out.Type = schema.Spec.Lifecycle, schema.Spec.Tier, schema.Spec.Type
		out.Languages = schema.Spec.Languages
		out.Links, out.Contacts = schema.Metadata.Links, schema.Metadata.Contacts
		break
	}
	return out, nil
}

// ServiceHealth is how APM sees a service over the last hour in the org's
// default environment.
type ServiceHealth struct {
	Status  string         // ok, warning, or critical
	Signals []HealthSignal // what makes it warning or critical, in the server's order
	Traffic *ServiceTraffic
}

// HealthSignal is one reason for a service's health, such as two paging
// monitors alerting.
type HealthSignal struct {
	Status    string `json:"status"` // warning or critical
	Type      string `json:"type"`   // paging_monitor_alert, watchdog_anomaly, active_incident…
	Count     int    `json:"count"`
	RootCause string `json:"root_cause"`
}

// ServiceTraffic is the request rate, error rate, and latency of a service's
// primary operation.
type ServiceTraffic struct {
	RequestsPerSecond float64
	ErrorPercent      float64
	LatencyP95        time.Duration
}

// serviceHealthWindow is the span a card's health and traffic cover.
const serviceHealthWindow = time.Hour

// LookupServiceHealth fetches the health and traffic of the service named
// name. It reports a service APM has no data for as ErrNotFound.
func (c *Client) LookupServiceHealth(ctx context.Context, name string) (ServiceHealth, error) {
	now := time.Now()
	query := url.Values{
		"filter[from]":           {strconv.FormatInt(now.Add(-serviceHealthWindow).Unix(), 10)},
		"filter[to]":             {strconv.FormatInt(now.Unix(), 10)},
		"filter[entity.id_tags]": {"service:" + name},
		"filter[columns]":        {"SERVICE_NAME,REQUESTS_PER_SECOND,ERRORS_PERCENTAGE,LATENCY_P95"},
		"include":                {"entity.service_health"},
	}
	var document struct {
		Data []struct {
			Attributes struct {
				ServiceHealth struct {
					Status          string         `json:"status"`
					CriticalSignals []HealthSignal `json:"critical_signals"`
					WarningSignals  []HealthSignal `json:"warning_signals"`
				} `json:"service_health"`
				Stats *struct {
					RequestsPerSecond float64 `json:"requests_per_second"`
					ErrorsPercentage  float64 `json:"errors_percentage"`
					LatencyP95        float64 `json:"latency_p95"` // nanoseconds
				} `json:"stats"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := c.getJSON(ctx, "/api/unstable/apm/entities", query, &document); err != nil {
		return ServiceHealth{}, fmt.Errorf("look up health of service %q: %w", name, err)
	}
	if len(document.Data) == 0 {
		return ServiceHealth{}, fmt.Errorf("look up health of service %q: %w", name, ErrNotFound)
	}
	attributes := document.Data[0].Attributes
	health := attributes.ServiceHealth
	out := ServiceHealth{
		Status:  health.Status,
		Signals: append(health.CriticalSignals, health.WarningSignals...),
	}
	if stats := attributes.Stats; stats != nil {
		out.Traffic = &ServiceTraffic{
			RequestsPerSecond: stats.RequestsPerSecond,
			ErrorPercent:      stats.ErrorsPercentage,
			LatencyP95:        time.Duration(stats.LatencyP95),
		}
	}
	return out, nil
}

// MonitorCount is how many monitors matching a search are in one state.
type MonitorCount struct {
	Status string `json:"name"` // OK, Alert, Warn, No Data…
	Count  int    `json:"count"`
}

// CountMonitors counts the monitors tagged tag by state, in the server's
// order.
func (c *Client) CountMonitors(ctx context.Context, tag string) ([]MonitorCount, error) {
	// One result per page: only the counts across all matches are read.
	var document struct {
		Counts struct {
			Status []MonitorCount `json:"status"`
		} `json:"counts"`
	}
	if err := c.searchMonitors(ctx, tag, "", 1, &document); err != nil {
		return nil, fmt.Errorf("count monitors of %q: %w", tag, err)
	}
	return document.Counts.Status, nil
}

// MonitorMatches holds the first page of alerting monitors and the total across pages.
type MonitorMatches struct {
	Monitors []MonitorSummary
	Total    int
}

// MonitorSummary identifies a search result without fetching its details.
type MonitorSummary struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// AlertingMonitors reads up to ten monitors with the tag that are currently in Alert.
func (c *Client) AlertingMonitors(ctx context.Context, tag string) (MonitorMatches, error) {
	var document struct {
		Monitors []MonitorSummary `json:"monitors"`
		Metadata struct {
			Total int `json:"total_count"`
		} `json:"metadata"`
	}
	if err := c.searchMonitors(ctx, tag, " status:alert", 10, &document); err != nil {
		return MonitorMatches{}, fmt.Errorf("list alerting monitors of %q: %w", tag, err)
	}
	return MonitorMatches{Monitors: document.Monitors, Total: document.Metadata.Total}, nil
}

func (c *Client) searchMonitors(ctx context.Context, tag, filter string, limit int, dst any) error {
	query := url.Values{"query": {tag + filter}, "per_page": {strconv.Itoa(limit)}}
	return c.getJSON(ctx, "/api/v1/monitor/search", query, dst)
}

// Team is a Datadog team.
type Team struct {
	ID          string
	Name        string
	Handle      string
	Summary     string
	Description string
	UserCount   int
	Links       []Link // in the team's order
}

// LookupTeam fetches the team whose handle is handle.
func (c *Client) LookupTeam(ctx context.Context, handle string) (Team, error) {
	// The keyword matches fuzzily and does not rank the exact handle first, so
	// take the largest page the API allows: a short handle such as sre
	// matches more teams than the default page holds.
	// NOTE: a handle whose team falls past the first 100 matches reads as not
	// found; no filter matches handles exactly, and walking pages costs more
	// than the rare miss.
	query := url.Values{
		"filter[keyword]": {handle},
		"include":         {"team_links"},
		"page[size]":      {"100"},
	}
	var document struct {
		Data     []teamResource     `json:"data"`
		Included []teamLinkResource `json:"included"`
	}
	if err := c.getJSON(ctx, "/api/v2/team", query, &document); err != nil {
		return Team{}, fmt.Errorf("look up team %q: %w", handle, err)
	}
	for _, team := range document.Data {
		if team.Attributes.Handle == handle {
			return team.team(document.Included), nil
		}
	}
	return Team{}, fmt.Errorf("look up team %q: %w", handle, ErrNotFound)
}

// LookupTeamByID fetches the team whose UUID is id, as search names teams.
func (c *Client) LookupTeamByID(ctx context.Context, id string) (Team, error) {
	var document struct {
		Data     teamResource       `json:"data"`
		Included []teamLinkResource `json:"included"`
	}
	query := url.Values{"include": {"team_links"}}
	if err := c.getJSON(ctx, "/api/v2/team/"+url.PathEscape(id), query, &document); err != nil {
		return Team{}, fmt.Errorf("look up team %s: %w", id, err)
	}
	return document.Data.team(document.Included), nil
}

// teamResource is a team as the teams API returns it.
type teamResource struct {
	ID         string `json:"id"`
	Attributes struct {
		Name        string `json:"name"`
		Handle      string `json:"handle"`
		Summary     string `json:"summary"`
		Description string `json:"description"`
		UserCount   int    `json:"user_count"`
	} `json:"attributes"`
}

type teamLinkResource struct {
	Type       string `json:"type"`
	Attributes struct {
		TeamID   string `json:"team_id"`
		Label    string `json:"label"`
		URL      string `json:"url"`
		Position int    `json:"position"`
	} `json:"attributes"`
}

// team is the team r with its links among included, which a response holds
// for every team it returns.
func (r teamResource) team(included []teamLinkResource) Team {
	out := Team{
		ID: r.ID, Name: r.Attributes.Name, Handle: r.Attributes.Handle,
		Summary: r.Attributes.Summary, Description: r.Attributes.Description,
		UserCount: r.Attributes.UserCount,
	}
	var links []teamLinkResource
	for _, l := range included {
		if l.Type == "team_links" && l.Attributes.TeamID == r.ID {
			links = append(links, l)
		}
	}
	slices.SortStableFunc(links, func(a, b teamLinkResource) int { return cmp.Compare(a.Attributes.Position, b.Attributes.Position) })
	for _, l := range links {
		out.Links = append(out.Links, Link{Name: l.Attributes.Label, URL: l.Attributes.URL})
	}
	return out
}

// Host contains the inventory fields displayed for a single host.
type Host struct {
	Name         string `json:"name"`
	Up           *bool  `json:"up"`
	Muted        bool   `json:"is_muted"`
	LastReported int64  `json:"last_reported_time"` // Unix seconds
	Metrics      struct {
		CPU    *float64 `json:"cpu"`
		IOWait *float64 `json:"iowait"`
		Load   *float64 `json:"load"`
	} `json:"metrics"`
	Meta struct {
		Platform     string `json:"platform"`
		AgentVersion string `json:"agent_version"`
	} `json:"meta"`
}

// ErrAmbiguousHost means inventory could not establish a unique host for the name.
var ErrAmbiguousHost = errors.New("could not resolve a unique host")

// LookupHost looks for an exact name or alias among the first five results
// of each filter. A host record includes metadata that can run to tens of KB,
// so the lookup bounds both response size and requests.
func (c *Client) LookupHost(ctx context.Context, name string) (Host, error) {
	const limit = 5
	aliases := make(map[string]Host)
	var incomplete bool
	for _, filter := range []string{"host:" + name, name} {
		var document struct {
			TotalMatching int `json:"total_matching"`
			Hosts         []struct {
				Host
				Aliases []string `json:"aliases"`
			} `json:"host_list"`
		}
		query := url.Values{"filter": {filter}, "count": {strconv.Itoa(limit)}}
		if err := c.getJSON(ctx, "/api/v1/hosts", query, &document); err != nil {
			return Host{}, fmt.Errorf("look up host %q: %w", name, err)
		}
		// Another candidate can own the same alias. Only a canonical name
		// is conclusive when the bounded lookup leaves candidates unread.
		if total := document.TotalMatching; total > len(document.Hosts) || total == 0 && len(document.Hosts) == limit {
			incomplete = true
		}
		for _, h := range document.Hosts {
			if h.Name == name {
				return h.Host, nil
			}
			if h.Name != "" && slices.Contains(h.Aliases, name) {
				aliases[h.Name] = h.Host
			}
		}
	}
	if incomplete || len(aliases) > 1 {
		return Host{}, fmt.Errorf("look up host %q: %w", name, ErrAmbiguousHost)
	}
	for _, h := range aliases {
		return h, nil
	}
	return Host{}, fmt.Errorf("look up host %q: %w", name, ErrNotFound)
}

// Monitor is a Datadog monitor.
type Monitor struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
	Type string `json:"type"` // query alert, service check, slo alert…
	// State is the monitor's overall state: OK, Alert, Warn, No Data…
	State string `json:"overall_state"`
	// Since is when State began, zero when the server does not say.
	Since time.Time `json:"overall_state_modified"`
	// Priority runs from 1, the highest, to 5; 0 when unset.
	Priority int      `json:"priority"`
	Query    string   `json:"query"`
	Tags     []string `json:"tags"`
}

// LookupMonitor fetches the monitor whose id is id.
func (c *Client) LookupMonitor(ctx context.Context, id string) (Monitor, error) {
	var m Monitor
	if err := c.getJSON(ctx, "/api/v1/monitor/"+url.PathEscape(id), nil, &m); err != nil {
		return Monitor{}, fmt.Errorf("look up monitor %s: %w", id, err)
	}
	return m, nil
}

// Incident is a Datadog incident.
type Incident struct {
	PublicID int64
	Title    string
	Severity string // SEV-1 to SEV-5, or UNKNOWN
	// State is the incident's state: active, stable, resolved, or one the
	// org defined. Category is what the state means: live, resolved, or
	// completed.
	State, Category  string
	Created          time.Time
	CustomerImpacted bool
	// Services are service names, Teams team handles.
	Services, Teams []string
	// Channels link the Slack channels the incident is run in.
	Channels []Link
}

// LookupIncident fetches the incident whose public id, the number its page
// shows, is id, and the Slack channels of its integrations.
func (c *Client) LookupIncident(ctx context.Context, id string) (Incident, error) {
	type values struct {
		Value []string `json:"value"`
	}
	var document struct {
		Data struct {
			Attributes struct {
				PublicID         int64     `json:"public_id"`
				Title            string    `json:"title"`
				Severity         string    `json:"severity"`
				State            string    `json:"state"`
				Created          time.Time `json:"created"`
				CustomerImpacted bool      `json:"customer_impacted"`
				Fields           struct {
					Category struct {
						Value string `json:"value"`
					} `json:"state_category"`
					Services values `json:"services"`
					Teams    values `json:"teams"`
				} `json:"fields"`
			} `json:"attributes"`
		} `json:"data"`
		Included []struct {
			Type       string `json:"type"`
			Attributes struct {
				// Each integration's metadata has its own shape: a Slack
				// one lists channels.
				Metadata struct {
					Channels []struct {
						Name string `json:"channel_name"`
						URL  string `json:"redirect_url"`
					} `json:"channels"`
				} `json:"metadata"`
			} `json:"attributes"`
		} `json:"included"`
	}
	query := url.Values{"include": {"integrations"}}
	if err := c.getJSON(ctx, "/api/v2/incidents/"+url.PathEscape(id), query, &document); err != nil {
		return Incident{}, fmt.Errorf("look up incident %s: %w", id, err)
	}
	a := document.Data.Attributes
	out := Incident{
		PublicID: a.PublicID, Title: a.Title, Severity: a.Severity, State: a.State, Category: a.Fields.Category.Value,
		Created: a.Created, CustomerImpacted: a.CustomerImpacted, Services: a.Fields.Services.Value, Teams: a.Fields.Teams.Value,
	}
	for _, included := range document.Included {
		if included.Type != "incident_integrations" {
			continue
		}
		for _, ch := range included.Attributes.Metadata.Channels {
			out.Channels = append(out.Channels, Link{Name: ch.Name, URL: ch.URL})
		}
	}
	return out, nil
}

// IncidentMessage is a message of an incident's timeline, such as one its
// responders posted in its Slack channel, or one a bot did.
type IncidentMessage struct {
	Author string
	At     time.Time
	Text   string // markdown
}

// incidentTimelineLimit is as many timeline cells as one request reads.
const incidentTimelineLimit = 1000

// IncidentMessages fetches the messages of the timeline of the incident whose
// public id is id, in the order they were posted. Other cells, such as state
// changes, are left out.
// NOTE: an incident with more cells than incidentTimelineLimit loses the
// newest; it is the most a page holds.
func (c *Client) IncidentMessages(ctx context.Context, id string) ([]IncidentMessage, error) {
	query := url.Values{"page[limit]": {strconv.Itoa(incidentTimelineLimit)}}
	var document struct {
		Data []struct {
			Attributes struct {
				CellType string `json:"cell_type"`
				// DisplayTime is when the message was posted, such as in
				// Slack, which can precede the cell.
				DisplayTime time.Time `json:"display_time"`
				Created     time.Time `json:"created"`
				Content     struct {
					Author struct {
						Name string `json:"name"`
					} `json:"author"`
					Content string `json:"content"`
				} `json:"content"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := c.getJSON(ctx, "/api/v2/incidents/"+url.PathEscape(id)+"/timeline", query, &document); err != nil {
		return nil, fmt.Errorf("read the timeline of incident %s: %w", id, err)
	}
	var out []IncidentMessage
	for _, cell := range document.Data {
		a := cell.Attributes
		if a.CellType != "markdown" {
			continue
		}
		at := a.DisplayTime
		if at.IsZero() {
			at = a.Created
		}
		out = append(out, IncidentMessage{Author: a.Content.Author.Name, At: at, Text: a.Content.Content})
	}
	// The server orders cells by when they were made, which a message
	// imported from Slack can follow by seconds.
	slices.SortStableFunc(out, func(a, b IncidentMessage) int { return a.At.Compare(b.At) })
	return out, nil
}

// Investigation is a Bits AI investigation returned by the v2 investigations API.
type Investigation struct {
	ID           string
	Title        string
	Status       string
	FinishedAt   time.Time
	Conclusions  []InvestigationConclusion
	Verification *InvestigationVerification
	Links        []InvestigationLink
}

// InvestigationConclusion is one conclusion attempt of an investigation.
type InvestigationConclusion struct {
	Title         string                     `json:"title"`
	Summary       string                     `json:"summary"`
	Description   string                     `json:"description"`
	AttemptNumber int                        `json:"attempt_number"`
	Verification  *InvestigationVerification `json:"verification,omitempty"`
}

// InvestigationVerification reports the verifier's caveats and suggested
// follow-up directions, notably when an investigation needs direction.
type InvestigationVerification struct {
	Outcome            string                   `json:"outcome"`
	Caveats            []string                 `json:"caveats"`
	ProposedDirections []InvestigationDirection `json:"proposed_directions"`
}

// InvestigationDirection is one follow-up direction proposed by the verifier.
type InvestigationDirection struct {
	Title            string `json:"title"`
	SuggestedMessage string `json:"suggested_message"`
}

// InvestigationLink ties an investigation to another Datadog resource such as
// an incident.
type InvestigationLink struct {
	Type string `json:"link_type"`
	ID   string `json:"link_id"`
}

// InvestigationSummary is one entry from a list of investigations linked to a
// monitor or an incident.
type InvestigationSummary struct {
	ID     string
	Title  string
	Status string
}

// LookupInvestigation fetches one Bits AI investigation by UUID.
func (c *Client) LookupInvestigation(ctx context.Context, id string) (Investigation, error) {
	var document struct {
		Data struct {
			ID         string `json:"id"`
			Attributes struct {
				Title        string                     `json:"title"`
				Status       string                     `json:"status"`
				FinishedAt   string                     `json:"latest_finished_at"`
				Conclusions  []InvestigationConclusion  `json:"conclusions"`
				Verification *InvestigationVerification `json:"conclusion_verification"`
				Links        []InvestigationLink        `json:"links"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := c.getJSON(ctx, "/api/v2/bits-ai/investigations/"+url.PathEscape(id), nil, &document); err != nil {
		return Investigation{}, fmt.Errorf("look up investigation %s: %w", id, err)
	}
	a := document.Data.Attributes
	out := Investigation{
		ID:           cmp.Or(document.Data.ID, id),
		Title:        a.Title,
		Status:       a.Status,
		Conclusions:  a.Conclusions,
		Verification: a.Verification,
		Links:        a.Links,
	}
	// latest_finished_at is an RFC3339 string omitted while running; parse
	// tolerantly so an empty string does not fail the lookup.
	if a.FinishedAt != "" {
		if ts, err := time.Parse(time.RFC3339, a.FinishedAt); err == nil {
			out.FinishedAt = ts
		}
	}
	return out, nil
}

// IncidentInvestigations lists Bits AI investigations linked to the incident
// whose public id is id.
func (c *Client) IncidentInvestigations(ctx context.Context, id string) ([]InvestigationSummary, error) {
	var document struct {
		Data struct {
			Attributes struct {
				Investigations []struct {
					UUID   string `json:"uuid"`
					Title  string `json:"title"`
					Status string `json:"status"`
				} `json:"investigations"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := c.getJSON(ctx, "/api/v2/bits-ai/investigations/incidents/"+url.PathEscape(id), nil, &document); err != nil {
		return nil, fmt.Errorf("list investigations for incident %s: %w", id, err)
	}
	invs := document.Data.Attributes.Investigations
	if len(invs) == 0 {
		return nil, nil
	}
	out := make([]InvestigationSummary, 0, len(invs))
	for _, inv := range invs {
		out = append(out, InvestigationSummary{ID: inv.UUID, Title: inv.Title, Status: inv.Status})
	}
	return out, nil
}

// MonitorInvestigations lists up to limit Bits AI investigations for the
// monitor whose id is monitorID, along with the total count reported by the API.
func (c *Client) MonitorInvestigations(ctx context.Context, monitorID string, limit int) ([]InvestigationSummary, int, error) {
	if limit <= 0 {
		return nil, 0, nil
	}
	query := url.Values{
		"filter[monitor_id]": {monitorID},
		"page[limit]":        {strconv.Itoa(limit)},
	}
	var document struct {
		Data []struct {
			ID         string `json:"id"`
			Attributes struct {
				Title  string `json:"title"`
				Status string `json:"status"`
			} `json:"attributes"`
		} `json:"data"`
		Meta struct {
			Page struct {
				Total int `json:"total"`
			} `json:"page"`
		} `json:"meta"`
	}
	if err := c.getJSON(ctx, "/api/v2/bits-ai/investigations", query, &document); err != nil {
		return nil, 0, fmt.Errorf("list investigations for monitor %s: %w", monitorID, err)
	}
	var out []InvestigationSummary
	if len(document.Data) > 0 {
		out = make([]InvestigationSummary, 0, len(document.Data))
		for _, item := range document.Data {
			out = append(out, InvestigationSummary{
				ID:     item.ID,
				Title:  item.Attributes.Title,
				Status: item.Attributes.Status,
			})
		}
	}
	return out, max(document.Meta.Page.Total, len(out)), nil
}

// getJSON GETs path with query and decodes the JSON response into dst.
func (c *Client) getJSON(ctx context.Context, path string, query url.Values, dst any) (err error) {
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	resp, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, resp.Body.Close()) }()
	return decodeJSONBody(dst, resp.Body, maxResponseBodyBytes)
}
