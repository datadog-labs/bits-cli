package assistant

import (
	"context"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestActiveIncidents(t *testing.T) {
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	var gotQuery string
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/incidents/search" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		gotQuery = r.URL.Query().Get("query")
		if got := r.URL.Query().Get("sort"); got != "-created" {
			t.Errorf("sort = %q, want -created", got)
		}
		if got := r.URL.Query().Get("page[size]"); got != "20" {
			t.Errorf("page[size] = %q, want 20", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"data": {"attributes": {
				"incidents": [
					{"data": {"attributes": {
						"public_id": 101, "title": "Active incident", "severity": "SEV-2",
						"state": "active", "declared": "2026-12-04T10:00:00Z", "modified": "2026-12-04T10:00:00Z",
						"fields": {"state_category": {"value": "live"}}
					}}},
					{"data": {"attributes": {
						"public_id": 102, "title": "Fresh stable", "severity": "SEV-3",
						"state": "stable", "declared": "2026-12-01T10:00:00Z", "modified": "2026-12-04T06:00:00Z"
					}}},
					{"data": {"attributes": {
						"public_id": 103, "title": "Stale stable", "severity": "SEV-3",
						"state": "stable", "declared": "2026-12-01T10:00:00Z", "modified": "2026-12-02T10:00:00Z"
					}}},
					{"data": {"attributes": {
						"public_id": 104, "title": "Resolved incident", "severity": "SEV-2",
						"state": "resolved", "declared": "2026-12-04T09:00:00Z",
						"fields": {"state_category": {"value": "resolved"}}
					}}},
					{"data": {"attributes": {
						"public_id": 105, "title": "Custom live", "severity": "UNKNOWN",
						"state": "investigating", "declared": "2026-12-04T08:00:00Z",
						"fields": {"state_category": {"value": "live"}}
					}}}
				]
			}}
		}`))
	})

	got, err := client.ActiveIncidents(context.Background(), "alex+oncall@example.com", 2, now)
	if err != nil {
		t.Fatalf("ActiveIncidents: %v", err)
	}
	if !strings.Contains(gotQuery, `responder:alex\+oncall@example.com`) || !strings.Contains(gotQuery, `commander.handle:alex\+oncall@example.com`) {
		t.Errorf("query did not escape handle: %q", gotQuery)
	}
	if !strings.Contains(gotQuery, "declared_after:") || !strings.Contains(gotQuery, "declared_before:") {
		t.Errorf("query missing declared window: %q", gotQuery)
	}
	// 101 (active), 102 (fresh stable), 105 (custom live) qualify; 103 (stale stable) and 104 (resolved) drop.
	if len(got) != 2 {
		t.Fatalf("got %d incidents, want 2: %+v", len(got), got)
	}
	if got[0].PublicID != 101 || got[1].PublicID != 102 {
		t.Errorf("returned public IDs = [%d, %d], want [101, 102]", got[0].PublicID, got[1].PublicID)
	}
}

func TestUserTeamHandles(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/team" || r.URL.Query().Get("filter[me]") != "true" {
			t.Fatalf("unexpected request %s?%s", r.URL.Path, r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[
			{"attributes":{"handle":"checkout"}},
			{"attributes":{"handle":"  "}},
			{"attributes":{"handle":"payments"}}
		]}`))
	})

	got, err := client.UserTeamHandles(context.Background())
	if err != nil {
		t.Fatalf("UserTeamHandles: %v", err)
	}
	want := []string{"checkout", "payments"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("handles = %v, want %v", got, want)
	}
}

func TestRecentAlertingMonitors(t *testing.T) {
	var gotQuery string
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/monitor/groups/search" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		gotQuery = r.URL.Query().Get("query")
		if got := r.URL.Query().Get("sort"); got != "triggered,desc" {
			t.Errorf("sort = %q, want triggered,desc", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"groups":[
			{"monitor_id": 12345, "monitor_name": "API latency", "priority": 2, "last_triggered_ts": 1764849000},
			{"monitor_id": 12345, "monitor_name": "API latency", "priority": 2, "last_triggered_ts": 1764848000},
			{"monitor_id": 12346, "monitor_name": "Checkout errors", "priority": 1, "last_triggered_ts": 1764847000},
			{"monitor_id": 12347, "monitor_name": "DB connections", "priority": 0, "last_triggered_ts": 1764846000}
		]}`))
	})

	got, err := client.RecentAlertingMonitors(context.Background(), "alex@example.com", []string{"checkout", "payments"}, 2)
	if err != nil {
		t.Fatalf("RecentAlertingMonitors: %v", err)
	}
	wantQuery := `group_status:alert muted:false triggered:1440 (notification:"alex@example.com" OR team:("checkout" OR "payments"))`
	if gotQuery != wantQuery {
		t.Errorf("query = %q, want %q", gotQuery, wantQuery)
	}
	if len(got) != 2 {
		t.Fatalf("got %d monitors, want 2: %+v", len(got), got)
	}
	if got[0].ID != 12345 || got[0].Priority != 2 || got[0].Triggered.Unix() != 1764849000 {
		t.Errorf("first monitor = %+v", got[0])
	}
	if got[1].ID != 12346 || got[1].Priority != 1 {
		t.Errorf("second monitor = %+v", got[1])
	}
}
