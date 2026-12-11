package assistant

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"testing"
	"time"
)

func TestLookupService(t *testing.T) {
	const found = `{
		"data": [{"attributes": {"name": "checkout-api", "displayName": "Checkout API", "description": "Takes orders.",
			"owner": "payments", "tags": ["tier:1"]}}],
		"included": [
			{"type": "relation", "attributes": {"schema": {"spec": {"tier": "wrong"}}}},
			{"type": "schema", "attributes": {"schema": {
				"metadata": {"links": [{"name": "Runbook", "type": "runbook", "url": "https://runbook"}],
					"contacts": [{"name": "On-call", "type": "slack", "contact": "#payments"}]},
				"spec": {"lifecycle": "production", "tier": "1", "type": "web", "languages": ["go"]}}}}
		]
	}`
	for _, tc := range []struct {
		name, body string
		status     int
		want       Service
		err        error
	}{
		{name: "defined", body: found, status: http.StatusOK, want: Service{
			Name: "checkout-api", DisplayName: "Checkout API", Description: "Takes orders.", Owner: "payments",
			Tags: []string{"tier:1"}, Lifecycle: "production", Tier: "1", Type: "web", Languages: []string{"go"},
			Links:    []Link{{Name: "Runbook", Type: "runbook", URL: "https://runbook"}},
			Contacts: []Contact{{Name: "On-call", Type: "slack", Contact: "#payments"}},
		}},
		{
			name: "discovered", body: `{"data": [{"attributes": {"name": "checkout-api"}}]}`, status: http.StatusOK,
			want: Service{Name: "checkout-api"},
		},
		{name: "unknown", body: `{"data": []}`, status: http.StatusOK, err: ErrNotFound},
		{name: "forbidden", body: `{"errors": ["Forbidden"]}`, status: http.StatusForbidden, err: ErrForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				want := url.Values{"filter[ref]": {"service:checkout-api"}, "include": {"schema"}, "includeDiscovered": {"true"}}
				if r.Method != http.MethodGet || r.URL.Path != "/api/v2/catalog/entity" || !reflect.DeepEqual(r.URL.Query(), want) {
					t.Errorf("request = %s %s", r.Method, r.URL)
				}
				w.WriteHeader(tc.status)
				_, err := w.Write([]byte(tc.body))
				if err != nil {
					t.Error(err)
				}
			})
			got, err := c.LookupService(context.Background(), "checkout-api")
			if !errors.Is(err, tc.err) {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("service = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestLookupTeam(t *testing.T) {
	// The keyword matches fuzzily, ranks a longer handle first, and includes
	// links for every match.
	const fuzzy = `{
		"data": [
			{"id": "t1", "attributes": {"name": "Payments Web", "handle": "payments-web"}},
			{"id": "t2", "attributes": {"name": "Payments", "handle": "payments", "summary": "Checkout and billing.",
				"description": "Owns payments.", "user_count": 12}}
		],
		"included": [
			{"type": "team_links", "attributes": {"team_id": "t1", "label": "Other", "url": "https://other", "position": 0}},
			{"type": "team_links", "attributes": {"team_id": "t2", "label": "Slack", "url": "https://slack", "position": 1}},
			{"type": "team_links", "attributes": {"team_id": "t2", "label": "Runbook", "url": "https://runbook", "position": 0}}
		]
	}`
	for _, tc := range []struct {
		name, body string
		want       Team
		err        error
	}{
		{name: "exact handle", body: fuzzy, want: Team{
			ID: "t2", Name: "Payments", Handle: "payments", Summary: "Checkout and billing.", Description: "Owns payments.",
			UserCount: 12, Links: []Link{{Name: "Runbook", URL: "https://runbook"}, {Name: "Slack", URL: "https://slack"}},
		}},
		{name: "only longer handles", body: `{"data": [{"id": "t1", "attributes": {"handle": "payments-web"}}]}`, err: ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				want := url.Values{"filter[keyword]": {"payments"}, "include": {"team_links"}, "page[size]": {"100"}}
				if r.Method != http.MethodGet || r.URL.Path != "/api/v2/team" || !reflect.DeepEqual(r.URL.Query(), want) {
					t.Errorf("request = %s %s", r.Method, r.URL)
				}
				_, err := w.Write([]byte(tc.body))
				if err != nil {
					t.Error(err)
				}
			})
			got, err := c.LookupTeam(context.Background(), "payments")
			if !errors.Is(err, tc.err) {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("team = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestLookupTeamByID(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		want       Team
		err        error
	}{
		{
			name: "found", status: http.StatusOK, body: `{
			"data": {"id": "t2", "attributes": {"name": "Payments", "handle": "payments", "user_count": 12}},
			"included": [
				{"type": "team_links", "attributes": {"team_id": "t2", "label": "Slack", "url": "https://slack", "position": 1}},
				{"type": "team_links", "attributes": {"team_id": "t2", "label": "Runbook", "url": "https://runbook", "position": 0}}
			]}`,
			want: Team{
				ID: "t2", Name: "Payments", Handle: "payments", UserCount: 12,
				Links: []Link{{Name: "Runbook", URL: "https://runbook"}, {Name: "Slack", URL: "https://slack"}},
			},
		},
		{name: "unknown", status: http.StatusNotFound, body: `{"errors": ["Not Found: team not found"]}`, err: ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/api/v2/team/t2" || r.URL.RawQuery != "include=team_links" {
					t.Errorf("request = %s %s", r.Method, r.URL)
				}
				w.WriteHeader(tc.status)
				if _, err := w.Write([]byte(tc.body)); err != nil {
					t.Error(err)
				}
			})
			got, err := c.LookupTeamByID(context.Background(), "t2")
			if !errors.Is(err, tc.err) {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("team = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestLookupServiceHealth(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       ServiceHealth
		err        error
	}{
		{
			name: "critical and traced", body: `{"data": [{"attributes": {
			"service_health": {"status": "critical",
				"critical_signals": [{"status": "critical", "type": "paging_monitor_alert", "count": 2}],
				"warning_signals": [{"status": "warning", "type": "database_issue", "count": 1, "root_cause": "query_regression"}]},
			"stats": {"requests_per_second": 13.5, "errors_percentage": 0.25, "latency_p95": 236473436.9}}}]}`,
			want: ServiceHealth{
				Status: "critical",
				Signals: []HealthSignal{
					{Status: "critical", Type: "paging_monitor_alert", Count: 2},
					{Status: "warning", Type: "database_issue", Count: 1, RootCause: "query_regression"},
				},
				Traffic: &ServiceTraffic{RequestsPerSecond: 13.5, ErrorPercent: 0.25, LatencyP95: 236473436 * time.Nanosecond},
			},
		},
		{name: "untraced", body: `{"data": [{"attributes": {"service_health": {"status": "ok"}}}]}`, want: ServiceHealth{Status: "ok"}},
		{name: "unknown to APM", body: `{"data": []}`, err: ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				from, errFrom := strconv.ParseInt(q.Get("filter[from]"), 10, 64)
				to, errTo := strconv.ParseInt(q.Get("filter[to]"), 10, 64)
				if r.URL.Path != "/api/unstable/apm/entities" || q.Get("filter[entity.id_tags]") != "service:checkout-api" ||
					q.Get("include") != "entity.service_health" || errFrom != nil || errTo != nil || to-from != 3600 {
					t.Errorf("request = %s", r.URL)
				}
				if _, err := w.Write([]byte(tc.body)); err != nil {
					t.Error(err)
				}
			})
			got, err := c.LookupServiceHealth(context.Background(), "checkout-api")
			if !errors.Is(err, tc.err) {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("health = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestCountMonitors(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if want := (url.Values{"query": {"service:checkout-api"}, "per_page": {"1"}}); r.URL.Path != "/api/v1/monitor/search" || !reflect.DeepEqual(r.URL.Query(), want) {
			t.Errorf("request = %s", r.URL)
		}
		if _, err := w.Write([]byte(`{"counts": {"status": [{"name": "Alert", "count": 2}, {"name": "OK", "count": 31}]}, "monitors": [{}]}`)); err != nil {
			t.Error(err)
		}
	})
	got, err := c.CountMonitors(context.Background(), "service:checkout-api")
	if want := []MonitorCount{{Status: "Alert", Count: 2}, {Status: "OK", Count: 31}}; err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("counts = %+v, %v; want %+v", got, err, want)
	}
}

func TestAlertingMonitors(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query(); r.URL.Path != "/api/v1/monitor/search" || q.Get("query") != "team:checkout status:alert" || q.Get("per_page") != "10" {
			t.Errorf("request = %s", r.URL)
		}
		if _, err := w.Write([]byte(`{"metadata":{"total_count":11},"monitors":[{"id":123,"name":"Checkout errors"}]}`)); err != nil {
			t.Error(err)
		}
	})
	got, err := c.AlertingMonitors(t.Context(), "team:checkout")
	want := MonitorMatches{Total: 11, Monitors: []MonitorSummary{{ID: 123, Name: "Checkout errors"}}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("matches = %+v, %v; want %+v", got, err, want)
	}
}

