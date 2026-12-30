package tui

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tui/chat"
)

const watchTestConvID = "11111111-1111-1111-1111-111111111111"

type fakeWatchBackend struct {
	messages   []assistant.Message
	followUps  []assistant.FollowUp
	runs       []assistant.ConversationFollowUpRun
	listErr    error
	runsErr    error
	cancelErr  error
	resumeErr  error
	cancelled  []string
	resumedIDs []string
	resumed    []assistant.FollowUpSchedule
}

func (b *fakeWatchBackend) Send(_ context.Context, _ any, opts assistant.SendOptions, _ func(assistant.AssistantResponse) error) (string, error) {
	if opts.ConversationID != "" {
		return opts.ConversationID, nil
	}
	return watchTestConvID, nil
}

func (b *fakeWatchBackend) ConversationHistory(_ context.Context, _ assistant.ConversationHistoryInput) (*assistant.ConversationHistoryResponse, error) {
	resp := &assistant.ConversationHistoryResponse{}
	resp.Data.Type = "conversation-history-response"
	resp.Data.Attributes.Messages = b.messages
	return resp, nil
}

func (b *fakeWatchBackend) ListFollowUps(_ context.Context, _ string) ([]assistant.FollowUp, error) {
	if b.listErr != nil {
		return nil, b.listErr
	}
	return b.followUps, nil
}

func (b *fakeWatchBackend) ListConversationFollowUpRuns(_ context.Context, _ string, _ bool) ([]assistant.ConversationFollowUpRun, error) {
	if b.runsErr != nil {
		return nil, b.runsErr
	}
	return b.runs, nil
}

func (b *fakeWatchBackend) CancelFollowUp(_ context.Context, followUpID string) (assistant.FollowUp, error) {
	b.cancelled = append(b.cancelled, followUpID)
	if b.cancelErr != nil {
		return assistant.FollowUp{}, b.cancelErr
	}
	return assistant.FollowUp{ID: followUpID, ConversationID: watchTestConvID, State: assistant.FollowUpCancelled}, nil
}

func (b *fakeWatchBackend) ResumeFollowUp(_ context.Context, followUpID string, schedule assistant.FollowUpSchedule) (assistant.FollowUp, error) {
	b.resumedIDs = append(b.resumedIDs, followUpID)
	b.resumed = append(b.resumed, schedule)
	if b.resumeErr != nil {
		return assistant.FollowUp{}, b.resumeErr
	}
	return assistant.FollowUp{ID: followUpID, ConversationID: watchTestConvID, Schedule: schedule, State: assistant.FollowUpActive}, nil
}

