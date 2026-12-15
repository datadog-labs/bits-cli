package tui

import (
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tui/chat"
)

func animToolBlock(status agent.ToolStatus) agent.Block {
	return agent.Block{
		ID:   agent.BlockID{Scope: agent.ScopeTool, Key: "call-1"},
		Kind: assistant.KindToolResult,
		Tool: &agent.ToolBlock{Name: "search_logs", Status: status},
	}
}

func animModel(t *testing.T, status agent.ToolStatus) *Model {
	return animModelWithBlock(t, animToolBlock(status))
}

func animModelWithBlock(t *testing.T, block agent.Block) *Model {
	m := newBareModel(t)
	m.mode = ModeChat
	m.state.Blocks = []agent.Block{block}
	m.op = operation{kind: opTurn, run: 1}
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m.syncTranscript()
	m.editor.Focus()
	return m
}

func TestAnimationArmsWhileActivityInFlight(t *testing.T) {
	blocks := []agent.Block{
		animToolBlock(agent.ToolRunning),
		{ID: agent.BlockID{Scope: agent.ScopeMessage, Key: "thinking", Kind: assistant.KindReasoning}, Kind: assistant.KindReasoning, Thinking: &assistant.ThinkingPayload{Content: "plan"}},
	}
	for _, block := range blocks {
		m := animModelWithBlock(t, block)
		if cmd := m.syncAnimations(); cmd == nil {
			t.Fatal("syncAnimations() returned no command; the clock was never armed")
		}
		if !m.animClock.armed {
			t.Error("model should report the animation as armed")
		}
	}
}

func TestAnimationClockUsesThirtyFPSRepaintCadence(t *testing.T) {
	if animationInterval < 30*time.Millisecond || animationInterval > 35*time.Millisecond {
		t.Fatalf("animationInterval = %s, want approximately 30 FPS", animationInterval)
	}
}

func TestAnimationRepaintCadenceFollowsActiveVisuals(t *testing.T) {
	m := animModel(t, agent.ToolRunning)
	m.syncAnimations()
	if got := m.animationRepaintInterval(); got != activityAnimInterval {
		t.Fatalf("tool-only repaint interval = %s, want %s", got, activityAnimInterval)
	}

	m.chatPhase = chat.PhaseWaiting
	m.syncAnimations()
	if got := m.animationRepaintInterval(); got != animationInterval {
		t.Fatalf("sweep repaint interval = %s, want %s", got, animationInterval)
	}
}

func TestAnimationClockArmsOnceForBothAnimations(t *testing.T) {
	m := animModel(t, agent.ToolRunning)
	m.chatPhase = chat.PhaseWaiting
	start := time.Unix(100, 0)

	if cmd := m.syncAnimationsAt(start); cmd == nil {
		t.Fatal("first sync did not arm the shared clock")
	}
	if !m.animClock.armed || !m.animActivity.active || !m.animBorderSweep.active {
		t.Fatalf("armed=%v tool=%v sweep=%v, want all true", m.animClock.armed, m.animActivity.active, m.animBorderSweep.active)
	}
	if cmd := m.syncAnimationsAt(start); cmd != nil {
		t.Fatal("second sync started a parallel clock chain")
	}
}

func TestAnimationClockDerivesIndependentLogicalFrames(t *testing.T) {
	m := animModel(t, agent.ToolRunning)
	m.chatPhase = chat.PhaseWaiting
	start := time.Unix(100, 0)
	m.syncAnimationsAt(start)

	cmd := m.advanceAnimations(animationTickMsg{
		generation: m.animClock.generation,
		at:         start.Add(100 * time.Millisecond),
	})
	if cmd == nil {
		t.Fatal("live clock tick did not re-arm")
	}
	if m.animActivity.frame != 2 {
		t.Errorf("tool frame = %d, want 2 at 100ms", m.animActivity.frame)
	}
	if m.animBorderSweep.frame != 5 {
		t.Errorf("sweep frame = %d, want 5 at 100ms", m.animBorderSweep.frame)
	}
}