func TestLookupMonitor(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		want       Monitor
		err        error
	}{
		{
			name: "alerting", status: http.StatusOK, body: `{"id": 15421340, "name": "Latency is high", "type": "query alert",
			"overall_state": "Alert", "overall_state_modified": "2026-12-02T10:59:20+00:00", "priority": 2,
			"query": "avg(last_5m):avg:trace.http.request.duration{service:web-store} > 1", "tags": ["service:web-store", "env:prod"]}`,
			want: Monitor{
				ID: 15421340, Name: "Latency is high", Type: "query alert", State: "Alert",
				Since: time.Date(2026, 12, 2, 10, 59, 20, 0, time.UTC), Priority: 2,
				Query: "avg(last_5m):avg:trace.http.request.duration{service:web-store} > 1", Tags: []string{"service:web-store", "env:prod"},
			},
		},
		{
			name: "unset priority and state change", status: http.StatusOK,
			body: `{"id": 7, "name": "Disk", "overall_state": "OK", "overall_state_modified": null, "priority": null}`,
			want: Monitor{ID: 7, Name: "Disk", State: "OK"},
		},
		{name: "unknown", status: http.StatusNotFound, body: `{"errors": ["Monitor not found"]}`, err: ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/api/v1/monitor/15421340" || r.URL.RawQuery != "" {
					t.Errorf("request = %s %s", r.Method, r.URL)
				}
				w.WriteHeader(tc.status)
				if _, err := w.Write([]byte(tc.body)); err != nil {
					t.Error(err)
				}
			})
			got, err := c.LookupMonitor(context.Background(), "15421340")
			if !errors.Is(err, tc.err) {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			if !got.Since.Equal(tc.want.Since) {
				t.Fatalf("since = %v, want %v", got.Since, tc.want.Since)
			}
			got.Since, tc.want.Since = time.Time{}, time.Time{}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("monitor = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestLookupIncident(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		want       Incident
		err        error
	}{
		{
			name: "active", status: http.StatusOK, body: `{"data": {"id": "59647da2", "attributes": {"public_id": 20995,
			"title": "Checkout errors", "severity": "SEV-2", "state": "active", "created": "2026-12-02T08:20:08.233681Z",
			"customer_impacted": true, "fields": {
				"severity": {"type": "dropdown", "value": "SEV-2"},
				"state_category": {"type": "dropdown", "value": "live"},
				"services": {"type": "autocomplete", "value": ["checkout-api", "web-store"]},
				"teams": {"type": "autocomplete", "value": ["checkout"]}}}},
			"included": [
				{"type": "incident_integrations", "attributes": {"integration_type": 1, "metadata": {"channels": [
					{"channel_id": "C0CN", "channel_name": "#incident-20995", "redirect_url": "https://slack.com/app_redirect?channel=C0CN"}]}}},
				{"type": "incident_integrations", "attributes": {"integration_type": 2, "metadata": {"meetings": [
					{"join_url": "https://zoom.example/j/1"}]}}},
				{"type": "users", "attributes": {"metadata": {"channels": [{"channel_name": "#not-an-integration"}]}}}
			]}`,
			want: Incident{
				PublicID: 20995, Title: "Checkout errors", Severity: "SEV-2", State: "active", Category: "live",
				Created: time.Date(2026, 12, 2, 8, 20, 8, 233681000, time.UTC), CustomerImpacted: true,
				Services: []string{"checkout-api", "web-store"}, Teams: []string{"checkout"},
				Channels: []Link{{Name: "#incident-20995", URL: "https://slack.com/app_redirect?channel=C0CN"}},
			},
		},
		{
			name: "no services or teams", status: http.StatusOK, body: `{"data": {"attributes": {"public_id": 20995,
			"title": "Checkout errors", "state": "resolved", "fields": {"services": {"value": null}}}}}`,
			want: Incident{PublicID: 20995, Title: "Checkout errors", State: "resolved"},
		},
		{name: "unknown", status: http.StatusNotFound, body: `{"errors": ["incident not found"]}`, err: ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/api/v2/incidents/20995" || r.URL.RawQuery != "include=integrations" {
					t.Errorf("request = %s %s", r.Method, r.URL)
				}
				w.WriteHeader(tc.status)
				if _, err := w.Write([]byte(tc.body)); err != nil {
					t.Error(err)
				}
			})
			got, err := c.LookupIncident(context.Background(), "20995")
			if !errors.Is(err, tc.err) {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			if !got.Created.Equal(tc.want.Created) {
				t.Fatalf("created = %v, want %v", got.Created, tc.want.Created)
			}
			got.Created, tc.want.Created = time.Time{}, time.Time{}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("incident = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestIncidentMessages(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v2/incidents/20989/timeline" || r.URL.RawQuery != "page%5Blimit%5D=1000" {
			t.Errorf("request = %s %s", r.Method, r.URL)
		}
		_, err := w.Write([]byte(`{"data": [
			{"attributes": {"cell_type": "incident_status_change", "content": {"status": "active"}}},
			{"attributes": {"cell_type": "markdown", "source": "slack", "created": "2026-12-01T23:50:25Z",
				"content": {"author": {"name": "Peter"}, "content": "on it"}}},
			{"attributes": {"cell_type": "markdown", "source": "slack", "created": "2026-12-01T23:50:27Z",
				"display_time": "2026-12-01T23:50:24Z", "content": {"author": {"name": "Alice Hamlin"}, "content": "rolling **back**"}}},
			{"attributes": {"cell_type": "meeting_summary", "content": {"summary": "- joined"}}},

			{"attributes": {"cell_type": "markdown", "source": "web", "created": "2026-12-01T23:56:00Z",
				"content": {"author": {"name": "Datadog"}, "content": "resolved"}}}
		]}`))
		if err != nil {
			t.Error(err)
		}
	})
	got, err := c.IncidentMessages(context.Background(), "20989")
	want := []IncidentMessage{
		// Posted in Slack before the cell was made, and before Peter's.
		{Author: "Alice Hamlin", At: time.Date(2026, 12, 1, 23, 50, 24, 0, time.UTC), Text: "rolling **back**"},
		{Author: "Peter", At: time.Date(2026, 12, 1, 23, 50, 25, 0, time.UTC), Text: "on it"},
		{Author: "Datadog", At: time.Date(2026, 12, 1, 23, 56, 0, 0, time.UTC), Text: "resolved"},
	}
	if err != nil || len(got) != len(want) {
		t.Fatalf("messages = %+v, %v; want %+v", got, err, want)
	}
	for i := range want {
		if got[i].Author != want[i].Author || !got[i].At.Equal(want[i].At) || got[i].Text != want[i].Text {
			t.Errorf("message %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestLookupHost(t *testing.T) {
	const name = "web-1"
	for _, tc := range []struct {
		name, byHost, byText, want string
		err                        error
		wantFilters                []string
		totalInBareSearch          int
	}{
		{"prefer canonical over alias and substring", `[{"name":"web-10"},{"name":"old","aliases":["web-1"]},{"name":"web-1"}]`, "", name, nil, []string{"host:web-1"}, 0},
		{"alias in bare search", `[]`, `[{"name":"web-10"},{"name":"canonical","aliases":["web-1"],"up":false,"is_muted":true,"metrics":{"cpu":0,"iowait":null,"load":0.75},"meta":{"platform":"linux","agent_version":"7.58.1"},"last_reported_time":1750000000}]`, "canonical", nil, []string{"host:web-1", "web-1"}, 0},
		{"only partial matches", `[{"name":"web-10"}]`, `[{"name":"web-11","aliases":["web-12"]}]`, "", ErrNotFound, []string{"host:web-1", "web-1"}, 0},
		{"more candidates than fit on the page", `[]`, `[{"name":"old","aliases":["web-1"]},{},{},{},{}]`, "", ErrAmbiguousHost, []string{"host:web-1", "web-1"}, 6},
		{"same alias on distinct hosts", `[{"name":"old","aliases":["web-1"]}]`, `[{"name":"new","aliases":["web-1"]}]`, "", ErrAmbiguousHost, []string{"host:web-1", "web-1"}, 0},
		{"canonical in bare search wins over shared alias", `[{"name":"old","aliases":["web-1"]},{"name":"new","aliases":["web-1"]}]`, `[{"name":"web-1"}]`, name, nil, []string{"host:web-1", "web-1"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var filters []string
			c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/hosts" || r.URL.Query().Get("count") != "5" {
					t.Errorf("request = %s", r.URL)
				}
				filter := r.URL.Query().Get("filter")
				filters = append(filters, filter)
				total := 0
				rows := tc.byHost
				if filter == name {
					rows = tc.byText
					total = tc.totalInBareSearch
				}
				if _, err := fmt.Fprintf(w, `{"host_list":%s,"total_matching":%d}`, rows, total); err != nil {
					t.Error(err)
				}
			})
			h, err := c.LookupHost(t.Context(), name)
			if !errors.Is(err, tc.err) || h.Name != tc.want {
				t.Fatalf("host = %+v, %v; want %q, %v", h, err, tc.want, tc.err)
			}
			if !reflect.DeepEqual(filters, tc.wantFilters) {
				t.Errorf("filters = %q, want %q", filters, tc.wantFilters)
			}
			if h.Name == "canonical" && (h.Up == nil || *h.Up || !h.Muted || h.LastReported != 1750000000 ||
				h.Metrics.CPU == nil || *h.Metrics.CPU != 0 || h.Metrics.IOWait != nil ||
				h.Metrics.Load == nil || *h.Metrics.Load != 0.75 ||
				h.Meta.Platform != "linux" || h.Meta.AgentVersion != "7.58.1") {
				t.Errorf("alias lost inventory fields: %+v", h)
			}
		})
	}
}

