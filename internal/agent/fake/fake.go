// Package fake provides an offline agent.Backend. Every user message is a
// Starlark script whose built-ins emit exactly the requested wire output,
// including deterministic pseudo-random answers through random() (see
// script.go). It satisfies the same contract as
// *assistant.Client, including conversation history and listing, so it plugs
// into the engine at the agent.Backend seam. Select it with
// BITS_FAKE_BACKEND=1; it drives the real engine/classify/transcript/render
// pipeline, so only the network is faked.
package fake

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/assistant"
)

var (
	_ agent.Backend                 = (*Fake)(nil)
	_ agent.HistoryBackend          = (*Fake)(nil)
	_ agent.ConversationListBackend = (*Fake)(nil)
	_ agent.CurrentUserBackend      = (*Fake)(nil)
	_ agent.TaskBackend             = (*Fake)(nil)
)

// Fake implements agent.Backend and its optional capabilities offline.
type Fake struct {
	// Delay is the pause before each emitted message, simulating a live
	// stream. Zero (the default in tests) streams instantly.
	Delay time.Duration

	// ScriptRoot is the directory from which Starlark load() resolves module
	// paths. An empty root uses the process's current directory when a turn
	// starts.
	ScriptRoot string

	// BundledFixtures lets top-level load() find scripts from testdata by
	// filename when no file with that name exists under ScriptRoot.
	BundledFixtures bool

	// ContinueDir holds breakpoint continue files: creating ContinueDir/<name>
	// continues a script stopped at breakpoint(name). Empty means
	// $TMPDIR/bits-fake/continue. Tests set a t.TempDir() so parallel runs
	// never continue each other.
	ContinueDir string

	// Org is the optional login alias reported by BackendStatus in offline testing.
	Org string

	// seq hands out message, tool call, and conversation ids. It must not
	// derive from the message: identical prompts would then collide and
	// clobber earlier transcript items (keyed by message id).
	seq atomic.Int64

	mu    sync.Mutex               // guards convs and every *conversation
	convs map[string]*conversation // created lazily so the zero Fake works
}

// New returns a Fake with a small inter-fragment delay so interactive use looks
// like a real stream.
func New() *Fake { return &Fake{Delay: 10 * time.Millisecond, BundledFixtures: true} }

// Send runs a user message as a script, or resumes the current script with
// the tool responses of its last round. The returned id is the
// conversation's canonical id. It honors ctx so Esc/Ctrl+C interrupt a turn.
func (f *Fake) Send(ctx context.Context, message any, opts assistant.SendOptions,
	fn func(assistant.AssistantResponse) error,
) (string, error) {
	c := f.conversation(opts.ConversationID)
	f.mu.Lock()
	owner := c.owner
	f.mu.Unlock()
	// Like the server, which hides other people's conversations from turns.
	if owner != demoUserID {
		return c.id, &assistant.APIError{StatusCode: http.StatusNotFound, Title: "Not Found", Detail: "Conversation not found"}
	}
	// Like the server's, a turn runs apart from the request that started
	// it: cancelling the request stops the turn until drop() detaches them.
	turnCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	// AfterFunc cancels on its own goroutine, which a request canceled
	// already must not let the turn's first fragments outrun.
	if ctx.Err() != nil {
		cancel()
	}
	out := &emitter{
		ctx: turnCtx, delay: f.Delay, convID: c.id, fn: fn,
		record:  func(m assistant.Message) { f.record(turnCtx, c, m) },
		nextID:  f.nextID,
		cancel:  cancel,
		detach:  context.AfterFunc(ctx, cancel),
		dropped: make(chan struct{}),
	}
	done := make(chan error, 1)
	go func() {
		defer cancel()
		done <- f.turn(c, out, message, opts)
	}()
	select {
	case err := <-done:
		// drop() closes dropped before the turn can end, so a turn that
		// ended after a drop still reads as a broken response.
		select {
		case <-out.dropped:
			return c.id, errConnectionReset
		default:
			return c.id, err
		}
	case <-out.dropped:
		return c.id, errConnectionReset
	}
}

