package cards

import (
	"context"
	"errors"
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
				Prompts: []Prompt{
					{Text: "Walk me through the root cause and evidence."},
					{Text: "What are the recommended next steps?"},
				},
			},
		},
		{
			name: "needs direction drafts verifier suggested messages with short labels",
			inv: assistant.Investigation{
				ID:     id,
				Title:  "Checkout errors on /cart",
				Status: "needs direction",
				Verification: &assistant.InvestigationVerification{
					Caveats: []string{"Two upstream deploys overlapped.", "Missing traces for canary.", "Third caveat capped."},
					ProposedDirections: []assistant.InvestigationDirection{
						{Title: "Check payments-gateway", SuggestedMessage: "Focus on payments-gateway timeouts during the spike."},
						{Title: "Check payments-gateway", SuggestedMessage: "Focus on payments-gateway timeouts during the spike."}, // duplicate ignored
						{Title: "", SuggestedMessage: ""}, // empty ignored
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
				Prompts: []Prompt{
					{Label: "Check payments-gateway", Text: "Focus on payments-gateway timeouts during the spike.", Draft: true},
					{Text: "Compare canary pods", Draft: true},
				},
			},
		},
		{
			name: "needs direction untitled direction drafts suggested message",
			inv: assistant.Investigation{
				ID:     id,
				Title:  "Checkout errors",
				Status: "needs direction",
				Verification: &assistant.InvestigationVerification{
					ProposedDirections: []assistant.InvestigationDirection{
						{SuggestedMessage: "Inspect pg_stat_activity during the spike."},
					},
				},
			},
			want: Card{
				Ref:       Ref{Kind: Investigation, Key: id},
				Name:      "Checkout errors",
				Page:      "/bits-ai/investigations/" + id,
				Status:    &Status{Text: "needs direction", Tone: Warn},
				About:     "Investigation needs direction to continue.",
				aboutRows: investigationAboutRows,
				Prompts:   []Prompt{{Text: "Inspect pg_stat_activity during the spike.", Draft: true}},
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
				Prompts:   []Prompt{{Text: "What information do you need to continue this investigation?"}},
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
				Prompts:   []Prompt{{Text: "What has this investigation found so far?"}},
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
				Prompts: []Prompt{
					{Text: "Walk me through the root cause and evidence."},
					{Text: "What are the recommended next steps?"},
				},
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
				Prompts:   []Prompt{{Text: "Why was this investigation inconclusive, and what should we check next?"}},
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
				Prompts:   []Prompt{{Text: "Summarize this investigation."}},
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
				Prompts:   []Prompt{{Text: "Why did this investigation fail, and what should we check next?"}},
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

type blockingOptionalCatalog struct {
	Catalog
	primaryErr error
	unblock    <-chan struct{}
	done       chan struct{}
}

func (c *blockingOptionalCatalog) LookupIncident(context.Context, string) (assistant.Incident, error) {
	return assistant.Incident{}, c.primaryErr
}

func (c *blockingOptionalCatalog) IncidentInvestigations(context.Context, string) ([]assistant.InvestigationSummary, error) {
	defer close(c.done)
	<-c.unblock // ignores context cancellation, like an OAuth token refresh
	return nil, nil
}

func (c *blockingOptionalCatalog) LookupMonitor(context.Context, string) (assistant.Monitor, error) {
	return assistant.Monitor{}, c.primaryErr
}

func (c *blockingOptionalCatalog) MonitorInvestigations(context.Context, string, int) ([]assistant.InvestigationSummary, int, error) {
	defer close(c.done)
	<-c.unblock // ignores context cancellation, like an OAuth token refresh
	return nil, 0, nil
}

func TestOptionalInvestigationWaitBounded(t *testing.T) {
	t.Run("primary errors return without waiting on uncancelable optional lookup", func(t *testing.T) {
		for _, ref := range []Ref{{Kind: Incident, Key: "42"}, {Kind: Monitor, Key: "12345"}} {
			unblock := make(chan struct{})
			cat := &blockingOptionalCatalog{
				primaryErr: assistant.ErrNotFound,
				unblock:    unblock,
				done:       make(chan struct{}),
			}
			_, err := Lookup(t.Context(), cat, ref)
			if !errors.Is(err, assistant.ErrNotFound) {
				t.Fatalf("Lookup(%v) err = %v, want ErrNotFound", ref, err)
			}
			close(unblock)
			<-cat.done
		}
	})

	t.Run("deadline returns nil without waiting on uncancelable fetch", func(t *testing.T) {
		unblock := make(chan struct{})
		done := make(chan struct{})
		f := startLinkedInvestigation(t.Context(), 0, func(context.Context) (*LinkedInvestigation, error) {
			defer close(done)
			<-unblock
			return &LinkedInvestigation{Status: "conclusive"}, nil
		})
		defer f.cancel()
		if got := f.wait(); got != nil {
			t.Fatalf("wait() = %+v, want nil after deadline", got)
		}
		close(unblock)
		<-done
	})

	t.Run("already-delivered result wins even after optCtx expires", func(t *testing.T) {
		want := &LinkedInvestigation{Status: "conclusive", Tone: OK, Count: 1}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		ch := make(chan *LinkedInvestigation, 1)
		ch <- want
		close(ch)
		f := linkedInvestigationFetch{ch: ch, ctx: ctx, cancel: cancel}
		if got := f.wait(); got != want {
			t.Fatalf("wait() = %+v, want %+v", got, want)
		}
	})
}
