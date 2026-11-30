package assistant

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"reflect"
	"testing"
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
