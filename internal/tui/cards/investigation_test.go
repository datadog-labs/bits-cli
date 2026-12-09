package cards

import (
	"reflect"
	"testing"
	"time"

	"github.com/datadog-labs/bits-cli/internal/assistant"
)

func TestInvestigationCard(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	now := time.Date(2026, 12, 2, 11, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name string
		inv  assistant.Investigation
		want Card
	}{
		{
			name: "conclusive picks latest attempt and links incident",
			inv: assistant.Investigation{
				ID:         id,
				Title:      "Checkout 500s after deploy",
				Status:     "conclusive",
				FinishedAt: now.Add(-12 * time.Minute),
				Conclusions: []assistant.InvestigationConclusion{
					{Title: "Old hypothesis", Summary: "Stale attempt", AttemptNumber: 0},
					{Title: "Pool exhausted", Summary: "Retries saturated pg_pool_max", AttemptNumber: 1},
				},
				Links: []assistant.InvestigationLink{
					{Type: "incident", ID: "42"},
					{Type: "incident", ID: "42"}, // duplicate ignored
					{Type: "narrative", ID: "n-1"},
				},
			},
			want: Card{
				Ref:        Ref{Kind: Investigation, Key: id},
				Name:       "Checkout 500s after deploy",
				Page:       "/bits-ai/investigations/" + id,
				Status:     &Status{Text: "conclusive", Tone: OK},
				Context:    []Span{{Ref: Ref{Kind: Incident, Key: "42"}}, {Text: "attempt 2", Tone: Muted}, {Text: "finished 12m ago", Tone: Muted}},
				AboutTitle: "Pool exhausted",
				About:      "Retries saturated pg_pool_max",
				aboutRows:  investigationAboutRows,
				Prompts:    []string{"Walk me through the root cause and evidence.", "What are the recommended next steps?"},
			},
		},
		{
			name: "needs direction surfaces caveats and proposed directions",
			inv: assistant.Investigation{
				ID:     id,
				Title:  "Checkout errors on /cart",
				Status: "needs direction",
				Verification: &assistant.InvestigationVerification{
					Caveats: []string{"Two upstream deploys overlapped.", "Missing traces for canary.", "Third caveat capped."},
					ProposedDirections: []assistant.InvestigationDirection{
						{Title: "Check payments-gateway"},
						{Title: ""}, // empty title ignored
						{Title: "Compare canary pods"},
						{Title: "Third direction capped"},
					},
				},
			},
			want: Card{
				Ref:       Ref{Kind: Investigation, Key: id},
				Name:      "Checkout errors on /cart",
				Page:      "/bits-ai/investigations/" + id,
				Status:    &Status{Text: "needs direction", Tone: Warn},
				Signals:   []Span{{Text: "Two upstream deploys overlapped.", Tone: Warn}, {Text: "Missing traces for canary.", Tone: Warn}},
				aboutRows: investigationAboutRows,
				Prompts:   []string{"Check payments-gateway", "Compare canary pods"},
			},
		},
		{
			name: "needs direction without caveats or directions falls back",
			inv:  assistant.Investigation{ID: id, Title: "Checkout", Status: "needs direction"},
			want: Card{
				Ref:       Ref{Kind: Investigation, Key: id},
				Name:      "Checkout",
				Page:      "/bits-ai/investigations/" + id,
				Status:    &Status{Text: "needs direction", Tone: Warn},
				About:     "Investigation needs direction to continue.",
				aboutRows: investigationAboutRows,
				Prompts:   []string{"What information do you need to continue this investigation?"},
			},
		},
		{
			name: "resumed in progress ignores stale finish time and prior verification",
			inv: assistant.Investigation{
				ID:         id,
				Title:      "Latency spike",
				Status:     "in progress",
				FinishedAt: now.Add(-5 * time.Minute),
				Verification: &assistant.InvestigationVerification{
					Caveats:            []string{"Stale caveat from attempt 1."},
					ProposedDirections: []assistant.InvestigationDirection{{Title: "Stale direction"}},
				},
			},
			want: Card{
				Ref:       Ref{Kind: Investigation, Key: id},
				Name:      "Latency spike",
				Page:      "/bits-ai/investigations/" + id,
				Status:    &Status{Text: "in progress", Tone: Running},
				About:     "Investigation is still running.",
				aboutRows: investigationAboutRows,
				Prompts:   []string{"What has this investigation found so far?"},
			},
		},
		{
			name: "conclusion description fallback collapses duplicate title",
			inv: assistant.Investigation{
				ID:     id,
				Title:  "Retry storm",
				Status: "conclusive",
				Conclusions: []assistant.InvestigationConclusion{{
					Title:       "Retry storm",
					Description: "Retry storm",
				}},
			},
			want: Card{
				Ref:       Ref{Kind: Investigation, Key: id},
				Name:      "Retry storm",
				Page:      "/bits-ai/investigations/" + id,
				Status:    &Status{Text: "conclusive", Tone: OK},
				About:     "Retry storm",
				aboutRows: investigationAboutRows,
				Prompts:   []string{"Walk me through the root cause and evidence.", "What are the recommended next steps?"},
			},
		},
		{
			name: "inconclusive",
			inv:  assistant.Investigation{ID: id, Title: "Quiet spike", Status: "inconclusive"},
			want: Card{
				Ref:       Ref{Kind: Investigation, Key: id},
				Name:      "Quiet spike",
				Page:      "/bits-ai/investigations/" + id,
				Status:    &Status{Text: "inconclusive", Tone: Warn},
				aboutRows: investigationAboutRows,
				Prompts:   []string{"Why was this investigation inconclusive, and what should we check next?"},
			},
		},
		{
			name: "unknown status uses neutral prompt",
			inv:  assistant.Investigation{ID: id, Title: "Cancelled run", Status: "cancelled"},
			want: Card{
				Ref:       Ref{Kind: Investigation, Key: id},
				Name:      "Cancelled run",
				Page:      "/bits-ai/investigations/" + id,
				Status:    &Status{Text: "cancelled", Tone: Muted},
				aboutRows: investigationAboutRows,
				Prompts:   []string{"Summarize this investigation."},
			},
		},
		{
			name: "failed",
			inv:  assistant.Investigation{ID: id, Title: "Broken check", Status: "failed"},
			want: Card{
				Ref:       Ref{Kind: Investigation, Key: id},
				Name:      "Broken check",
				Page:      "/bits-ai/investigations/" + id,
				Status:    &Status{Text: "failed", Tone: Alert},
				aboutRows: investigationAboutRows,
				Prompts:   []string{"Why did this investigation fail, and what should we check next?"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := investigationCard(tc.inv, now); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("card = %+v\nwant   %+v", got, tc.want)
			}
		})
	}
}
