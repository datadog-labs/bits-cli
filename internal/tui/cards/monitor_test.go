package cards

import (
	"reflect"
	"testing"
	"time"

	"github.com/datadog-labs/bits-cli/internal/assistant"
)

func TestMonitorCard(t *testing.T) {
	now := time.Date(2026, 12, 2, 11, 0, 0, 0, time.UTC)
	const invID = "11111111-1111-4111-8111-111111111111"
	for _, tc := range []struct {
		name     string
		monitor  assistant.Monitor
		invs     []assistant.InvestigationSummary
		invTotal int
		want     Card
	}{
		{
			name: "alerting with investigations",
			monitor: assistant.Monitor{
				ID: 12345, Name: "API latency is high", Type: "query alert", State: "Alert",
				Since: now.Add(-14*time.Minute - 30*time.Second), Priority: 2, Query: "avg(last_5m):p95:trace{*} > 0.5",
				Tags: []string{"service:checkout-api", "env:prod", "team:checkout", "host:i-1", "example"},
			},
			invs:     []assistant.InvestigationSummary{{ID: invID, Title: "API latency", Status: "needs direction"}},
			invTotal: 3,
			want: Card{
				Ref: Ref{Kind: Monitor, Key: "12345"}, Name: "API latency is high", Page: "/monitors/12345",
				Status: &Status{Text: "Alert for 14m", Tone: Alert}, About: "avg(last_5m):p95:trace{*} > 0.5",
				// Only the tags that open a card.
				Context: []Span{
					{Text: "query alert", Tone: Muted},
					{Text: "P2", Tone: Muted},
					{Ref: Ref{Kind: Service, Key: "checkout-api"}},
					{Ref: Ref{Kind: Team, Key: "checkout"}},
					{Ref: Ref{Kind: Host, Key: "i-1"}},
				},
				Investigation: &LinkedInvestigation{Ref: Ref{Kind: Investigation, Key: invID}, Status: "needs direction", Tone: Warn, Count: 3},
				Prompts:       []Prompt{{Text: "Why is this monitor alerting?"}, {Text: "When did this monitor trigger recently?"}},
			},
		},
		{
			name:    "no data since unknown",
			monitor: assistant.Monitor{ID: 7, Name: "Disk", State: "No Data"},
			want: Card{
				Ref: Ref{Kind: Monitor, Key: "7"}, Name: "Disk", Page: "/monitors/7",
				Status:  &Status{Text: "No Data", Tone: Muted},
				Prompts: []Prompt{{Text: "When did this monitor trigger recently?"}},
			},
		},
		{
			name:    "warning for days",
			monitor: assistant.Monitor{ID: 7, Name: "Disk", State: "Warn", Since: now.Add(-73 * time.Hour)},
			want: Card{
				Ref: Ref{Kind: Monitor, Key: "7"}, Name: "Disk", Page: "/monitors/7",
				Status:  &Status{Text: "Warn for 3d", Tone: Warn},
				Prompts: []Prompt{{Text: "Why is this monitor warning?"}, {Text: "When did this monitor trigger recently?"}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := monitorCard(tc.monitor, linkedInvestigation(tc.invs, tc.invTotal), now); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("card = %+v\nwant   %+v", got, tc.want)
			}
		})
	}
}