func TestStaleAnimationClockTickIsDropped(t *testing.T) {
	m := animModel(t, agent.ToolRunning)
	start := time.Unix(100, 0)
	m.syncAnimationsAt(start)
	live := m.animClock.generation

	if cmd := m.advanceAnimations(animationTickMsg{generation: live - 1, at: start.Add(time.Second)}); cmd != nil {
		t.Fatal("stale tick re-armed its clock chain")
	}
	if m.animActivity.frame != 0 {
		t.Fatalf("stale tick advanced tool frame to %d", m.animActivity.frame)
	}
}

func TestAnimationClockDisarmsAfterClosedTurnWithStaleTool(t *testing.T) {
	m := animModel(t, agent.ToolRunning)
	start := time.Unix(100, 0)
	m.syncAnimationsAt(start)
	m.advanceAnimations(animationTickMsg{generation: m.animClock.generation, at: start.Add(100 * time.Millisecond)})
	staleGeneration := m.animClock.generation

	m.op = operation{}
	if cmd := m.syncAnimationsAt(start.Add(time.Second)); cmd != nil {
		t.Fatal("disarming unexpectedly returned a command")
	}
	if m.animClock.armed || m.animActivity.active {
		t.Fatal("closed turn left the animation clock armed")
	}
	if m.animActivity.frame != 0 {
		t.Fatalf("tool frame = %d after disarm, want 0", m.animActivity.frame)
	}
	if m.animClock.generation == staleGeneration {
		t.Fatal("disarming did not invalidate the live tick chain")
	}
	if m.state.Blocks[0].Tool.Status != agent.ToolRunning {
		t.Fatal("test setup: the tool should still be marked running")
	}
	if m.list.HasAnimated() {
		t.Fatal("a stale running tool must not animate once the turn closed")
	}
}

func TestTerminalEventDisarmsDespiteStaleRunningBlock(t *testing.T) {
	m := animModel(t, agent.ToolRunning)
	m.syncAnimations()
	if !m.animClock.armed {
		t.Fatal("test setup did not arm the clock")
	}

	m.Update(engineEventMsg{ev: agent.Event{Kind: agent.EventDone, Run: m.op.run}})
	if m.animClock.armed || m.animActivity.active || m.animBorderSweep.active {
		t.Fatal("the terminal event left animations active")
	}
	if m.state.Blocks[0].Tool.Status != agent.ToolRunning {
		t.Fatal("test setup: the tool should still be marked running")
	}
	if m.list.HasAnimated() {
		t.Fatal("a stale running block must not animate once the turn closed")
	}
}

func TestPendingNewClearsStaleRunningBlockAndDisarms(t *testing.T) {
	m := New(Config{Engine: agent.New(&immediateConversationBackend{}, agent.Config{ConversationID: "old"})})
	m.mode = ModeChat
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m.state.Blocks = []agent.Block{animToolBlock(agent.ToolRunning)}
	m.syncTranscript()
	m.op = operation{kind: opTurn, run: 1}
	m.op.then = thenNewConversation
	m.syncAnimations()

	m.Update(engineEventMsg{ev: agent.Event{Kind: agent.EventDone, Run: m.op.run}})
	settleResume(m)
	if m.animClock.armed || m.animActivity.active || m.animBorderSweep.active {
		t.Fatal("pending /new left animations active")
	}
	if m.list.HasAnimated() || len(m.state.Blocks) != 0 {
		t.Fatal("pending /new did not clear stale running transcript")
	}
}

