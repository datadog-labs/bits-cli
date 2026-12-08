package agent

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/datadog-labs/bits-cli/internal/assistant"
)

type attentionBackend struct {
	Backend
	user        assistant.CurrentUser
	incidents   []assistant.Incident
	incidentErr error
	teams       []string
	teamsErr    error
	monitors    []assistant.AlertingMonitor
	monitorErr  error
	gotTeams    *[]string
}

func (b attentionBackend) CurrentUser(context.Context) (assistant.CurrentUser, error) {
	return b.user, nil
}

func (b attentionBackend) ActiveIncidents(context.Context, string, int, time.Time) ([]assistant.Incident, error) {
	return b.incidents, b.incidentErr
}

func (b attentionBackend) UserTeamHandles(context.Context) ([]string, error) {
	return b.teams, b.teamsErr
}

func (b attentionBackend) RecentAlertingMonitors(_ context.Context, _ string, teams []string, _ int) ([]assistant.AlertingMonitor, error) {
	if b.gotTeams != nil {
		*b.gotTeams = teams
	}
	return b.monitors, b.monitorErr
}

func TestEngineAttention(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	var passedTeams []string
	backend := attentionBackend{
		user: assistant.CurrentUser{Handle: "alex@example.com"},
		incidents: []assistant.Incident{
			{PublicID: 4, Title: "Log delay", Severity: "SEV-3", State: "stable", Created: now},
			{PublicID: 2, Title: "Checkout errors", Severity: "SEV-2", State: "active", Created: now.Add(-time.Hour)},
			{PublicID: 3, Title: "Payments down", Severity: "SEV-1", State: "active", Created: now.Add(-2 * time.Hour)},
			{PublicID: 5, Title: "Region outage", Severity: "SEV-0", State: "active", Created: now.Add(-3 * time.Hour)},
		},
		teams: []string{"checkout"},
		monitors: []assistant.AlertingMonitor{
			{ID: 12346, Name: "Redis pool", Priority: 3, Triggered: now},
			{ID: 12345, Name: "Auth burn", Priority: 1, Triggered: now.Add(-time.Minute)},
			{ID: 12347, Name: "Unrated alert", Triggered: now},
		},
		gotTeams: &passedTeams,
	}
	engine := New(backend, Config{})

	got, err := engine.Attention(context.Background(), 10, now)
	if err != nil {
		t.Fatalf("Attention: %v", err)
	}
	wantKeys := []string{"5", "3", "2", "12345", "12346", "12347", "4"}
	if len(got.Items) != len(wantKeys) {
		t.Fatalf("got %d items, want %d: %+v", len(got.Items), len(wantKeys), got.Items)
	}
	for i, want := range wantKeys {
		if got.Items[i].Key != want {
			t.Errorf("item[%d].Key = %q, want %q (all: %+v)", i, got.Items[i].Key, want, got.Items)
		}
	}
	if len(passedTeams) != 1 || passedTeams[0] != "checkout" {
		t.Errorf("passed teams = %v, want [checkout]", passedTeams)
	}
}

func TestEngineAttentionDropsFailingSource(t *testing.T) {
	backend := attentionBackend{
		user:        assistant.CurrentUser{Handle: "alex@example.com"},
		incidentErr: errors.New("403 forbidden"),
		teamsErr:    errors.New("403 forbidden"),
		monitors:    []assistant.AlertingMonitor{{ID: 12345, Name: "API latency"}},
	}
	engine := New(backend, Config{})

	got, err := engine.Attention(context.Background(), 3, time.Now())
	if err != nil {
		t.Fatalf("Attention failed when one source failed: %v", err)
	}
	if len(got.Items) != 1 || got.Items[0].Kind != AttentionMonitor || got.Items[0].Key != "12345" {
		t.Fatalf("items = %+v, want only the monitor", got.Items)
	}
}

func TestEngineAttentionGuardsLimitAndCapability(t *testing.T) {
	for _, limit := range []int{-1, 0} {
		got, err := New(attentionBackend{}, Config{}).Attention(context.Background(), limit, time.Now())
		if err != nil || len(got.Items) != 0 {
			t.Fatalf("limit=%d: got %+v, err=%v; want empty, nil", limit, got, err)
		}
	}
	if _, err := New(nil, Config{}).Attention(context.Background(), 3, time.Now()); !errors.Is(err, ErrAttentionUnsupported) {
		t.Fatalf("unsupported err = %v, want %v", err, ErrAttentionUnsupported)
	}
}
