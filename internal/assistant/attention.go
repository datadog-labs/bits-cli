package assistant

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// incidentSearchWindow mirrors the web notification bell's 2-week declared
	// window so abandoned incidents do not linger indefinitely.
	incidentSearchWindow = 14 * 24 * time.Hour
	// stableIncidentCutoff drops stable incidents that have not changed in a day.
	stableIncidentCutoff = 24 * time.Hour
	// monitorTriggeredMinutes matches the web UI's 24-hour "Triggered Within"
	// filter on monitor groups search.
	monitorTriggeredMinutes = 1440
)

// AlertingMonitor is an unmuted monitor that recently triggered into Alert.
type AlertingMonitor struct {
	ID        int64
	Name      string
	Priority  int
	Triggered time.Time
}

// ActiveIncidents lists up to limit live incidents declared within the last
// 14 days where handle is a responder or the commander, newest first. Stable
// incidents unmodified for more than 24 hours are excluded. Requires
// incident_read.
// NOTE: reads one page of at least 20 search results before client-side state
// filtering, so a busy responder with many resolved incidents in the window
// can lose older live ones.
func (c *Client) ActiveIncidents(ctx context.Context, handle string, limit int, now time.Time) ([]Incident, error) {
	if handle == "" || limit <= 0 {
		return nil, nil
	}
	escaped := escapeSearchTerm(handle)
	start := now.Add(-incidentSearchWindow).Unix()
	end := now.Unix()
	query := url.Values{
		"query": {fmt.Sprintf(
			"(responder:%s OR commander.handle:%s) declared_after:%d declared_before:%d",
			escaped, escaped, start, end,
		)},
		"sort":        {"-created"},
		"page[size]":  {strconv.Itoa(max(20, limit))},
		"with_facets": {"false"},
	}
	var document struct {
		Data struct {
			Attributes struct {
				Incidents []struct {
					Data struct {
						Attributes struct {
							PublicID int64     `json:"public_id"`
							Title    string    `json:"title"`
							Severity string    `json:"severity"`
							State    string    `json:"state"`
							Declared time.Time `json:"declared"`
							Modified time.Time `json:"modified"`
							Fields   struct {
								Category struct {
									Value string `json:"value"`
								} `json:"state_category"`
							} `json:"fields"`
						} `json:"attributes"`
					} `json:"data"`
				} `json:"incidents"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := c.getJSON(ctx, "/api/v2/incidents/search", query, &document); err != nil {
		return nil, fmt.Errorf("search incidents: %w", err)
	}
	var incidents []Incident
	for _, result := range document.Data.Attributes.Incidents {
		a := result.Data.Attributes
		category := a.Fields.Category.Value
		if !isLiveIncident(a.State, category) {
			continue
		}
		if strings.EqualFold(a.State, "stable") {
			since := a.Modified
			if since.IsZero() {
				since = a.Declared
			}
			if !since.IsZero() && now.Sub(since) > stableIncidentCutoff {
				continue
			}
		}
		incidents = append(incidents, Incident{
			PublicID: a.PublicID,
			Title:    a.Title,
			Severity: a.Severity,
			State:    a.State,
			Category: category,
			Created:  a.Declared,
		})
	}
	if len(incidents) > limit {
		incidents = incidents[:limit]
	}
	return incidents, nil
}

// isLiveIncident reports whether an incident is still live: custom statuses
// report state_category; legacy orgs omit it and use active or stable.
func isLiveIncident(state, category string) bool {
	if category != "" {
		return category == "live"
	}
	return strings.EqualFold(state, "active") || strings.EqualFold(state, "stable")
}

// UserTeamHandles lists the handles of teams the authenticated user belongs to.
// Requires teams_read.
// NOTE: reads only the first page of 100 memberships.
func (c *Client) UserTeamHandles(ctx context.Context) ([]string, error) {
	query := url.Values{
		"filter[me]": {"true"},
		"page[size]": {"100"},
	}
	var document struct {
		Data []teamResource `json:"data"`
	}
	if err := c.getJSON(ctx, "/api/v2/team", query, &document); err != nil {
		return nil, fmt.Errorf("list user teams: %w", err)
	}
	handles := make([]string, 0, len(document.Data))
	for _, team := range document.Data {
		if h := strings.TrimSpace(team.Attributes.Handle); h != "" {
			handles = append(handles, h)
		}
	}
	return handles, nil
}

// RecentAlertingMonitors lists up to limit unmuted monitors that triggered into
// Alert within the last 24 hours and either notify handle directly or belong to
// one of teams, newest trigger first. Multiple alerting groups of the same
// monitor are collapsed into one entry. Requires monitors_read.
// NOTE: reads one page of at least 30 alerting groups before collapsing by
// monitor ID, so a single noisy multi-group monitor can crowd out other
// monitors.
func (c *Client) RecentAlertingMonitors(ctx context.Context, handle string, teams []string, limit int) ([]AlertingMonitor, error) {
	if limit <= 0 {
		return nil, nil
	}
	scope := monitorScopeClause(handle, teams)
	if scope == "" {
		return nil, nil
	}
	query := url.Values{
		"query":    {fmt.Sprintf("group_status:alert muted:false triggered:%d %s", monitorTriggeredMinutes, scope)},
		"sort":     {"triggered,desc"},
		"per_page": {strconv.Itoa(max(30, limit*3))},
	}
	var document struct {
		Groups []struct {
			MonitorID   int64  `json:"monitor_id"`
			MonitorName string `json:"monitor_name"`
			// Returned by the live endpoint, though omitted from the generated
			// v1 OpenAPI schema.
			Priority        int   `json:"priority"`
			LastTriggeredTS int64 `json:"last_triggered_ts"`
		} `json:"groups"`
	}
	if err := c.getJSON(ctx, "/api/v1/monitor/groups/search", query, &document); err != nil {
		return nil, fmt.Errorf("search alerting monitor groups: %w", err)
	}
	seen := make(map[int64]struct{}, len(document.Groups))
	monitors := make([]AlertingMonitor, 0, len(document.Groups))
	for _, g := range document.Groups {
		if g.MonitorID == 0 {
			continue
		}
		if _, dup := seen[g.MonitorID]; dup {
			continue
		}
		seen[g.MonitorID] = struct{}{}
		var triggered time.Time
		if g.LastTriggeredTS > 0 {
			triggered = time.Unix(g.LastTriggeredTS, 0).UTC()
		}
		monitors = append(monitors, AlertingMonitor{
			ID:        g.MonitorID,
			Name:      g.MonitorName,
			Priority:  g.Priority,
			Triggered: triggered,
		})
	}
	if len(monitors) > limit {
		monitors = monitors[:limit]
	}
	return monitors, nil
}

func monitorScopeClause(handle string, teams []string) string {
	var clauses []string
	if handle != "" {
		clauses = append(clauses, "notification:"+strconv.Quote(handle))
	}
	var quotedTeams []string
	for _, t := range teams {
		if t = strings.TrimSpace(t); t != "" {
			quotedTeams = append(quotedTeams, strconv.Quote(t))
		}
	}
	if len(quotedTeams) == 1 {
		clauses = append(clauses, "team:"+quotedTeams[0])
	} else if len(quotedTeams) > 1 {
		clauses = append(clauses, "team:("+strings.Join(quotedTeams, " OR ")+")")
	}
	switch len(clauses) {
	case 0:
		return ""
	case 1:
		return clauses[0]
	default:
		return "(" + strings.Join(clauses, " OR ") + ")"
	}
}

// escapeSearchTerm backslash-escapes the search grammar's reserved
// characters. Quoting instead would stop "responder" from matching the nested
// responder handles.
func escapeSearchTerm(term string) string {
	var escaped strings.Builder
	for _, r := range term {
		if strings.ContainsRune(" \t\n\r\u3000+-=&|><!(){}[]^\"~*?:\\", r) {
			escaped.WriteByte('\\')
		}
		escaped.WriteRune(r)
	}
	return escaped.String()
}