func TestWatchesLabel(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.Local)
	tests := []struct {
		name      string
		followUps []assistant.FollowUp
		runs      []assistant.ConversationFollowUpRun
		want      string
	}{
		{name: "none", want: ""},
		{
			name: "single active watch",
			followUps: []assistant.FollowUp{{
				ID:       "fu-1",
				State:    assistant.FollowUpActive,
				Schedule: assistant.FollowUpSchedule{Kind: assistant.FollowUpScheduleOnce, At: now.Add(15 * time.Minute)},
			}},
			want: "1 watch · next 12:15",
		},
		{
			name: "multiple watches with attention",
			followUps: []assistant.FollowUp{
				{
					ID:       "fu-1",
					State:    assistant.FollowUpActive,
					Schedule: assistant.FollowUpSchedule{Kind: assistant.FollowUpScheduleOnce, At: now.Add(30 * time.Minute)},
				},
				{
					ID:    "fu-2",
					State: assistant.FollowUpWaitingForApproval,
				},
			},
			want: "2 watches · next 12:30 · 1 needs attention",
		},
		{
			name: "active running check overrides next time",
			followUps: []assistant.FollowUp{{
				ID:       "fu-1",
				State:    assistant.FollowUpActive,
				Schedule: assistant.FollowUpSchedule{Kind: assistant.FollowUpScheduleOnce, At: now.Add(5 * time.Minute)},
			}},
			runs: []assistant.ConversationFollowUpRun{{ID: "r1", State: assistant.FollowUpRunRunning}},
			want: "1 watch · checking…",
		},
		{
			name: "running check without open watch record",
			runs: []assistant.ConversationFollowUpRun{{ID: "r1", State: assistant.FollowUpRunQueued}},
			want: "watch checking…",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := watches{followUps: tc.followUps, runs: tc.runs, activeRun: hasActiveWatchRun(tc.runs), now: func() time.Time { return now }}
			if got := w.label(now); got != tc.want {
				t.Fatalf("label() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestWatchesRunNoticesAnchorByTimestamp(t *testing.T) {
	base := time.Date(2026, 12, 29, 12, 0, 0, 0, time.Local)
	b0 := agent.Block{ID: agent.BlockID{Scope: agent.ScopeMessage, Key: "m0"}, CreatedAt: base.UnixMilli()}
	b1 := agent.Block{ID: agent.BlockID{Scope: agent.ScopeMessage, Key: "m1"}, CreatedAt: base.Add(time.Minute).UnixMilli()}
	b2 := agent.Block{ID: agent.BlockID{Scope: agent.ScopeMessage, Key: "m2"}, CreatedAt: base.Add(6 * time.Minute).UnixMilli()}
	blocks := []agent.Block{b0, b1, b2}

	w := watches{
		now: func() time.Time { return base.Add(10 * time.Minute) },
		runs: []assistant.ConversationFollowUpRun{
			{
				ID:          "run-1",
				Instruction: "Check checkout-api error rate",
				State:       assistant.FollowUpRunCompleted,
				CreatedAt:   base.Add(5 * time.Minute),
			},
			{
				ID:          "run-2",
				Instruction: "Verify pods stay healthy",
				State:       assistant.FollowUpRunRunning,
				CreatedAt:   base.Add(9 * time.Minute),
			},
		},
	}

	notices := w.runNotices(blocks)
	if len(notices) != 2 {
		t.Fatalf("len(notices) = %d, want 2", len(notices))
	}
	if notices[0].After != b1.ID || !strings.Contains(notices[0].Notice.Text, "Scheduled check · 12:05") || !strings.Contains(notices[0].Notice.Text, "Check checkout-api error rate") {
		t.Fatalf("notices[0] = %+v, want anchored after m1 with timestamp and instruction", notices[0])
	}
	if notices[1].After != b2.ID || !strings.Contains(notices[1].Notice.Text, "Scheduled check running · 12:09") {
		t.Fatalf("notices[1] = %+v, want anchored after m2", notices[1])
	}
	if notices[0].ID == notices[1].ID || notices[0].ID&(1<<63) == 0 {
		t.Fatalf("notice IDs must be distinct high-bit IDs: %x, %x", notices[0].ID, notices[1].ID)
	}
}

func TestTranscriptNoticesPlacePriorLocalNoticesBeforeWatchDivider(t *testing.T) {
	base := time.Date(2026, 12, 29, 12, 0, 0, 0, time.Local)
	reply1 := assistant.Message{MessageID: "m1", Role: "assistant", Content: assistant.TextContent("Scheduled."), CreatedAt: base.UnixMilli()}
	reply2 := assistant.Message{MessageID: "m2", Role: "assistant", Content: assistant.TextContent("Check done."), CreatedAt: base.Add(2 * time.Minute).UnixMilli()}
	backend := &fakeWatchBackend{messages: []assistant.Message{reply1, reply2}}
	engine := agent.New(backend, agent.Config{ConversationID: watchTestConvID})
	defer engine.Close()
	loaded, err := engine.LoadConversation(context.Background(), watchTestConvID)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.InstallConversation(context.Background(), loaded); err != nil {
		t.Fatal(err)
	}

	m := New(Config{Engine: engine, FollowUps: backend})
	defer m.Detach()
	m.watches.now = func() time.Time { return base.Add(3 * time.Minute) }
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	// Local notice anchored to reply1 (posted before the scheduled check arrived).
	m.notices = append(m.notices, chat.NoticeItem{
		ID:     1,
		After:  m.state.Blocks[0].ID,
		Notice: chat.Notice{Level: chat.NoticeInfo, Text: "Prior local notice"},
	})
	m.watches.runs = []assistant.ConversationFollowUpRun{{
		ID:          "run-1",
		Instruction: "Check monitors",
		State:       assistant.FollowUpRunCompleted,
		CreatedAt:   base.Add(time.Minute),
	}}
	m.syncTranscript()

	doc := ansi.Strip(m.list.Document())
	localPos := strings.Index(doc, "Prior local notice")
	dividerPos := strings.Index(doc, "Scheduled check")
	replyPos := strings.Index(doc, "Check done.")
	if localPos < 0 || dividerPos < 0 || replyPos < 0 || localPos >= dividerPos || dividerPos >= replyPos {
		t.Fatalf("unexpected ordering (local=%d divider=%d reply=%d):\n%s", localPos, dividerPos, replyPos, doc)
	}
}

func TestWatchesRunTransitionRefreshesConversationAndNotifies(t *testing.T) {
	base := time.Date(2026, 12, 29, 12, 0, 0, 0, time.Local)
	userMsg := assistant.Message{MessageID: "m1", Role: "user", Content: assistant.TextContent("watch deploy"), CreatedAt: base.UnixMilli()}
	reply1 := assistant.Message{MessageID: "m2", Role: "assistant", Content: assistant.TextContent("Scheduled check."), CreatedAt: base.Add(time.Minute).UnixMilli()}
	reply2 := assistant.Message{MessageID: "m3", Role: "assistant", Content: assistant.TextContent("Deploy is healthy."), CreatedAt: base.Add(5 * time.Minute).UnixMilli()}

	backend := &fakeWatchBackend{
		messages: []assistant.Message{userMsg, reply1},
		followUps: []assistant.FollowUp{{
			ID:             "fu-1",
			ConversationID: watchTestConvID,
			Instruction:    "Check deploy",
			Schedule:       assistant.FollowUpSchedule{Kind: assistant.FollowUpScheduleOnce, At: base.Add(5 * time.Minute)},
			State:          assistant.FollowUpActive,
		}},
		runs: []assistant.ConversationFollowUpRun{{
			ID:          "run-1",
			FollowUpID:  "fu-1",
			Instruction: "Check deploy",
			State:       assistant.FollowUpRunRunning,
			CreatedAt:   base.Add(4 * time.Minute),
		}},
	}

	engine := agent.New(backend, agent.Config{ConversationID: watchTestConvID})
	defer engine.Close()
	loaded, err := engine.LoadConversation(context.Background(), watchTestConvID)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.InstallConversation(context.Background(), loaded); err != nil {
		t.Fatal(err)
	}

	m := New(Config{Engine: engine, FollowUps: backend})
	defer m.Detach()
	m.watches.now = func() time.Time { return base }
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m.terminal.focused = false

	// First snapshot establishes baseline: no refresh, no notification.
	_, gen := m.watches.runsTask.start(context.Background(), watchRequestTimeout)
	cmd := m.applyWatchRunsResult(watchRunsResultMsg{
		epoch:          m.conversationEpoch,
		generation:     gen,
		conversationID: watchTestConvID,
		runs:           backend.runs,
	})
	if m.terminal.outcome != "" {
		t.Fatalf("baseline set terminal outcome %q", m.terminal.outcome)
	}
	if cmd == nil {
		t.Fatal("expected poll tick cmd while run is active")
	}

	// Backend finishes the run and persists reply2 into history.
	backend.messages = []assistant.Message{userMsg, reply1, reply2}
	backend.followUps = nil
	completedRuns := []assistant.ConversationFollowUpRun{{
		ID:          "run-1",
		FollowUpID:  "fu-1",
		Instruction: "Check deploy",
		State:       assistant.FollowUpRunCompleted,
		CreatedAt:   base.Add(4 * time.Minute),
	}}

	_, gen = m.watches.runsTask.start(context.Background(), watchRequestTimeout)
	refreshCmd := m.applyWatchRunsResult(watchRunsResultMsg{
		epoch:          m.conversationEpoch,
		generation:     gen,
		conversationID: watchTestConvID,
		runs:           completedRuns,
	})
	if m.terminal.outcome != ansi.ProgramStateDone {
		t.Fatalf("terminal outcome = %q, want %q", m.terminal.outcome, ansi.ProgramStateDone)
	}
	if !m.watches.refreshTask.running() {
		t.Fatal("expected conversation refresh to start on completed run")
	}

	// Execute the real command returned by applyWatchRunsResult (so the real
	// refreshTask context is exercised through RefreshConversation).
	for _, msg := range flattenMsgs(t, refreshCmd) {
		if refreshMsg, ok := msg.(watchRefreshResultMsg); ok {
			m.applyWatchRefreshResult(refreshMsg)
		}
	}
	// Pump the Run==0 EventState emitted by RefreshConversation.
	ev := <-m.events
	m.Update(engineEventMsg{ev: ev})

	if got := len(m.state.Blocks); got != 3 {
		t.Fatalf("blocks after refresh = %d, want 3", got)
	}
	doc := ansi.Strip(m.list.Document())
	if !strings.Contains(doc, "Scheduled check · 12:04") || !strings.Contains(doc, "Deploy is healthy.") {
		t.Fatalf("transcript missing divider or new reply:\n%s", doc)
	}
}

func TestWatchesNextUserPromptAfterRefreshDoesNotShowStaleCachedText(t *testing.T) {
	base := time.Date(2026, 12, 29, 12, 0, 0, 0, time.Local)
	backend := &fakeWatchBackend{
		messages: []assistant.Message{
			{MessageID: "m1", Role: "user", Content: assistant.TextContent("first prompt text"), CreatedAt: base.UnixMilli()},
			assistant.AssistantMessage("m2", assistant.TextContent("scheduled check reply")),
		},
	}
	engine := agent.New(backend, agent.Config{ConversationID: watchTestConvID})
	defer engine.Close()

	m := New(Config{Engine: engine, FollowUps: backend})
	defer m.Detach()
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

	// Turn 1 mints ScopeLocal key "1" and caches its render in m.list.
	m.startTurn(m.engine.StartTurn, agent.TurnInput{Message: "first prompt text"})
	for ev := range m.events {
		m.Update(engineEventMsg{ev: ev})
		if ev.Run != 0 && ev.Terminal() {
			break
		}
	}
	if doc := ansi.Strip(m.list.Document()); !strings.Contains(doc, "first prompt text") {
		t.Fatalf("setup: missing first prompt:\n%s", doc)
	}

	// Background watch refresh replaces transcript from history.
	loaded, err := engine.LoadConversation(context.Background(), watchTestConvID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.RefreshConversation(context.Background(), loaded); err != nil {
		t.Fatal(err)
	}
	m.Update(engineEventMsg{ev: <-m.events})

	// Turn 2 must render its own text, never the cached render of Turn 1.
	m.startTurn(m.engine.StartTurn, agent.TurnInput{Message: "second prompt text"})
	for ev := range m.events {
		m.Update(engineEventMsg{ev: ev})
		if ev.Run != 0 && ev.Terminal() {
			break
		}
	}
	doc := ansi.Strip(m.list.Document())
	if !strings.Contains(doc, "second prompt text") {
		t.Fatalf("second prompt showed stale cached text:\n%s", doc)
	}
}

func TestWatchesDeferRefreshWhileBusyAndDisableOn404(t *testing.T) {
	backend := &fakeWatchBackend{}
	engine := agent.New(backend, agent.Config{ConversationID: watchTestConvID})
	defer engine.Close()

	m := New(Config{Engine: engine, FollowUps: backend})
	defer m.Detach()
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m.watches.hasBaseline = true
	m.watches.seenRuns = map[string]assistant.FollowUpRunState{"r1": assistant.FollowUpRunRunning}

	// Busy operation defers refresh instead of fighting the active turn.
	m.op.kind = opTurn
	_, gen := m.watches.runsTask.start(context.Background(), watchRequestTimeout)
	m.applyWatchRunsResult(watchRunsResultMsg{
		epoch:          m.conversationEpoch,
		generation:     gen,
		conversationID: watchTestConvID,
		runs:           []assistant.ConversationFollowUpRun{{ID: "r1", State: assistant.FollowUpRunRequiresAction}},
	})
	if !m.watches.pendingRefresh || m.watches.refreshTask.running() {
		t.Fatalf("busy transition: pendingRefresh=%v running=%v, want true/false", m.watches.pendingRefresh, m.watches.refreshTask.running())
	}

	// Returning to idle flushes the deferred refresh; pendingRefresh stays true
	// until RefreshConversation succeeds.
	m.op.kind = opIdle
	if cmd := m.flushWatchRefresh(); cmd == nil || !m.watches.pendingRefresh || !m.watches.refreshTask.running() {
		t.Fatalf("flushWatchRefresh did not start refresh: pending=%v running=%v", m.watches.pendingRefresh, m.watches.refreshTask.running())
	}

	// A 404 disables polling for the session.
	_, listGen := m.watches.listTask.start(context.Background(), watchRequestTimeout)
	m.applyWatchListResult(watchListResultMsg{
		epoch:          m.conversationEpoch,
		generation:     listGen,
		conversationID: watchTestConvID,
		err:            &assistant.APIError{StatusCode: http.StatusNotFound, Detail: "Follow Ups are not enabled"},
	})
	if !m.watches.disabled || m.watches.shouldPollList(false) || m.watches.shouldPollRuns() {
		t.Fatal("404 did not disable watch polling")
	}
}

func TestWatchesHardeningEdgeCases(t *testing.T) {
	base := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)

	t.Run("stale opGen reloads instead of overwriting newer state", func(t *testing.T) {
		backend := &fakeWatchBackend{
			messages: []assistant.Message{assistant.AssistantMessage("m1", assistant.TextContent("stale"))},
		}
		engine := agent.New(backend, agent.Config{ConversationID: watchTestConvID})
		defer engine.Close()
		m := New(Config{Engine: engine, FollowUps: backend})
		defer m.Detach()
		m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

		cmd := m.requestWatchRefresh()
		// A turn/rename advances m.op.gen while LoadConversation is in flight.
		m.op.gen++
		backend.messages = []assistant.Message{assistant.AssistantMessage("m2", assistant.TextContent("fresh"))}

		msgs := flattenMsgs(t, cmd)
		var retryCmd tea.Cmd
		for _, msg := range msgs {
			if rm, ok := msg.(watchRefreshResultMsg); ok {
				retryCmd = m.applyWatchRefreshResult(rm)
			}
		}
		if retryCmd == nil || !m.watches.refreshTask.running() {
			t.Fatal("expected stale opGen refresh to trigger a fresh reload")
		}
		// Apply the fresh reload.
		for _, msg := range flattenMsgs(t, retryCmd) {
			if rm, ok := msg.(watchRefreshResultMsg); ok {
				m.applyWatchRefreshResult(rm)
			}
		}
		m.Update(engineEventMsg{ev: <-m.events})
		if got := m.state.Blocks; len(got) != 1 || got[0].Markdown.Content != "fresh" {
			t.Fatalf("blocks = %+v, want fresh", got)
		}
	})

	t.Run("shared conversation 404 stops only that conversation and read-only keeps polling", func(t *testing.T) {
		backend := &fakeWatchBackend{}
		engine := agent.New(backend, agent.Config{ConversationID: watchTestConvID})
		defer engine.Close()
		m := New(Config{Engine: engine, FollowUps: backend})
		defer m.Detach()
		m.state.ReadOnly = true

		if !m.watches.shouldPollRuns() {
			t.Fatal("read-only conversation should continue polling runs")
		}
		_, gen := m.watches.runsTask.start(context.Background(), watchRequestTimeout)
		m.applyWatchRunsResult(watchRunsResultMsg{
			epoch:          m.conversationEpoch,
			generation:     gen,
			conversationID: watchTestConvID,
			err:            &assistant.APIError{StatusCode: http.StatusNotFound, Detail: "Conversation not found"},
		})
		if m.watches.disabled {
			t.Fatal("revoked share 404 disabled watches org-wide")
		}
		if !m.watches.conversationStopped || m.watches.shouldPollRuns() {
			t.Fatal("revoked share 404 did not stop polling for current conversation")
		}
		m.watches.reset()
		if m.watches.conversationStopped || m.watches.disabled {
			t.Fatal("reset did not clear per-conversation stop")
		}
	})

	t.Run("runs 404 winning race reports feature unavailability for /watches", func(t *testing.T) {
		backend := &fakeWatchBackend{}
		engine := agent.New(backend, agent.Config{ConversationID: watchTestConvID})
		defer engine.Close()
		m := New(Config{Engine: engine, FollowUps: backend})
		defer m.Detach()
		m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
		m.watches.openPromptAfterLoad = true

		_, gen := m.watches.runsTask.start(context.Background(), watchRequestTimeout)
		m.applyWatchRunsResult(watchRunsResultMsg{
			epoch:          m.conversationEpoch,
			generation:     gen,
			conversationID: watchTestConvID,
			err:            &assistant.APIError{StatusCode: http.StatusNotFound, Detail: "Follow Ups are not enabled"},
		})
		if !m.watches.disabled || m.watches.openPromptAfterLoad {
			t.Fatal("expected runs 404 to disable watches and resolve pending /watches")
		}
		if got := latestNotice(m).Text; !strings.Contains(got, "not enabled") {
			t.Fatalf("notice = %q, want not enabled warning", got)
		}
	})

	t.Run("expired refresh context keeps pendingRefresh true for retry", func(t *testing.T) {
		backend := &fakeWatchBackend{messages: []assistant.Message{assistant.AssistantMessage("m1", assistant.TextContent("hi"))}}
		engine := agent.New(backend, agent.Config{ConversationID: watchTestConvID})
		defer engine.Close()
		m := New(Config{Engine: engine, FollowUps: backend})
		defer m.Detach()

		loaded, _ := engine.LoadConversation(context.Background(), watchTestConvID)
		m.watches.pendingRefresh = true
		_, gen := m.watches.refreshTask.start(context.Background(), watchRequestTimeout)
		expiredCtx, cancel := context.WithCancel(context.Background())
		cancel()
		m.applyWatchRefreshResult(watchRefreshResultMsg{
			epoch:        m.conversationEpoch,
			generation:   gen,
			opGen:        m.op.gen,
			ctx:          expiredCtx,
			conversation: loaded,
		})
		if !m.watches.pendingRefresh || m.watches.refreshFailures == 0 {
			t.Fatalf("expired context lost pendingRefresh: pending=%v failures=%d", m.watches.pendingRefresh, m.watches.refreshFailures)
		}
	})

	t.Run("older terminal runs remain while evicted active runs are dropped", func(t *testing.T) {
		oldDone := assistant.ConversationFollowUpRun{ID: "run-1", State: assistant.FollowUpRunCompleted, CreatedAt: base}
		oldRunning := assistant.ConversationFollowUpRun{ID: "run-2", State: assistant.FollowUpRunRunning, CreatedAt: base.Add(time.Minute)}
		newRun := assistant.ConversationFollowUpRun{ID: "run-101", State: assistant.FollowUpRunCompleted, CreatedAt: base.Add(time.Hour)}
		merged := mergeWatchRuns([]assistant.ConversationFollowUpRun{oldDone, oldRunning}, []assistant.ConversationFollowUpRun{newRun})
		if len(merged) != 2 || merged[0].ID != "run-1" || merged[1].ID != "run-101" {
			t.Fatalf("merged = %+v, want [run-1, run-101] (without evicted active run-2)", merged)
		}
	})

	t.Run("new check divider stays after earlier untimed live prompt", func(t *testing.T) {
		b0 := agent.Block{ID: agent.BlockID{Scope: agent.ScopeMessage, Key: "m0"}, CreatedAt: base.UnixMilli()}
		b1 := agent.Block{ID: agent.BlockID{Scope: agent.ScopeLocal, Key: "2"}, CreatedAt: 0}
		w := watches{
			now:        func() time.Time { return base.Add(2 * time.Minute) },
			runs:       []assistant.ConversationFollowUpRun{{ID: "r1", State: assistant.FollowUpRunCompleted, CreatedAt: base.Add(time.Minute)}},
			runAnchors: map[string]agent.BlockID{"r1": b1.ID},
		}
		got := w.runNotices([]agent.Block{b0, b1})[0].After
		if got != b1.ID {
			t.Fatalf("anchor = %+v, want %+v (after earlier untimed live prompt)", got, b1.ID)
		}
	})

	t.Run("untimed live chat keeps older check divider ahead of later live prompt", func(t *testing.T) {
		b0 := agent.Block{ID: agent.BlockID{Scope: agent.ScopeLocal, Key: "1"}, CreatedAt: 0}
		b1 := agent.Block{ID: agent.BlockID{Scope: agent.ScopeLocal, Key: "2"}, CreatedAt: 0}
		w := watches{
			now:        func() time.Time { return base.Add(2 * time.Minute) },
			runs:       []assistant.ConversationFollowUpRun{{ID: "r1", State: assistant.FollowUpRunCompleted, CreatedAt: base.Add(time.Minute)}},
			runAnchors: map[string]agent.BlockID{"r1": b0.ID},
		}
		got := w.runNotices([]agent.Block{b0, b1})[0].After
		if got != b0.ID {
			t.Fatalf("anchor = %+v, want %+v (ahead of later untimed prompt)", got, b0.ID)
		}
	})

	t.Run("503 storage not configured disables polling org-wide and owned 404 scopes to conversation", func(t *testing.T) {
		if orgDisabled, convMissing := classifyWatchError(&assistant.APIError{
			StatusCode: http.StatusServiceUnavailable,
			Detail:     "Follow Ups storage is not configured",
		}); !orgDisabled || convMissing {
			t.Fatalf("503 not configured = (%v, %v), want (true, false)", orgDisabled, convMissing)
		}
		if orgDisabled, convMissing := classifyWatchError(&assistant.APIError{
			StatusCode: http.StatusNotFound,
			Detail:     "Conversation not found",
		}); orgDisabled || !convMissing {
			t.Fatalf("404 conversation not found = (%v, %v), want (false, true)", orgDisabled, convMissing)
		}
	})

	t.Run("evicted running check does not stick activeRun true", func(t *testing.T) {
		backend := &fakeWatchBackend{}
		engine := agent.New(backend, agent.Config{ConversationID: watchTestConvID})
		defer engine.Close()
		m := New(Config{Engine: engine, FollowUps: backend})
		defer m.Detach()
		m.watches.hasBaseline = true
		m.watches.runs = []assistant.ConversationFollowUpRun{{ID: "old-running", State: assistant.FollowUpRunRunning, CreatedAt: base}}
		m.watches.activeRun = true

		_, gen := m.watches.runsTask.start(context.Background(), watchRequestTimeout)
		m.applyWatchRunsResult(watchRunsResultMsg{
			epoch:          m.conversationEpoch,
			generation:     gen,
			conversationID: watchTestConvID,
			runs:           []assistant.ConversationFollowUpRun{{ID: "new-done", State: assistant.FollowUpRunCompleted, CreatedAt: base.Add(time.Hour)}},
		})
		if m.watches.hasActiveRun() {
			t.Fatal("evicted running check kept activeRun true")
		}
	})

	t.Run("overlapping watch completions coalesce without cancelling in-flight refresh", func(t *testing.T) {
		backend := &fakeWatchBackend{messages: []assistant.Message{assistant.AssistantMessage("m1", assistant.TextContent("first"))}}
		engine := agent.New(backend, agent.Config{ConversationID: watchTestConvID})
		defer engine.Close()
		m := New(Config{Engine: engine, FollowUps: backend})
		defer m.Detach()

		firstCmd := m.requestWatchRefresh()
		firstGen := m.watches.refreshTask.gen
		if secondCmd := m.requestWatchRefresh(); secondCmd != nil || m.watches.refreshTask.gen != firstGen || !m.watches.refreshStale {
			t.Fatalf("second refresh cancelled in-flight load: cmd=%v gen=%d/%d stale=%v", secondCmd != nil, m.watches.refreshTask.gen, firstGen, m.watches.refreshStale)
		}

		// Completing the first load should trigger one coalesced follow-up refresh.
		var followUpCmd tea.Cmd
		for _, msg := range flattenMsgs(t, firstCmd) {
			if rm, ok := msg.(watchRefreshResultMsg); ok {
				followUpCmd = m.applyWatchRefreshResult(rm)
			}
		}
		if followUpCmd == nil || m.watches.refreshStale || !m.watches.refreshTask.running() {
			t.Fatalf("expected coalesced follow-up refresh: cmd=%v stale=%v running=%v", followUpCmd != nil, m.watches.refreshStale, m.watches.refreshTask.running())
		}
	})

	t.Run("automatic runs tick backs off after watchMaxRetries and retries once due", func(t *testing.T) {
		backend := &fakeWatchBackend{}
		engine := agent.New(backend, agent.Config{ConversationID: watchTestConvID})
		defer engine.Close()
		m := New(Config{Engine: engine, FollowUps: backend})
		defer m.Detach()
		now := base
		m.watches.now = func() time.Time { return now }
		m.watches.pendingRefresh = true
		m.watches.refreshFailures = watchMaxRetries - 1
		m.watches.recordRefreshFailure()

		// Before backoff elapses, runs tick does not hammer history.
		m.applyWatchRunsTick(watchRunsTickMsg{epoch: m.conversationEpoch, pollGen: m.watches.runsTickGen})
		if m.watches.refreshTask.running() {
			t.Fatal("automatic runs tick started refresh before backoff elapsed")
		}

		// Once backoff elapses, runs tick retries so transient outages self-heal.
		now = now.Add(watchRefreshRetryBase)
		m.applyWatchRunsTick(watchRunsTickMsg{epoch: m.conversationEpoch, pollGen: m.watches.runsTickGen})
		if !m.watches.refreshTask.running() {
			t.Fatal("automatic runs tick did not retry after backoff elapsed")
		}
	})

	t.Run("runs tick refreshes history while unanswered approval_request is visible including read-only and respects backoff", func(t *testing.T) {
		backend := &fakeWatchBackend{}
		engine := agent.New(backend, agent.Config{ConversationID: watchTestConvID})
		defer engine.Close()
		m := New(Config{Engine: engine, FollowUps: backend})
		defer m.Detach()
		now := base
		m.watches.now = func() time.Time { return now }
		m.state.ReadOnly = true
		m.state.Blocks = []agent.Block{{
			ID:   agent.BlockID{Scope: agent.ScopeTool, Key: "a1"},
			Kind: assistant.KindToolCall,
			Tool: &agent.ToolBlock{Name: "approval_request", Status: agent.ToolAwaitingApproval},
		}}

		// Backoff blocks approval refresh during an outage.
		m.watches.refreshFailures = watchMaxRetries - 1
		m.watches.recordRefreshFailure()
		m.applyWatchRunsTick(watchRunsTickMsg{epoch: m.conversationEpoch, pollGen: m.watches.runsTickGen})
		if m.watches.refreshTask.running() {
			t.Fatal("runs tick bypassed retry backoff for approval refresh")
		}

		// Once due, runs tick refreshes even in a read-only conversation.
		now = now.Add(watchRefreshRetryBase)
		m.applyWatchRunsTick(watchRunsTickMsg{epoch: m.conversationEpoch, pollGen: m.watches.runsTickGen})
		if !m.watches.refreshTask.running() {
			t.Fatal("expected runs tick to refresh read-only unanswered approval_request once due")
		}
	})

	t.Run("awaitedApprovalGate scans the tail back to an answer or an accepted prompt", func(t *testing.T) {
		gateID := agent.BlockID{Scope: agent.ScopeTool, Key: "a1"}
		gate := func(status agent.ToolStatus) agent.Block {
			return agent.Block{ID: gateID, Kind: assistant.KindToolCall, Tool: &agent.ToolBlock{Name: "approval_request", Status: status, IsClientSide: true}}
		}
		// The server's result for the approved call takes over the gate's block.
		ranCall := agent.Block{ID: gateID, Kind: assistant.KindToolCall, Tool: &agent.ToolBlock{Name: "create_notebook", Status: agent.ToolSuccess}}
		reply := agent.Block{
			ID:       agent.BlockID{Scope: agent.ScopeMessage, Key: "m-ans", Kind: assistant.KindText},
			Role:     assistant.RoleAssistant,
			Kind:     assistant.KindText,
			Complete: true,
			Markdown: &assistant.MarkdownPayload{Content: "Done."},
		}
		prompt := agent.Block{
			ID:       agent.BlockID{Scope: agent.ScopeLocal, Key: "2"},
			Role:     assistant.RoleUser,
			Kind:     assistant.KindText,
			Complete: true,
			Markdown: &assistant.MarkdownPayload{Content: "next"},
		}
		tests := []struct {
			name       string
			blocks     []agent.Block
			unsent     []agent.BlockID
			remembered agent.BlockID
			want       bool
		}{
			{name: "gate awaiting approval", blocks: []agent.Block{gate(agent.ToolAwaitingApproval)}, want: true},
			{name: "gate approved without its answer", blocks: []agent.Block{gate(agent.ToolSuccess)}, want: true},
			{name: "gate approved and answered", blocks: []agent.Block{gate(agent.ToolSuccess), reply}},
			{name: "gate denied", blocks: []agent.Block{gate(agent.ToolError)}},
			{name: "remembered gate taken over by the approved call's result", blocks: []agent.Block{ranCall}, remembered: gateID, want: true},
			{name: "remembered gate's call answered", blocks: []agent.Block{ranCall, reply}, remembered: gateID},
			{name: "server call never seen as a gate", blocks: []agent.Block{ranCall}},
			{name: "prompt the backend did not accept", blocks: []agent.Block{gate(agent.ToolAwaitingApproval), prompt}, unsent: []agent.BlockID{prompt.ID}, want: true},
			{name: "prompt the backend accepted", blocks: []agent.Block{gate(agent.ToolAwaitingApproval), prompt}},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				_, got := awaitedApprovalGate(agent.State{Blocks: tc.blocks, Unsent: tc.unsent}, tc.remembered)
				if got != tc.want {
					t.Fatalf("awaitedApprovalGate() = %v, want %v", got, tc.want)
				}
			})
		}
	})

	t.Run("refresh keeps waiting after the approved call's result replaces its gate", func(t *testing.T) {
		gateCall := assistant.ToolCallContent("a1", "approval_request", `{"tool_name":"create_notebook"}`)
		gateCall.Type = assistant.ContentClientToolCall
		approved := assistant.Content{
			Type: assistant.ContentClientToolResponse,
			Tool: &assistant.ToolPayload{ToolCallID: "a1", Status: "success", Metadata: &assistant.ToolMetadata{Name: "approval_request"}},
		}
		backend := &fakeWatchBackend{messages: []assistant.Message{
			{MessageID: "u1", Role: "user", Content: assistant.TextContent("check")},
			assistant.AssistantMessage("s1", assistant.ToolCallContent("a1", "create_notebook", `{}`)),
			assistant.AssistantMessage("g1", gateCall),
			assistant.AssistantMessage("g2", approved),
		}}
		engine := agent.New(backend, agent.Config{ConversationID: watchTestConvID})
		defer engine.Close()
		loaded, err := engine.LoadConversation(context.Background(), watchTestConvID)
		if err != nil {
			t.Fatal(err)
		}
		if err := engine.InstallConversation(context.Background(), loaded); err != nil {
			t.Fatal(err)
		}
		m := New(Config{Engine: engine, FollowUps: backend})
		defer m.Detach()
		refresh := func() {
			t.Helper()
			for _, msg := range flattenMsgs(t, m.requestWatchRefresh()) {
				if rm, ok := msg.(watchRefreshResultMsg); ok {
					m.applyWatchRefreshResult(rm)
				}
			}
		}

		// The server ran the approved call, but its answer is not saved yet.
		backend.messages = append(backend.messages, assistant.AssistantMessage("s2", assistant.ToolResultContent("a1", "create_notebook", assistant.ToolStatusSuccess, "{}")))
		refresh()
		if !m.watches.needsApprovalRefresh(engine.State()) {
			t.Fatal("stopped refreshing once the approved call's result replaced its gate")
		}

		backend.messages = append(backend.messages, assistant.AssistantMessage("m1", assistant.TextContent("Notebook created.")))
		refresh()
		if m.watches.needsApprovalRefresh(engine.State()) {
			t.Fatal("kept refreshing after the answer landed")
		}
	})

	t.Run("discovering an open watch shortens a pending idle runs tick to active cadence", func(t *testing.T) {
		backend := &fakeWatchBackend{}
		engine := agent.New(backend, agent.Config{ConversationID: watchTestConvID})
		defer engine.Close()
		m := New(Config{Engine: engine, FollowUps: backend})
		defer m.Detach()

		// Runs returns empty first -> arms 2m idle tick.
		m.scheduleWatchPolls()
		if m.watches.runsTickInterval != watchIdlePollInterval {
			t.Fatalf("initial runsTickInterval = %v, want %v", m.watches.runsTickInterval, watchIdlePollInterval)
		}
		idleGen := m.watches.runsTickGen

		// List then discovers an open watch -> shortens tick to 10s with a new generation.
		_, listGen := m.watches.listTask.start(context.Background(), watchRequestTimeout)
		m.applyWatchListResult(watchListResultMsg{
			epoch:          m.conversationEpoch,
			generation:     listGen,
			conversationID: watchTestConvID,
			followUps:      []assistant.FollowUp{{ID: "fu-1", ConversationID: watchTestConvID, State: assistant.FollowUpActive}},
		})
		if m.watches.runsTickInterval != watchRunsPollInterval || m.watches.runsTickGen == idleGen {
			t.Fatalf("runs tick not shortened: interval=%v gen=%d/%d", m.watches.runsTickInterval, m.watches.runsTickGen, idleGen)
		}
	})

	t.Run("delayed baseline poll after suspend still reconciles check active during restore", func(t *testing.T) {
		backend := &fakeWatchBackend{
			messages: []assistant.Message{assistant.AssistantMessage("m1", assistant.TextContent("partial"))},
		}
		backend.messages[0].CreatedAt = base.Add(time.Minute).UnixMilli()
		engine := agent.New(backend, agent.Config{ConversationID: watchTestConvID})
		defer engine.Close()
		loaded, _ := engine.LoadConversation(context.Background(), watchTestConvID)
		_ = engine.InstallConversation(context.Background(), loaded)
		m := New(Config{Engine: engine, FollowUps: backend})
		defer m.Detach()
		// History was read at base+2m, then laptop slept 2 hours before first poll.
		m.watches.baselineAt = base.Add(2 * time.Minute)
		m.watches.now = func() time.Time { return base.Add(2 * time.Hour) }

		_, gen := m.watches.runsTask.start(context.Background(), watchRequestTimeout)
		m.applyWatchRunsResult(watchRunsResultMsg{
			epoch:          m.conversationEpoch,
			generation:     gen,
			conversationID: watchTestConvID,
			runs: []assistant.ConversationFollowUpRun{{
				ID:        "run-mid-restore",
				State:     assistant.FollowUpRunCompleted,
				CreatedAt: base,
			}},
		})
		if !m.watches.refreshTask.running() {
			t.Fatal("expected delayed baseline poll to reconcile run active at baselineAt")
		}
	})

	t.Run("explicit /watches rechecks after disabled or conversation 404", func(t *testing.T) {
		backend := &fakeWatchBackend{followUps: []assistant.FollowUp{{ID: "fu-1", ConversationID: watchTestConvID, State: assistant.FollowUpActive}}}
		engine := agent.New(backend, agent.Config{ConversationID: watchTestConvID})
		defer engine.Close()
		m := New(Config{Engine: engine, FollowUps: backend})
		defer m.Detach()
		m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
		m.watches.disabled = true
		m.watches.conversationStopped = true

		_, cmd := m.dispatchCommand("watches", "")
		for _, msg := range flattenMsgs(t, cmd) {
			m.Update(msg)
		}
		if m.watches.disabled || m.watches.conversationStopped || m.commandPrompt == nil {
			t.Fatalf("explicit /watches did not recover: disabled=%v stopped=%v prompt=%v", m.watches.disabled, m.watches.conversationStopped, m.commandPrompt != nil)
		}
	})

	t.Run("local user notice anchor remaps to persisted message ID on refresh", func(t *testing.T) {
		backend := &fakeWatchBackend{
			messages: []assistant.Message{
				{MessageID: "srv-u1", Role: "user", Content: assistant.TextContent("hello")},
				assistant.AssistantMessage("srv-a1", assistant.TextContent("scheduled check")),
			},
		}
		engine := agent.New(backend, agent.Config{ConversationID: watchTestConvID})
		defer engine.Close()
		m := New(Config{Engine: engine, FollowUps: backend})
		defer m.Detach()
		m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

		m.startTurn(m.engine.StartTurn, agent.TurnInput{Message: "hello"})
		for ev := range m.events {
			m.Update(engineEventMsg{ev: ev})
			if ev.Run != 0 && ev.Terminal() {
				break
			}
		}
		localID := m.state.Blocks[0].ID
		m.notices = []chat.NoticeItem{{ID: 1, After: localID, Notice: chat.Notice{Level: chat.NoticeInfo, Text: "Connection restored"}}}

		cmd := m.requestWatchRefresh()
		for _, msg := range flattenMsgs(t, cmd) {
			if rm, ok := msg.(watchRefreshResultMsg); ok {
				m.applyWatchRefreshResult(rm)
			}
		}
		want := agent.BlockID{Scope: agent.ScopeMessage, Key: "srv-u1", Kind: assistant.KindText}
		if m.notices[0].After != want {
			t.Fatalf("notice anchor = %+v, want %+v", m.notices[0].After, want)
		}
	})

	t.Run("watch prompt does not steal focus while user is drafting", func(t *testing.T) {
		backend := &fakeWatchBackend{followUps: []assistant.FollowUp{{ID: "fu-1", ConversationID: watchTestConvID, State: assistant.FollowUpActive}}}
		engine := agent.New(backend, agent.Config{ConversationID: watchTestConvID})
		defer engine.Close()
		m := New(Config{Engine: engine, FollowUps: backend})
		defer m.Detach()
		m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
		m.editor.SetValue("typing a message")

		_, gen := m.watches.listTask.start(context.Background(), watchRequestTimeout)
		m.watches.openPromptAfterLoad = true
		m.applyWatchListResult(watchListResultMsg{
			epoch:          m.conversationEpoch,
			generation:     gen,
			conversationID: watchTestConvID,
			followUps:      backend.followUps,
		})
		if m.commandPrompt != nil {
			t.Fatal("watch prompt stole focus while composer had a draft")
		}
	})

	t.Run("disabling polling clears stale footer watch status", func(t *testing.T) {
		backend := &fakeWatchBackend{}
		engine := agent.New(backend, agent.Config{ConversationID: watchTestConvID})
		defer engine.Close()
		m := New(Config{Engine: engine, FollowUps: backend})
		defer m.Detach()
		m.watches.followUps = []assistant.FollowUp{{ID: "fu-1", ConversationID: watchTestConvID, State: assistant.FollowUpActive}}
		m.watches.activeRun = true

		_, gen := m.watches.runsTask.start(context.Background(), watchRequestTimeout)
		m.applyWatchRunsResult(watchRunsResultMsg{
			epoch:          m.conversationEpoch,
			generation:     gen,
			conversationID: watchTestConvID,
			err:            &assistant.APIError{StatusCode: http.StatusNotFound, Detail: "Conversation not found"},
		})
		if label := m.watches.label(base); label != "" {
			t.Fatalf("stale footer label remained after 404 stop: %q", label)
		}
	})

	t.Run("read-only /watches retries pending refresh", func(t *testing.T) {
		backend := &fakeWatchBackend{}
		engine := agent.New(backend, agent.Config{ConversationID: watchTestConvID})
		defer engine.Close()
		m := New(Config{Engine: engine, FollowUps: backend})
		defer m.Detach()
		m.state.ReadOnly = true
		m.watches.pendingRefresh = true
		m.watches.refreshFailures = watchMaxRetries

		_, cmd := m.dispatchCommand("watches", "")
		if cmd == nil || m.watches.refreshFailures != 0 || !m.watches.refreshTask.running() {
			t.Fatalf("read-only /watches did not retry pending refresh: failures=%d running=%v", m.watches.refreshFailures, m.watches.refreshTask.running())
		}
	})

	t.Run("recent baseline terminal run reconciles even if partial block is newer", func(t *testing.T) {
		backend := &fakeWatchBackend{
			messages: []assistant.Message{assistant.AssistantMessage("m1", assistant.TextContent("partial"))},
		}
		backend.messages[0].CreatedAt = base.Add(2 * time.Minute).UnixMilli()
		engine := agent.New(backend, agent.Config{ConversationID: watchTestConvID})
		defer engine.Close()
		loaded, _ := engine.LoadConversation(context.Background(), watchTestConvID)
		_ = engine.InstallConversation(context.Background(), loaded)
		m := New(Config{Engine: engine, FollowUps: backend})
		defer m.Detach()
		m.watches.now = func() time.Time { return base.Add(3 * time.Minute) }

		_, gen := m.watches.runsTask.start(context.Background(), watchRequestTimeout)
		m.applyWatchRunsResult(watchRunsResultMsg{
			epoch:          m.conversationEpoch,
			generation:     gen,
			conversationID: watchTestConvID,
			runs: []assistant.ConversationFollowUpRun{{
				ID:        "run-inflight",
				State:     assistant.FollowUpRunCompleted,
				CreatedAt: base.Add(time.Minute),
			}},
		})
		if !m.watches.refreshTask.running() {
			t.Fatal("expected recent baseline completed run to reconcile history")
		}
	})

	t.Run("new check transition resets refresh retry budget", func(t *testing.T) {
		backend := &fakeWatchBackend{}
		engine := agent.New(backend, agent.Config{ConversationID: watchTestConvID})
		defer engine.Close()
		m := New(Config{Engine: engine, FollowUps: backend})
		defer m.Detach()
		m.watches.hasBaseline = true
		m.watches.seenRuns = map[string]assistant.FollowUpRunState{"r1": assistant.FollowUpRunCompleted}
		m.watches.refreshFailures = watchMaxRetries

		_, gen := m.watches.runsTask.start(context.Background(), watchRequestTimeout)
		m.applyWatchRunsResult(watchRunsResultMsg{
			epoch:          m.conversationEpoch,
			generation:     gen,
			conversationID: watchTestConvID,
			runs: []assistant.ConversationFollowUpRun{
				{ID: "r1", State: assistant.FollowUpRunCompleted},
				{ID: "r2", State: assistant.FollowUpRunCompleted},
			},
		})
		if m.watches.refreshFailures != 0 || !m.watches.refreshTask.running() {
			t.Fatalf("new run transition did not reset retry budget: failures=%d running=%v", m.watches.refreshFailures, m.watches.refreshTask.running())
		}
	})

	t.Run("last open watch disappearing triggers final runs fetch", func(t *testing.T) {
		backend := &fakeWatchBackend{}
		engine := agent.New(backend, agent.Config{ConversationID: watchTestConvID})
		defer engine.Close()
		m := New(Config{Engine: engine, FollowUps: backend})
		defer m.Detach()
		m.watches.followUps = []assistant.FollowUp{{ID: "fu-1", ConversationID: watchTestConvID, State: assistant.FollowUpActive}}

		_, gen := m.watches.listTask.start(context.Background(), watchRequestTimeout)
		m.applyWatchListResult(watchListResultMsg{
			epoch:          m.conversationEpoch,
			generation:     gen,
			conversationID: watchTestConvID,
			followUps:      nil,
		})
		if !m.watches.runsTask.running() {
			t.Fatal("expected immediate final runs fetch when last open watch closed")
		}
	})

	t.Run("baseline terminal run newer than loaded history reconciles without notifying", func(t *testing.T) {
		backend := &fakeWatchBackend{
			messages: []assistant.Message{assistant.AssistantMessage("m1", assistant.TextContent("old"))},
		}
		backend.messages[0].CreatedAt = base.UnixMilli()
		engine := agent.New(backend, agent.Config{ConversationID: watchTestConvID})
		defer engine.Close()
		loaded, _ := engine.LoadConversation(context.Background(), watchTestConvID)
		_ = engine.InstallConversation(context.Background(), loaded)
		m := New(Config{Engine: engine, FollowUps: backend})
		defer m.Detach()
		m.watches.now = func() time.Time { return base }
		m.watches.baselineAt = base
		m.terminal.focused = false

		_, gen := m.watches.runsTask.start(context.Background(), watchRequestTimeout)
		m.applyWatchRunsResult(watchRunsResultMsg{
			epoch:          m.conversationEpoch,
			generation:     gen,
			conversationID: watchTestConvID,
			runs: []assistant.ConversationFollowUpRun{{
				ID:        "run-new",
				State:     assistant.FollowUpRunCompleted,
				CreatedAt: base.Add(time.Minute),
			}},
		})
		if !m.watches.refreshTask.running() {
			t.Fatal("expected silent reconciliation refresh for baseline run newer than history")
		}
		if m.terminal.outcome != "" {
			t.Fatalf("baseline reconciliation set terminal outcome %q", m.terminal.outcome)
		}
	})

	t.Run("short interval window preserved on resume", func(t *testing.T) {
		sched := resumeScheduleFor(assistant.FollowUpSchedule{
			Kind:           assistant.FollowUpScheduleInterval,
			EverySeconds:   300,
			FirstAt:        base,
			EndsAt:         base.Add(2 * time.Minute),
			MaxOccurrences: 12,
		}, base.Add(10*time.Minute))
		if got := sched.EndsAt.Sub(sched.FirstAt); got != 2*time.Minute {
			t.Fatalf("resumed window = %v, want 2m", got)
		}
	})

	t.Run("divider stays ahead of later untimed live prompt", func(t *testing.T) {
		b0 := agent.Block{ID: agent.BlockID{Scope: agent.ScopeMessage, Key: "m0"}, CreatedAt: base.UnixMilli()}
		b1 := agent.Block{ID: agent.BlockID{Scope: agent.ScopeLocal, Key: "2"}, CreatedAt: 0}
		w := watches{
			now:  func() time.Time { return base.Add(2 * time.Minute) },
			runs: []assistant.ConversationFollowUpRun{{ID: "r1", State: assistant.FollowUpRunCompleted, CreatedAt: base.Add(time.Minute)}},
		}
		got := w.runNotices([]agent.Block{b0, b1})[0].After
		if got != b0.ID {
			t.Fatalf("anchor = %+v, want %+v (ahead of untimed live prompt)", got, b0.ID)
		}
	})

	t.Run("unchanged runs poll refreshes divider timestamp across local midnight", func(t *testing.T) {
		now := base.Add(5 * time.Minute)
		run := assistant.ConversationFollowUpRun{ID: "r1", State: assistant.FollowUpRunCompleted, CreatedAt: base}
		backend := &fakeWatchBackend{runs: []assistant.ConversationFollowUpRun{run}}
		engine := agent.New(backend, agent.Config{ConversationID: watchTestConvID})
		defer engine.Close()
		m := New(Config{Engine: engine, FollowUps: backend})
		defer m.Detach()
		m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
		m.watches.now = func() time.Time { return now }

		_, gen1 := m.watches.runsTask.start(context.Background(), watchRequestTimeout)
		m.applyWatchRunsResult(watchRunsResultMsg{
			epoch:          m.conversationEpoch,
			generation:     gen1,
			conversationID: watchTestConvID,
			runs:           []assistant.ConversationFollowUpRun{run},
		})
		wantSame := base.Local().Format("15:04")
		wantNext := base.Local().Format("Jan 2 15:04")
		sameDay := ansi.Strip(m.View().Content)
		if !strings.Contains(sameDay, wantSame) || strings.Contains(sameDay, wantNext) {
			t.Fatalf("same-day view = %q, want %q without date", sameDay, wantSame)
		}

		now = base.Add(24 * time.Hour)
		_, gen2 := m.watches.runsTask.start(context.Background(), watchRequestTimeout)
		m.applyWatchRunsResult(watchRunsResultMsg{
			epoch:          m.conversationEpoch,
			generation:     gen2,
			conversationID: watchTestConvID,
			runs:           []assistant.ConversationFollowUpRun{run},
		})
		nextDay := ansi.Strip(m.View().Content)
		if !strings.Contains(nextDay, wantNext) {
			t.Fatalf("next-day view = %q, want %q after unchanged poll", nextDay, wantNext)
		}
	})

	t.Run("cancel notice reports already-completed state", func(t *testing.T) {
		if got := cancelWatchNotice(assistant.FollowUpCompleted, "check deploy").Text; !strings.Contains(got, "already completed") {
			t.Fatalf("notice = %q, want already completed", got)
		}
	})

	t.Run("watch prompt does not open over conversation picker", func(t *testing.T) {
		backend := &fakeWatchBackend{followUps: []assistant.FollowUp{{ID: "fu-1", ConversationID: watchTestConvID, State: assistant.FollowUpActive}}}
		engine := agent.New(backend, agent.Config{ConversationID: watchTestConvID})
		defer engine.Close()
		m := New(Config{Engine: engine, FollowUps: backend})
		defer m.Detach()
		m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
		m.mode = ModeConversations

		_, gen := m.watches.listTask.start(context.Background(), watchRequestTimeout)
		m.watches.openPromptAfterLoad = true
		m.applyWatchListResult(watchListResultMsg{
			epoch:          m.conversationEpoch,
			generation:     gen,
			conversationID: watchTestConvID,
			followUps:      backend.followUps,
		})
		if m.commandPrompt != nil {
			t.Fatal("watch prompt opened while conversation picker was active")
		}
	})
}

func TestWatchesCommandCancelAndResume(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	activeFU := assistant.FollowUp{
		ID:             "fu-active",
		ConversationID: watchTestConvID,
		Instruction:    "Watch error rate on checkout-api",
		Schedule:       assistant.FollowUpSchedule{Kind: assistant.FollowUpScheduleOnce, At: now.Add(10 * time.Minute)},
		State:          assistant.FollowUpActive,
	}
	pausedFU := assistant.FollowUp{
		ID:             "fu-paused",
		ConversationID: watchTestConvID,
		Instruction:    "Check rollout pods every 5m",
		Schedule: assistant.FollowUpSchedule{
			Kind:           assistant.FollowUpScheduleInterval,
			EverySeconds:   300,
			FirstAt:        now.Add(-20 * time.Minute),
			EndsAt:         now.Add(40 * time.Minute),
			MaxOccurrences: 12,
		},
		State: assistant.FollowUpWaitingForApproval,
	}

	t.Run("empty list posts info notice", func(t *testing.T) {
		backend := &fakeWatchBackend{}
		engine := agent.New(backend, agent.Config{ConversationID: watchTestConvID})
		defer engine.Close()
		m := New(Config{Engine: engine, FollowUps: backend})
		defer m.Detach()
		m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

		_, cmd := m.dispatchCommand("watches", "")
		for _, msg := range flattenMsgs(t, cmd) {
			m.Update(msg)
		}
		if m.commandPrompt != nil {
			t.Fatal("prompt opened for empty watch list")
		}
		if got := latestNotice(m).Text; !strings.Contains(got, "No active watches") {
			t.Fatalf("notice = %q, want No active watches", got)
		}
	})

	t.Run("cancel selected watch via /followups alias", func(t *testing.T) {
		backend := &fakeWatchBackend{followUps: []assistant.FollowUp{activeFU}}
		engine := agent.New(backend, agent.Config{ConversationID: watchTestConvID})
		defer engine.Close()
		m := New(Config{Engine: engine, FollowUps: backend})
		defer m.Detach()
		m.watches.now = func() time.Time { return now }
		m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

		_, cmd := m.dispatchCommand("followups", "")
		for _, msg := range flattenMsgs(t, cmd) {
			m.Update(msg)
		}
		if m.commandPrompt == nil {
			t.Fatal("expected watch prompt to open")
		}
		if view := ansi.Strip(m.View().Content); !strings.Contains(view, "Scheduled watches") || !strings.Contains(view, "Watch error rate on checkout-api") {
			t.Fatalf("prompt view missing watch details:\n%s", view)
		}

		// Press 'c' to arm confirmation, then 'enter' to confirm cancellation.
		_, armCmd := m.Update(tea.KeyPressMsg{Code: 'c', Text: "c"})
		if m.commandPrompt == nil || armCmd != nil {
			t.Fatal("first 'c' should arm confirmation without closing prompt")
		}
		if view := ansi.Strip(m.View().Content); !strings.Contains(view, "Cancel this watch?") {
			t.Fatalf("missing cancel confirmation hint:\n%s", view)
		}
		_, cancelCmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		if m.commandPrompt != nil {
			t.Fatal("prompt did not close after confirming cancel")
		}
		for _, msg := range flattenMsgs(t, cancelCmd) {
			m.Update(msg)
		}
		if len(backend.cancelled) != 1 || backend.cancelled[0] != "fu-active" {
			t.Fatalf("cancelled = %v, want [fu-active]", backend.cancelled)
		}
		if len(m.watches.followUps) != 0 {
			t.Fatalf("remaining followUps = %+v, want empty", m.watches.followUps)
		}
		if got := latestNotice(m).Text; !strings.Contains(got, "Cancelled watch") {
			t.Fatalf("notice = %q, want Cancelled watch", got)
		}
	})

	t.Run("resume paused watch preserves interval cadence", func(t *testing.T) {
		backend := &fakeWatchBackend{followUps: []assistant.FollowUp{pausedFU}}
		engine := agent.New(backend, agent.Config{ConversationID: watchTestConvID})
		defer engine.Close()
		m := New(Config{Engine: engine, FollowUps: backend})
		defer m.Detach()
		m.watches.now = func() time.Time { return now }
		m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})

		_, cmd := m.dispatchCommand("watches", "")
		for _, msg := range flattenMsgs(t, cmd) {
			m.Update(msg)
		}
		if m.commandPrompt == nil {
			t.Fatal("expected watch prompt to open")
		}

		// Press 'r' to resume the paused watch.
		_, resumeCmd := m.Update(tea.KeyPressMsg{Code: 'r', Text: "r"})
		for _, msg := range flattenMsgs(t, resumeCmd) {
			m.Update(msg)
		}
		if len(backend.resumedIDs) != 1 || backend.resumedIDs[0] != "fu-paused" {
			t.Fatalf("resumedIDs = %v, want [fu-paused]", backend.resumedIDs)
		}
		sched := backend.resumed[0]
		if sched.Kind != assistant.FollowUpScheduleInterval || sched.EverySeconds != 300 || sched.MaxOccurrences != 12 {
			t.Fatalf("resumed schedule = %+v, want 300s interval with 12 max occurrences", sched)
		}
		if !sched.FirstAt.After(now) || sched.FirstAt.Nanosecond() != 0 || sched.EndsAt.Sub(sched.FirstAt) != time.Hour {
			t.Fatalf("resumed schedule bounds invalid: first=%v ends=%v", sched.FirstAt, sched.EndsAt)
		}
		if got := latestNotice(m).Text; !strings.Contains(got, "Resumed future checks") {
			t.Fatalf("notice = %q, want Resumed future checks", got)
		}
	})
}