func TestIdleNewAfterClosedStaleTurnRemainsDisarmed(t *testing.T) {
	m := New(Config{Engine: agent.New(&immediateConversationBackend{}, agent.Config{ConversationID: "old"})})
	m.mode = ModeChat
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m.state.Blocks = []agent.Block{animToolBlock(agent.ToolRunning)}
	m.syncTranscript()
	m.op = operation{kind: opTurn, run: 1}
	m.syncAnimations()
	m.Update(engineEventMsg{ev: agent.Event{Kind: agent.EventDone, Run: m.op.run}})

	m.dispatchCommand("new", "")
	// dispatchCommand is normally reached from Update; run the centralized
	// reconciliation that Update performs after dispatch.
	m.Update(struct{}{})
	settleResume(m)
	if m.animClock.armed || m.list.HasAnimated() {
		t.Fatal("idle /new re-armed animation from stale transcript state")
	}
}

func TestConversationSwitchSettlesPersistedRunningBlockAndStaysDisarmed(t *testing.T) {
	backend := newResumeBackend()
	m := New(Config{Engine: agent.New(backend, agent.Config{ConversationID: "old"})})
	m.mode = ModeChat
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m.state.Blocks = []agent.Block{animToolBlock(agent.ToolRunning)}
	m.syncTranscript()
	m.op = operation{kind: opTurn, run: 1}
	m.syncAnimations()
	m.Update(engineEventMsg{ev: agent.Event{Kind: agent.EventDone, Run: m.op.run}})

	m.dispatchCommand("resume", "")
	if m.mode != ModeConversations {
		t.Fatal("test setup did not open conversation picker")
	}
	backend.histories <- resumeHistoryReply{response: history(assistant.AssistantMessage("tool", assistant.Content{
		Type: assistant.ContentToolCallStarted,
		Tool: &assistant.ToolPayload{ToolCallID: "tool", ToolName: "server_tool", Status: "running"},
	}))}
	_, _ = m.Update(runResumeCmd(t, m.startConversationSwitch(resumeConversationID)))
	m.Update(struct{}{})

	if m.animClock.armed || m.animActivity.active {
		t.Fatal("persisted running block armed clock without a live turn")
	}
	if tool := findToolBlock(m.state.Blocks, "server_tool"); tool == nil || tool.Status != agent.ToolCancelled {
		t.Fatalf("restored tool = %+v, want cancelled", tool)
	}
}

func TestAnimationClockStaysIdleWithoutVisibleRunningWork(t *testing.T) {
	for _, test := range []struct {
		name   string
		status agent.ToolStatus
	}{
		{"awaiting approval", agent.ToolAwaitingApproval},
		{"success", agent.ToolSuccess},
		{"error", agent.ToolError},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := animModel(t, test.status)
			if cmd := m.syncAnimations(); cmd != nil || m.animClock.armed {
				t.Fatal("clock armed without running work")
			}
		})
	}
	t.Run("remote running tool outside a run", func(t *testing.T) {
		m := animModel(t, agent.ToolRunning)
		m.op = operation{}
		m.syncTranscript()
		if cmd := m.syncAnimations(); cmd != nil || m.animClock.armed {
			t.Fatal("clock armed without running work")
		}
	})
}

func TestAnimationClockStopsWhileChatIsHiddenAndRestarts(t *testing.T) {
	m := animModel(t, agent.ToolRunning)
	m.syncAnimations()
	if !m.animClock.armed {
		t.Fatal("clock did not start for visible running tool")
	}

	m.setMode(ModeStatus)
	m.Update(struct{}{})
	if m.animClock.armed || m.animActivity.active {
		t.Fatal("hidden status view kept the animation clock running")
	}

	m.setMode(ModeChat)
	m.Update(struct{}{})
	if !m.animClock.armed || !m.animActivity.active {
		t.Fatal("returning to chat did not restart tool animation")
	}
}

func TestAnimationClockStopsWhileChatIsTooSmallAndRestarts(t *testing.T) {
	m := animModel(t, agent.ToolRunning)
	m.syncAnimations()

	m.Update(tea.WindowSizeMsg{Width: minimumChatWidth - 1, Height: minimumChatHeight})
	if m.animClock.armed {
		t.Fatal("too-small chat kept the animation clock running")
	}

	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	if !m.animClock.armed {
		t.Fatal("resizing back did not restart the animation clock")
	}
}