func TestLookupInvestigation(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   Investigation
		err    error
	}{
		{
			name:   "conclusive with attempts and incident link",
			status: http.StatusOK,
			body: `{
				"data": {
					"id": "` + id + `",
					"type": "investigation",
					"attributes": {
						"title": "Checkout 500s after deploy",
						"status": "conclusive",
						"latest_finished_at": "2026-12-01T23:50:00Z",
						"conclusions": [
							{"title": "Initial guess", "summary": "Stale attempt", "attempt_number": 0},
							{"title": "Pool exhausted", "summary": "Retries filled pg pool", "description": "Details", "attempt_number": 1,
								"verification": {"outcome": "supported", "caveats": ["Sampled"]}}
						],
						"conclusion_verification": {
							"outcome": "supported",
							"caveats": ["Limited trace sample"],
							"proposed_directions": [{"title": "Check pool metrics", "suggested_message": "Inspect pg_stat_activity"}]
						},
						"links": [{"uuid": "l1", "link_type": "incident", "link_id": "42"}]
					}
				}
			}`,
			want: Investigation{
				ID:         id,
				Title:      "Checkout 500s after deploy",
				Status:     "conclusive",
				FinishedAt: time.Date(2026, 12, 1, 23, 50, 0, 0, time.UTC),
				Conclusions: []InvestigationConclusion{
					{Title: "Initial guess", Summary: "Stale attempt", AttemptNumber: 0},
					{
						Title:         "Pool exhausted",
						Summary:       "Retries filled pg pool",
						Description:   "Details",
						AttemptNumber: 1,
						Verification:  &InvestigationVerification{Outcome: "supported", Caveats: []string{"Sampled"}},
					},
				},
				Verification: &InvestigationVerification{
					Outcome:            "supported",
					Caveats:            []string{"Limited trace sample"},
					ProposedDirections: []InvestigationDirection{{Title: "Check pool metrics", SuggestedMessage: "Inspect pg_stat_activity"}},
				},
				Links: []InvestigationLink{{Type: "incident", ID: "42"}},
			},
		},
		{
			name:   "empty data id falls back to requested id",
			status: http.StatusOK,
			body:   `{"data":{"attributes":{"title":"Running","status":"in progress"}}}`,
			want:   Investigation{ID: id, Title: "Running", Status: "in progress"},
		},
		{
			name:   "not found",
			status: http.StatusNotFound,
			body:   `{"errors":["Investigation not found"]}`,
			err:    ErrNotFound,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/api/v2/bits-ai/investigations/"+id {
					t.Errorf("request = %s %s", r.Method, r.URL)
				}
				w.WriteHeader(tc.status)
				if _, err := w.Write([]byte(tc.body)); err != nil {
					t.Error(err)
				}
			})
			got, err := c.LookupInvestigation(t.Context(), id)
			if tc.err != nil {
				if !errors.Is(err, tc.err) {
					t.Fatalf("err = %v, want %v", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatalf("LookupInvestigation: %v", err)
			}
			if !got.FinishedAt.Equal(tc.want.FinishedAt) {
				t.Errorf("FinishedAt = %v, want %v", got.FinishedAt, tc.want.FinishedAt)
			}
			got.FinishedAt, tc.want.FinishedAt = time.Time{}, time.Time{}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("investigation = %+v\nwant          %+v", got, tc.want)
			}
		})
	}
}

