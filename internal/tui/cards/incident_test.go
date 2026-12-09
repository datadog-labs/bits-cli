package cards

import (
	"reflect"
	"testing"
	"time"

	"github.com/datadog-labs/bits-cli/internal/assistant"
)

func TestIncidentCard(t *testing.T) {
	now := time.Date(2026, 12, 2, 11, 0, 0, 0, time.UTC)
	prompts := []Prompt{{Text: "Summarize this incident."}, {Text: "What changed before this incident started?"}}
	const invID = "11111111-1111-4111-8111-111111111111"
	for _, tc := range []struct {
		name     string
		incident assistant.Incident
		invs     []assistant.InvestigationSummary
		want     Card
	}{
		{
			name: "active with impact and investigation",
			incident: assistant.Incident{
				PublicID: 42, Title: "Checkout errors", Severity: "SEV-2", State: "active", Category: "live",
				Created: now.Add(-2 * time.Hour), CustomerImpacted: true,
				// A field holds what people typed: only a name a tag could hold opens a card.
				Services: []string{"checkout-api", "Checkout API"}, Teams: []string{"checkout"},
				Channels: []assistant.Link{{Name: "#incident-42", URL: "https://slack.com/app_redirect?channel=C1"}},
			},
			invs: []assistant.InvestigationSummary{
				{ID: "not-a-uuid", Status: "failed"},
				{ID: invID, Title: "Checkout 500s", Status: "conclusive"},
			},
			want: Card{
				Ref: Ref{Kind: Incident, Key: "42"}, Name: "Checkout errors", Page: "/incidents/42",
				Status:  &Status{Text: "SEV-2 · active", Tone: Alert},
				Signals: []Span{{Text: "customers impacted", Tone: Alert}},
				Context: []Span{
					{Ref: Ref{Kind: Service, Key: "checkout-api"}},
					{Ref: Ref{Kind: Team, Key: "checkout"}},
					{Text: "declared 2h ago", Tone: Muted},
				},
				Links:         []assistant.Link{{Name: "#incident-42", URL: "https://slack.com/app_redirect?channel=C1"}},
				Investigation: &LinkedInvestigation{Ref: Ref{Kind: Investigation, Key: invID}, Status: "conclusive", Tone: OK, Count: 1},
				Prompts:       prompts,
			},
		},
		{
			name:     "unrated in an org's own live state",
			incident: assistant.Incident{PublicID: 7, Title: "Disk", Severity: "UNKNOWN", State: "investigating", Category: "live"},
			want: Card{
				Ref: Ref{Kind: Incident, Key: "7"}, Name: "Disk", Page: "/incidents/7",
				Status: &Status{Text: "investigating", Tone: Alert}, Prompts: prompts,
			},
		},
		{
			name:     "without a category",
			incident: assistant.Incident{PublicID: 7, Title: "Disk", State: "stable"},
			want: Card{
				Ref: Ref{Kind: Incident, Key: "7"}, Name: "Disk", Page: "/incidents/7",
				Status: &Status{Text: "stable", Tone: Muted}, Prompts: prompts,
			},
		},
		{
			name:     "resolved",
			incident: assistant.Incident{PublicID: 7, Title: "Disk", Severity: "SEV-4", State: "resolved", Category: "resolved"},
			want: Card{
				Ref: Ref{Kind: Incident, Key: "7"}, Name: "Disk", Page: "/incidents/7",
				Status: &Status{Text: "SEV-4 · resolved", Tone: OK}, Prompts: prompts,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := incidentCard(tc.incident, linkedInvestigation(tc.invs, 0), now); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("card = %+v\nwant   %+v", got, tc.want)
			}
		})
	}
}