func TestColorProfileDoesNotDisableToolMotion(t *testing.T) {
	for _, profile := range []colorprofile.Profile{colorprofile.ASCII, colorprofile.ANSI, colorprofile.ANSI256, colorprofile.TrueColor} {
		t.Run(profile.String(), func(t *testing.T) {
			m := animModel(t, agent.ToolRunning)
			m.Update(tea.ColorProfileMsg{Profile: profile})
			if !m.animActivity.active {
				t.Fatal("color profile disabled compact tool motion")
			}
		})
	}
}

func TestAnimationFrameReachesTheList(t *testing.T) {
	m := animModel(t, agent.ToolRunning)
	start := time.Unix(100, 0)
	m.syncAnimationsAt(start)
	first := m.list.Render()
	m.advanceAnimations(animationTickMsg{generation: m.animClock.generation, at: start.Add(250 * time.Millisecond)})
	if m.list.Render() == first {
		t.Fatal("advancing the logical tool frame did not change the transcript")
	}
}

func TestPickerLoadingUsesSharedClockAndStopsOnClose(t *testing.T) {
	m := New(Config{Engine: agent.New(newResumeBackend(), agent.Config{})})
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	settleResume(m)
	m.openConversationPicker()
	if cmd := m.syncAnimations(); cmd == nil || !m.animClock.armed || m.animBorderSweep.active {
		t.Fatal("picker did not start just the shared activity clock")
	}
	generation := m.animClock.generation
	m.advanceAnimations(animationTickMsg{generation: generation, at: time.Now().Add(time.Second)})
	m.closeConversationPicker()
	m.syncAnimations()
	if m.animClock.armed || m.advanceAnimations(animationTickMsg{generation: generation, at: time.Now()}) != nil {
		t.Fatal("closed picker kept its clock alive")
	}
	m.applyStyles(m.terminal.styles.WithoutMotion())
	m.openConversationPicker()
	t.Cleanup(func() { m.closeConversationPicker() })
	if cmd := m.syncAnimations(); cmd != nil || m.animClock.armed {
		t.Fatal("reduced-motion picker started an animation")
	}
}

func TestQueuePulseSharesActivityClockWithoutTools(t *testing.T) {
	m := newBareModel(t)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m.op = operation{kind: opTurn, run: 1}
	m.chatPhase = chat.PhaseWaiting
	start := time.Unix(100, 0)
	m.syncAnimationsAt(start)
	m.state.Queued = []agent.QueuedPrompt{{ID: 1, Message: "later"}}
	m.syncQueue()
	if cmd := m.syncAnimationsAt(start); cmd != nil {
		t.Fatal("queue started a second repaint chain")
	}
	m.advanceAnimations(animationTickMsg{generation: m.animClock.generation, at: start.Add(100 * time.Millisecond)})
	if !m.animActivity.active || !strings.Contains(m.editor.QueueView(11), m.terminal.styles.Input.Pending.Frame(2)) {
		t.Fatal("queue did not pulse on the tool activity's frame and cadence")
	}
	// Waiting on an approval stills the sweep, not the pending prompt.
	m.syncApprovals([]agent.Block{awaitingCall("a")})
	m.syncAnimationsAt(start.Add(100 * time.Millisecond))
	if m.animBorderSweep.active || !m.animActivity.active {
		t.Fatal("an approval stopped the queue pulse or kept the sweep")
	}
	m.syncApprovals(nil)
	m.state.Queued = nil
	m.syncQueue()
	m.syncAnimationsAt(start.Add(100 * time.Millisecond))
	if m.animActivity.active || !m.animBorderSweep.active {
		t.Fatal("empty queue did not release its activity timeline")
	}
}