// turn runs the round message starts or resumes.
func (f *Fake) turn(c *conversation, out *emitter, message any, opts assistant.SendOptions) error {
	switch m := message.(type) {
	case string:
		turn := f.startTurn(c, m, nil, opts.Context)
		if err := f.runRound(c, out, opts, turn); err != nil || turn.index > 0 {
			return err
		}
		// Like the server, replace the fallback title with a generated one
		// once the conversation starts, and stream it.
		f.mu.Lock()
		c.title = generatedTitle(len(f.convs))
		title := c.title
		f.mu.Unlock()
		return out.title(title)
	case []assistant.ClientToolResponse:
		// The real backend would persist it again on the tool answers.
		if opts.Context != nil {
			return errors.New("fake: tool responses must not carry context")
		}
		turn, ok := f.resumeTurn(c, m)
		if !ok {
			return errors.New("fake: tool responses without a turn")
		}
		return f.runRound(c, out, opts, turn)
	default:
		return fmt.Errorf("fake: unsupported message type %T", message)
	}
}

// nextID hands out a fresh, globally unique message id.
func (f *Fake) nextID() string { return "fake-msg-" + strconv.FormatInt(f.seq.Add(1), 10) }

// BackendStatus identifies the local fake transport without implying that a
// Datadog principal or remote site is active.
func (f *Fake) BackendStatus() assistant.BackendStatus {
	return assistant.BackendStatus{
		Org:                 f.Org,
		AuthenticationMode:  "none (fake backend)",
		AuthenticationState: "unauthenticated",
	}
}

// LookupService knows the services the demo catalog suggests, so entity
// markers in scripted answers open a full card offline.
func (*Fake) LookupService(ctx context.Context, name string) (assistant.Service, error) {
	if err := ctx.Err(); err != nil {
		return assistant.Service{}, err
	}
	if name != "checkout-api" {
		return assistant.Service{}, fmt.Errorf("look up service %q: %w", name, assistant.ErrNotFound)
	}
	return assistant.Service{
		Name: "checkout-api", DisplayName: "Checkout API", Description: "Takes orders and charges cards.",
		Owner: "checkout", Lifecycle: "production", Tier: "1", Type: "web", Languages: []string{"go"},
		Links:    []assistant.Link{{Name: "Runbook", Type: "runbook", URL: "https://example.com/runbooks/checkout"}},
		Contacts: []assistant.Contact{{Name: "On-call", Type: "slack", Contact: "#checkout-oncall"}},
	}, nil
}

// LookupServiceHealth reports the demo service as alerting, so its card
// shows every health row offline.
func (*Fake) LookupServiceHealth(ctx context.Context, name string) (assistant.ServiceHealth, error) {
	if err := ctx.Err(); err != nil {
		return assistant.ServiceHealth{}, err
	}
	if name != "checkout-api" {
		return assistant.ServiceHealth{}, fmt.Errorf("look up health of service %q: %w", name, assistant.ErrNotFound)
	}
	return assistant.ServiceHealth{
		Status: "critical",
		Signals: []assistant.HealthSignal{
			{Status: "critical", Type: "paging_monitor_alert", Count: 2},
			{Status: "warning", Type: "paging_monitor_warning", Count: 1},
			{Status: "warning", Type: "open_issue", Count: 3},
		},
		Traffic: &assistant.ServiceTraffic{RequestsPerSecond: 42.5, ErrorPercent: 1.8, LatencyP95: 812 * time.Millisecond},
	}, nil
}

// CountMonitors counts the monitors of the demo service and its team.
func (*Fake) CountMonitors(ctx context.Context, tag string) ([]assistant.MonitorCount, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if tag != "service:checkout-api" && tag != "team:checkout" {
		return nil, nil
	}
	return []assistant.MonitorCount{{Status: "Alert", Count: 2}, {Status: "Warn", Count: 1}, {Status: "OK", Count: 11}}, nil
}

