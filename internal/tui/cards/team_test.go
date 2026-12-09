package cards

import (
	"errors"
	"slices"
	"testing"

	"github.com/datadog-labs/bits-cli/internal/assistant"
)

func TestTeamCard(t *testing.T) {
	for _, tc := range []struct {
		name string
		data TeamData
		want Card
	}{
		{
			name: "full",
			data: TeamData{
				Team:     assistant.Team{ID: "u/1", Name: "Payments", Handle: "payments", Summary: "Money.", Description: "Long.", UserCount: 12},
				Monitors: []assistant.MonitorCount{{Status: "Alert", Count: 2}, {Status: "No Data", Count: 4}},
			},
			want: Card{
				Ref: Ref{Kind: Team, Key: "payments", ID: "u/1"}, Name: "Payments", Page: "/teams/u%2F1/payments", About: "Money.",
				Signals: []Span{{Text: "2 monitors alerting", Tone: Alert, AlertingMonitors: true}},
				Context: []Span{{Text: "12 members", Tone: Muted}},
			},
		},
		{
			name: "bare",
			data: TeamData{Team: assistant.Team{Name: "ops", Handle: "ops", Description: "Long.", UserCount: 1}, MonitorsErr: errors.New("boom")},
			want: Card{
				Ref: Ref{Kind: Team, Key: "ops"}, About: "Long.",
				Signals: []Span{{Text: "monitors could not load", Tone: Muted}},
				Context: []Span{{Text: "1 member", Tone: Muted}},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := tc.data.Card()
			if c.Ref != tc.want.Ref || c.Name != tc.want.Name || c.Page != tc.want.Page || c.About != tc.want.About || c.Status != nil {
				t.Errorf("card = %+v, want %+v", c, tc.want)
			}
			if !slices.Equal(c.Signals, tc.want.Signals) || !slices.Equal(c.Context, tc.want.Context) {
				t.Errorf("signals %+v, context %+v; want %+v, %+v", c.Signals, c.Context, tc.want.Signals, tc.want.Context)
			}
			handle := tc.data.Team.Handle
			if want := []Prompt{{Text: "What is alerting for " + handle + "?"}, {Text: "What does " + handle + " own?"}}; !slices.Equal(c.Prompts, want) {
				t.Errorf("prompts = %+v, want %+v", c.Prompts, want)
			}
		})
	}
}
