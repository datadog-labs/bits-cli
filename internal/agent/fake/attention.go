package fake

import (
	"context"
	"time"

	"github.com/datadog-labs/bits-cli/internal/assistant"
)

// ActiveIncidents returns the demo incident LookupIncident knows.
func (*Fake) ActiveIncidents(ctx context.Context, _ string, limit int, now time.Time) ([]assistant.Incident, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		return nil, nil
	}
	incidents := []assistant.Incident{{
		PublicID: 42, Title: "Checkout errors", Severity: "SEV-2", State: "active", Category: "live",
		Created: now.Add(-2 * time.Hour),
	}}
	return incidents[:min(limit, len(incidents))], nil
}

// UserTeamHandles returns the demo team handle.
func (*Fake) UserTeamHandles(ctx context.Context) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return []string{"checkout"}, nil
}

// RecentAlertingMonitors returns the demo monitors LookupMonitor knows.
func (*Fake) RecentAlertingMonitors(ctx context.Context, _ string, _ []string, limit int) ([]assistant.AlertingMonitor, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if limit <= 0 {
		return nil, nil
	}
	now := time.Now()
	monitors := []assistant.AlertingMonitor{
		{ID: 12345, Name: "API latency is high", Priority: 2, Triggered: now.Add(-14 * time.Minute)},
		{ID: 12346, Name: "Checkout errors", Triggered: now.Add(-45 * time.Minute)},
	}
	return monitors[:min(limit, len(monitors))], nil
}