func TestIncidentInvestigations(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v2/bits-ai/investigations/incidents/42" {
			t.Errorf("request = %s %s", r.Method, r.URL)
		}
		_, err := w.Write([]byte(`{"data":{"attributes":{"investigations":[
			{"uuid":"11111111-1111-4111-8111-111111111111","title":"Checkout 500s","status":"conclusive"}
		]}}}`))
		if err != nil {
			t.Error(err)
		}
	})
	got, err := c.IncidentInvestigations(t.Context(), "42")
	want := []InvestigationSummary{{ID: "11111111-1111-4111-8111-111111111111", Title: "Checkout 500s", Status: "conclusive"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got = %+v, %v; want %+v", got, err, want)
	}
}

func TestMonitorInvestigations(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v2/bits-ai/investigations" ||
			r.URL.Query().Get("filter[monitor_id]") != "12345" || r.URL.Query().Get("page[limit]") != "1" {
			t.Errorf("request = %s %s", r.Method, r.URL)
		}
		_, err := w.Write([]byte(`{
			"data":[{"id":"11111111-1111-4111-8111-111111111111","attributes":{"title":"API latency","status":"needs direction"}}],
			"meta":{"page":{"total":3}}
		}`))
		if err != nil {
			t.Error(err)
		}
	})
	got, total, err := c.MonitorInvestigations(t.Context(), "12345", 1)
	want := []InvestigationSummary{{ID: "11111111-1111-4111-8111-111111111111", Title: "API latency", Status: "needs direction"}}
	if err != nil || total != 3 || !reflect.DeepEqual(got, want) {
		t.Fatalf("got = %+v, total=%d, err=%v; want %+v, 3", got, total, err, want)
	}
	if empty, zero, err := c.MonitorInvestigations(t.Context(), "12345", 0); err != nil || zero != 0 || len(empty) != 0 {
		t.Fatalf("limit=0: got = %+v, total=%d, err=%v", empty, zero, err)
	}
	cNoMeta := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		if _, err := w.Write([]byte(`{"data":[{"id":"11111111-1111-4111-8111-111111111111","attributes":{"title":"API latency","status":"conclusive"}}]}`)); err != nil {
			t.Error(err)
		}
	})
	if got, total, err := cNoMeta.MonitorInvestigations(t.Context(), "12345", 1); err != nil || total != 1 || len(got) != 1 {
		t.Fatalf("omitted meta: got = %+v, total=%d, err=%v", got, total, err)
	}
}