func (f *Fake) AlertingMonitors(ctx context.Context, tag string) (assistant.MonitorMatches, error) {
	if err := ctx.Err(); err != nil {
		return assistant.MonitorMatches{}, err
	}
	if tag != "service:checkout-api" && tag != "team:checkout" {
		return assistant.MonitorMatches{}, nil
	}
	var matches assistant.MonitorMatches
	for _, id := range []string{"12345", "12346"} {
		m, err := f.LookupMonitor(ctx, id)
		if err != nil {
			return assistant.MonitorMatches{}, err
		}
		matches.Monitors = append(matches.Monitors, assistant.MonitorSummary{ID: m.ID, Name: m.Name})
	}
	matches.Total = len(matches.Monitors)
	return matches, nil
}

// LookupTeam knows the team owning the demo service.
func (*Fake) LookupTeam(ctx context.Context, handle string) (assistant.Team, error) {
	if err := ctx.Err(); err != nil {
		return assistant.Team{}, err
	}
	if handle != "checkout" {
		return assistant.Team{}, fmt.Errorf("look up team %q: %w", handle, assistant.ErrNotFound)
	}
	return assistant.Team{
		ID: "team-1", Name: "Checkout", Handle: "checkout", Summary: "Checkout, carts, and payments.", UserCount: 12,
		Links: []assistant.Link{{Name: "Slack", URL: "https://example.com/slack/checkout"}},
	}, nil
}

// LookupTeamByID knows the team search suggests, by its id.
func (f *Fake) LookupTeamByID(ctx context.Context, id string) (assistant.Team, error) {
	if id != "team-1" {
		return assistant.Team{}, fmt.Errorf("look up team %s: %w", id, assistant.ErrNotFound)
	}
	return f.LookupTeam(ctx, "checkout")
}

// LookupMonitor knows the demo service's alerting monitor, the one search
// suggests.
func (*Fake) LookupMonitor(ctx context.Context, id string) (assistant.Monitor, error) {
	if err := ctx.Err(); err != nil {
		return assistant.Monitor{}, err
	}
	if id == "12346" {
		return assistant.Monitor{ID: 12346, Name: "Checkout errors", Type: "query alert", State: "Alert", Tags: []string{"service:checkout-api", "team:checkout"}}, nil
	}
	if id != "12345" {
		return assistant.Monitor{}, fmt.Errorf("look up monitor %s: %w", id, assistant.ErrNotFound)
	}
	return assistant.Monitor{
		ID: 12345, Name: "API latency is high", Type: "query alert", State: "Alert",
		Since: time.Now().Add(-14 * time.Minute), Priority: 2,
		Query: "avg(last_5m):p95:trace.http.request{service:checkout-api,env:prod} > 0.5",
		Tags:  []string{"service:checkout-api", "team:checkout", "env:prod"},
	}, nil
}

// LookupHost knows the host tagged in the demo transcript.
func (*Fake) LookupHost(ctx context.Context, name string) (assistant.Host, error) {
	if err := ctx.Err(); err != nil {
		return assistant.Host{}, err
	}
	if name != "i-0a4f" {
		return assistant.Host{}, fmt.Errorf("look up host %q: %w", name, assistant.ErrNotFound)
	}
	h := assistant.Host{Name: name, Up: new(true), LastReported: time.Now().Add(-time.Minute).Unix()}
	h.Metrics.CPU = new(62.0)
	h.Metrics.IOWait = new(24.0)
	h.Metrics.Load = new(0.75)
	h.Meta.Platform, h.Meta.AgentVersion = "linux", "7.58.1"
	return h, nil
}

// LookupIncident knows the demo service's incident, the one search
// suggests.
func (*Fake) LookupIncident(ctx context.Context, id string) (assistant.Incident, error) {
	if err := ctx.Err(); err != nil {
		return assistant.Incident{}, err
	}
	if id != "42" {
		return assistant.Incident{}, fmt.Errorf("look up incident %s: %w", id, assistant.ErrNotFound)
	}
	return assistant.Incident{
		PublicID: 42, Title: "Checkout errors", Severity: "SEV-2", State: "active", Category: "live",
		Created: time.Now().Add(-2 * time.Hour), CustomerImpacted: true,
		Services: []string{"checkout-api"}, Teams: []string{"checkout"},
		Channels: []assistant.Link{{Name: "#incident-42", URL: "https://example.com/slack/incident-42"}},
	}, nil
}

// IncidentMessages tells how the demo incident went in its Slack channel.
func (*Fake) IncidentMessages(ctx context.Context, id string) ([]assistant.IncidentMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if id != "42" {
		return nil, fmt.Errorf("read the timeline of incident %s: %w", id, assistant.ErrNotFound)
	}
	start := time.Now().Add(-2 * time.Hour)
	return []assistant.IncidentMessage{
		{Author: "Datadog", At: start, Text: "**[Triggered] API latency is high** on `service:checkout-api`"},
		{Author: "Peter Caldwell", At: start.Add(time.Minute), Text: "I'll take IC. Alex has the page for checkout."},
		{Author: "Alice Hamlin", At: start.Add(3 * time.Minute), Text: "checkout-api 5xx on /cart/checkout since the v2.14 deploy, see [the monitor](/monitors/12345)."},
		{Author: "Peter Caldwell", At: start.Add(9 * time.Minute), Text: "Rolling back to v2.13, 3 pods at a time."},
	}, nil
}

const (
	demoInvestigationConclusiveID     = "11111111-1111-4111-8111-111111111111"
	demoInvestigationNeedsDirectionID = "22222222-2222-4222-8222-222222222222"
	demoInvestigationAdServerID       = "33333333-3333-4333-8333-333333333333"
)

// LookupInvestigation knows the demo investigations linked from the demo
// incident, monitors, and background-task script.
func (*Fake) LookupInvestigation(ctx context.Context, id string) (assistant.Investigation, error) {
	if err := ctx.Err(); err != nil {
		return assistant.Investigation{}, err
	}
	switch id {
	case demoInvestigationConclusiveID:
		return assistant.Investigation{
			ID:         id,
			Title:      "Checkout 500s after deploy",
			Status:     "conclusive",
			FinishedAt: time.Now().Add(-12 * time.Minute),
			Conclusions: []assistant.InvestigationConclusion{{
				Title: "Connection pool exhaustion in checkout-api",
				Summary: "Deploy v2.14 raised per-request retries from 2 to 5 without increasing pg_pool_max (50), " +
					"saturating Postgres connections under peak load and causing 503 timeouts on POST /cart/checkout.",
				AttemptNumber: 0,
			}},
			Links: []assistant.InvestigationLink{{Type: "incident", ID: "42"}},
		}, nil
	case demoInvestigationNeedsDirectionID:
		return assistant.Investigation{
			ID:         id,
			Title:      "Checkout errors on /cart",
			Status:     "needs direction",
			FinishedAt: time.Now().Add(-6 * time.Minute),
			Verification: &assistant.InvestigationVerification{
				Caveats: []string{"Multiple upstream services changed within the alert window."},
				ProposedDirections: []assistant.InvestigationDirection{
					{Title: "Check payments-gateway timeouts", SuggestedMessage: "Focus on payments-gateway timeouts during the spike."},
					{Title: "Compare canary vs baseline pods", SuggestedMessage: "Compare error rates between canary and baseline pods."},
				},
			},
		}, nil
	case demoInvestigationAdServerID:
		return assistant.Investigation{
			ID:         id,
			Title:      "Investigate ad-server error rate on GET /ads",
			Status:     "conclusive",
			FinishedAt: time.Now().Add(-3 * time.Minute),
			Conclusions: []assistant.InvestigationConclusion{{
				Title:         "Parameters call timeout in ad-server",
				Summary:       "GET /ads in ad-server returns 500 for ~64% of calls when the parameters call times out.",
				AttemptNumber: 0,
			}},
		}, nil
	default:
		return assistant.Investigation{}, fmt.Errorf("look up investigation %s: %w", id, assistant.ErrNotFound)
	}
}

// IncidentInvestigations returns the demo investigation linked to incident 42.
func (*Fake) IncidentInvestigations(ctx context.Context, id string) ([]assistant.InvestigationSummary, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if id != "42" {
		return nil, nil
	}
	return []assistant.InvestigationSummary{{
		ID:     demoInvestigationConclusiveID,
		Title:  "Checkout 500s after deploy",
		Status: "conclusive",
	}}, nil
}

// MonitorInvestigations returns the demo investigations linked to the demo
// monitors.
func (*Fake) MonitorInvestigations(ctx context.Context, id string, limit int) ([]assistant.InvestigationSummary, int, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if limit <= 0 {
		return nil, 0, nil
	}
	switch id {
	case "12345":
		return []assistant.InvestigationSummary{{
			ID:     demoInvestigationConclusiveID,
			Title:  "Checkout 500s after deploy",
			Status: "conclusive",
		}}, 2, nil
	case "12346":
		return []assistant.InvestigationSummary{{
			ID:     demoInvestigationNeedsDirectionID,
			Title:  "Checkout errors on /cart",
			Status: "needs direction",
		}}, 1, nil
	default:
		return nil, 0, nil
	}
}

// SearchEntities keeps demo mode useful without credentials or network access.
// The fixed mixed catalog exercises the same labels and attachment path as the
// real suggestions endpoint.
func (*Fake) SearchEntities(ctx context.Context, in assistant.SearchEntitiesInput) (assistant.SearchEntitiesResponse, error) {
	if err := ctx.Err(); err != nil {
		return assistant.SearchEntitiesResponse{}, err
	}
	installed := true
	serviceAccount := false
	catalog := []assistant.SearchEntity{
		{CandidateID: "fake-dashboard", EntityID: "abc-def", EntityType: "dashboard", Title: "API overview", AuthorName: "Demo User"},
		{CandidateID: "fake-monitor", EntityID: "12345", EntityType: "monitor", Name: "API latency is high", CreatorName: "Demo User"},
		{CandidateID: "fake-service", EntityID: "checkout-api", EntityType: "service", Name: "checkout-api", ProductAreas: []string{"APM"}},
		{CandidateID: "fake-incident", EntityID: "42", EntityType: "incident", Title: "Checkout errors", Severity: "SEV-2", State: "active"},
		{CandidateID: "fake-notebook", EntityID: "notebook-1", EntityType: "notebook", Name: "Incident notes", AuthorName: "Demo User"},
		{CandidateID: "fake-team", EntityID: "team-1", EntityType: "team", Name: "Checkout"},
		{CandidateID: "fake-user", EntityID: "user-1", EntityType: "user", Name: "Demo User", Email: "demo@example.com", IsServiceAccount: &serviceAccount},
		{CandidateID: "fake-integration", EntityID: "github", EntityType: "integration", Name: "GitHub", IsInstalled: &installed},
		{CandidateID: "fake-workflow", EntityID: "workflow-1", EntityType: "workflow", Name: "Deploy checkout"},
		{CandidateID: "fake-synthetic", EntityID: "synthetic-1", EntityType: "synthetic_test", Name: "Checkout availability"},
		{CandidateID: "fake-resource", EntityID: "resource-1", EntityType: "resource", Name: "GET /checkout", URL: "/apm/resource/checkout"},
		{CandidateID: "fake-sheet", EntityID: "sheet-1", EntityType: "spreadsheet", Title: "Checkout metrics", AuthorName: "Demo User"},
		{CandidateID: "fake-app", EntityID: "app-1", EntityType: "app", Name: "Incident helper"},
	}
	groups := in.SuggestionGroups
	if groups == nil {
		groups = assistant.DefaultEntitySuggestionGroups
	}
	query := strings.ToLower(strings.TrimSpace(in.RawQuery))
	limit := in.Limit
	if limit <= 0 {
		limit = 10
	}
	entities := make([]assistant.SearchEntity, 0, min(limit, len(catalog)))
	for _, entity := range catalog {
		if !slices.Contains(groups, string(entity.EntityType)) {
			continue
		}
		haystack := strings.ToLower(entity.DisplayLabel() + " " + string(entity.EntityType) + " " + entity.DisplayDetail())
		if query != "" && !strings.Contains(haystack, query) {
			continue
		}
		entities = append(entities, entity)
		if len(entities) == limit {
			break
		}
	}
	return assistant.SearchEntitiesResponse{
		SearchFlowID:           "fake-search-flow",
		Entities:               entities,
		ActiveSuggestionGroups: slices.Clone(groups),
	}, nil
}
