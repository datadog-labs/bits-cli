package tui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"net/http"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tools/spec"
	"github.com/datadog-labs/bits-cli/internal/tui/chat"
	"github.com/datadog-labs/bits-cli/internal/tui/components"
	"github.com/datadog-labs/bits-cli/internal/tui/escape"
	"github.com/datadog-labs/bits-cli/internal/tui/styles"
)

const (
	watchRunsPollInterval     = 10 * time.Second
	watchListPollInterval     = 30 * time.Second
	watchIdlePollInterval     = 2 * time.Minute
	watchRequestTimeout       = 15 * time.Second
	watchMaxRetries           = 3
	watchRefreshRetryBase     = time.Minute
	watchRefreshRetryMax      = 5 * time.Minute
	watchRecentBaselineWindow = 20 * time.Minute
)

// FollowUpsClient reads and manages backend scheduled Follow Ups for the TUI.
type FollowUpsClient interface {
	ListFollowUps(ctx context.Context, conversationID string) ([]assistant.FollowUp, error)
	ListConversationFollowUpRuns(ctx context.Context, conversationID string, sharedView bool) ([]assistant.ConversationFollowUpRun, error)
	CancelFollowUp(ctx context.Context, followUpID string) (assistant.FollowUp, error)
	ResumeFollowUp(ctx context.Context, followUpID string, schedule assistant.FollowUpSchedule) (assistant.FollowUp, error)
}

// watches tracks backend scheduled Follow Ups and their runs for the active
// conversation, polling open Follow Ups every 30s and runs every 10s while
// watches are open or a check is in flight.
type watches struct {
	client FollowUpsClient
	now    func() time.Time
	// disabled suppresses further polling after an org-level 404 (feature flag off).
	disabled bool
	// conversationStopped stops polling for the active conversation only (e.g.
	// revoked shared conversation returning 404 Conversation not found).
	conversationStopped bool

	followUps             []assistant.FollowUp
	runs                  []assistant.ConversationFollowUpRun
	runMeta               []watchRunNoticeMeta
	runMetaYear           int
	runMetaDay            int
	activeRun             bool
	hasBaseline           bool
	baselineAt            time.Time
	seenRuns              map[string]assistant.FollowUpRunState
	runAnchors            map[string]agent.BlockID
	pendingRefresh        bool
	refreshStale          bool
	refreshFailures       int
	nextRefreshRetryAt    time.Time
	lastApprovalRefreshAt time.Time
	// approvalGate is the browser approval gate the transcript last awaited
	// before a refresh. The server's result for the approved call takes over
	// the gate's block under the same call id, so the gate is remembered to
	// keep refreshing until its answer lands.
	// NOTE: a conversation opened after that result replaced the gate has no
	// gate to remember; its answer shows on the next run change or reopen.
	approvalGate agent.BlockID

	listTask    task
	runsTask    task
	refreshTask task
	actionTask  task

	runsTickGen         uint64
	runsTickInterval    time.Duration
	runsTickScheduled   bool
	listTickGen         uint64
	listTickInterval    time.Duration
	listTickScheduled   bool
	openPromptAfterLoad bool
}

type watchListResultMsg struct {
	epoch          uint64
	generation     uint64
	conversationID string
	followUps      []assistant.FollowUp
	err            error
}

type watchRunsResultMsg struct {
	epoch          uint64
	generation     uint64
	conversationID string
	runs           []assistant.ConversationFollowUpRun
	err            error
}

type watchRefreshResultMsg struct {
	epoch        uint64
	generation   uint64
	opGen        uint64
	ctx          context.Context
	conversation *agent.Conversation
	err          error
}

type watchListTickMsg struct {
	epoch   uint64
	pollGen uint64
}

type watchRunsTickMsg struct {
	epoch   uint64
	pollGen uint64
}

type watchActionKind uint8

const (
	watchActionNone watchActionKind = iota
	watchActionCancel
	watchActionResume
	watchActionOpenWeb
)

type watchPromptAction struct {
	kind     watchActionKind
	followUp assistant.FollowUp
}

type watchActionResultMsg struct {
	epoch      uint64
	generation uint64
	kind       watchActionKind
	followUp   assistant.FollowUp
	updated    assistant.FollowUp
	err        error
}

type watchOutcome uint8

const (
	watchOutcomeNone watchOutcome = iota
	watchOutcomeCompleted
	watchOutcomeFailed
	watchOutcomeAttention
)

func (w *watches) clock() time.Time {
	if w.now != nil {
		return w.now()
	}
	return time.Now()
}

// stop cancels in-flight watch requests and invalidates scheduled poll ticks.
func (w *watches) stop() {
	w.listTask.stop()
	w.runsTask.stop()
	w.refreshTask.stop()
	w.actionTask.stop()
	w.runsTickGen++
	w.runsTickInterval = 0
	w.runsTickScheduled = false
	w.listTickGen++
	w.listTickInterval = 0
	w.listTickScheduled = false
}

// reset clears conversation-scoped watch state when entering another conversation.
func (w *watches) reset() {
	w.stop()
	w.conversationStopped = false
	w.followUps = nil
	w.runs = nil
	w.runMeta = nil
	w.runMetaYear = 0
	w.runMetaDay = 0
	w.activeRun = false
	w.hasBaseline = false
	w.baselineAt = time.Time{}
	w.seenRuns = nil
	w.runAnchors = nil
	w.pendingRefresh = false
	w.refreshStale = false
	w.refreshFailures = 0
	w.nextRefreshRetryAt = time.Time{}
	w.lastApprovalRefreshAt = time.Time{}
	w.approvalGate = agent.BlockID{}
	w.openPromptAfterLoad = false
}

func (w *watches) shouldPollList(readOnly bool) bool {
	return w.client != nil && !w.disabled && !w.conversationStopped && !readOnly
}

func (w *watches) shouldPollRuns() bool {
	return w.client != nil && !w.disabled && !w.conversationStopped
}

func (w *watches) hasActiveRun() bool {
	return w.activeRun
}

// watchErrorScope classifies permanent backend unavailability errors returned
// by the Follow Ups endpoints:
//   - 404 "Follow Ups are not enabled" or 503 "Follow Ups storage is not configured"
//     mean the feature is unavailable org/deployment-wide.
//   - Other 404s (such as "Conversation not found") apply only to the current
//     conversation.
func classifyWatchError(err error) (orgDisabled, conversationMissing bool) {
	var apiErr *assistant.APIError
	if !errors.As(err, &apiErr) {
		return false, false
	}
	detail := strings.ToLower(apiErr.Detail)
	switch apiErr.StatusCode {
	case http.StatusNotFound:
		if strings.Contains(detail, "not enabled") {
			return true, false
		}
		return false, true
	case http.StatusServiceUnavailable:
		if strings.Contains(detail, "not configured") {
			return true, false
		}
	}
	return false, false
}

// syncWatches fetches the active conversation's Follow Ups and runs once.
// If any open watches or active runs are found, polling starts automatically.
func (m *Model) syncWatches() tea.Cmd {
	if m.watches.client == nil || m.watches.disabled || m.watches.conversationStopped || !agent.ValidConversationID(m.state.ConversationID) {
		return nil
	}
	if !m.watches.hasBaseline && m.watches.baselineAt.IsZero() {
		m.watches.baselineAt = m.watches.clock()
	}
	var cmds []tea.Cmd
	if !m.state.ReadOnly {
		cmds = append(cmds, m.fetchWatchList())
	}
	cmds = append(cmds, m.fetchWatchRuns())
	return tea.Batch(cmds...)
}

func (m *Model) fetchWatchList() tea.Cmd {
	if m.watches.client == nil || m.watches.disabled || m.watches.conversationStopped || m.state.ReadOnly || !agent.ValidConversationID(m.state.ConversationID) {
		return nil
	}
	ctx, generation := m.watches.listTask.start(context.Background(), watchRequestTimeout)
	client := m.watches.client
	epoch := m.conversationEpoch
	conversationID := m.state.ConversationID
	return func() tea.Msg {
		items, err := client.ListFollowUps(ctx, conversationID)
		return watchListResultMsg{
			epoch:          epoch,
			generation:     generation,
			conversationID: conversationID,
			followUps:      items,
			err:            err,
		}
	}
}

func (m *Model) watchRunsSharedView() bool {
	return m.state.ReadOnly || m.state.OwnerUnknown
}

func (m *Model) fetchWatchRuns() tea.Cmd {
	if m.watches.client == nil || m.watches.disabled || m.watches.conversationStopped || !agent.ValidConversationID(m.state.ConversationID) {
		return nil
	}
	ctx, generation := m.watches.runsTask.start(context.Background(), watchRequestTimeout)
	client := m.watches.client
	epoch := m.conversationEpoch
	conversationID := m.state.ConversationID
	sharedView := m.watchRunsSharedView()
	return func() tea.Msg {
		runs, err := client.ListConversationFollowUpRuns(ctx, conversationID, sharedView)
		return watchRunsResultMsg{
			epoch:          epoch,
			generation:     generation,
			conversationID: conversationID,
			runs:           runs,
			err:            err,
		}
	}
}

func (m *Model) scheduleWatchPolls() tea.Cmd {
	if !agent.ValidConversationID(m.state.ConversationID) {
		return nil
	}
	var cmds []tea.Cmd
	epoch := m.conversationEpoch
	active := len(m.watches.followUps) > 0 || m.watches.hasActiveRun() || m.watches.needsApprovalRefresh(m.state)
	if m.watches.shouldPollRuns() && !m.watches.runsTask.running() {
		interval := watchIdlePollInterval
		if active || (m.watches.pendingRefresh && m.watches.refreshFailures < watchMaxRetries) {
			interval = watchRunsPollInterval
		}
		if !m.watches.runsTickScheduled || interval < m.watches.runsTickInterval {
			m.watches.runsTickGen++
			m.watches.runsTickInterval = interval
			m.watches.runsTickScheduled = true
			tickGen := m.watches.runsTickGen
			cmds = append(cmds, tea.Tick(interval, func(time.Time) tea.Msg {
				return watchRunsTickMsg{epoch: epoch, pollGen: tickGen}
			}))
		}
	}
	// Keep a slow open-watch poll when idle (2m) and faster (30s) while watches
	// are active, leaving headroom on the org-wide non-LLM rate limit.
	if m.watches.shouldPollList(m.state.ReadOnly) && !m.watches.listTask.running() {
		interval := watchIdlePollInterval
		if active {
			interval = watchListPollInterval
		}
		if !m.watches.listTickScheduled || interval < m.watches.listTickInterval {
			m.watches.listTickGen++
			m.watches.listTickInterval = interval
			m.watches.listTickScheduled = true
			tickGen := m.watches.listTickGen
			cmds = append(cmds, tea.Tick(interval, func(time.Time) tea.Msg {
				return watchListTickMsg{epoch: epoch, pollGen: tickGen}
			}))
		}
	}
	return tea.Batch(cmds...)
}

func (m *Model) applyWatchListTick(msg watchListTickMsg) tea.Cmd {
	if msg.epoch != m.conversationEpoch || msg.pollGen != m.watches.listTickGen {
		return nil
	}
	m.watches.listTickScheduled = false
	m.watches.listTickInterval = 0
	if !m.watches.shouldPollList(m.state.ReadOnly) {
		return nil
	}
	return m.fetchWatchList()
}

func (m *Model) applyWatchRunsTick(msg watchRunsTickMsg) tea.Cmd {
	if msg.epoch != m.conversationEpoch || msg.pollGen != m.watches.runsTickGen {
		return nil
	}
	m.watches.runsTickScheduled = false
	m.watches.runsTickInterval = 0
	if !m.watches.shouldPollRuns() {
		return nil
	}
	now := m.watches.clock()
	var cmds []tea.Cmd
	if m.watches.pendingRefresh && !m.op.busy() && m.watches.refreshDue(now) {
		cmds = append(cmds, m.flushWatchRefresh())
	} else if m.watches.needsApprovalRefresh(m.state) && !m.op.busy() && m.watches.refreshDue(now) &&
		(m.watches.lastApprovalRefreshAt.IsZero() || now.Sub(m.watches.lastApprovalRefreshAt) >= watchListPollInterval) {
		// Approving a watch check in the browser can persist the approval and
		// reply without changing the run's requires_action state, so refresh
		// periodically on the runs poll (which covers both owned and shared
		// conversations) until the check's reply lands.
		m.watches.lastApprovalRefreshAt = now
		cmds = append(cmds, m.requestWatchRefresh())
	}
	cmds = append(cmds, m.fetchWatchRuns())
	return tea.Batch(cmds...)
}

func (w *watches) refreshDue(now time.Time) bool {
	if w.refreshFailures < watchMaxRetries {
		return true
	}
	return w.nextRefreshRetryAt.IsZero() || !now.Before(w.nextRefreshRetryAt)
}

// needsApprovalRefresh reports whether state's transcript tail still awaits
// the answer to a browser approval gate, so history must be reloaded until it
// lands.
func (w *watches) needsApprovalRefresh(state agent.State) bool {
	_, ok := awaitedApprovalGate(state, w.approvalGate)
	return ok
}

// awaitedApprovalGate returns the server approval_request gate whose answer
// state's transcript tail still awaits: a gate awaiting approval in the
// browser or approved there, or the remembered gate once the server's result
// for the approved call has taken over its block under the same call id. The
// scan stops at a completed answer or at a prompt the backend accepted.
func awaitedApprovalGate(state agent.State, remembered agent.BlockID) (agent.BlockID, bool) {
	for _, b := range slices.Backward(state.Blocks) {
		if b.Role == assistant.RoleUser && b.Kind == assistant.KindText && !slices.Contains(state.Unsent, b.ID) {
			return agent.BlockID{}, false
		}
		if _, ok := b.Answer(); ok && b.Complete {
			return agent.BlockID{}, false
		}
		if b.Tool == nil {
			continue
		}
		if b.Tool.Name == spec.ApprovalRequest {
			return b.ID, !b.Tool.Status.IsTerminal() || b.Tool.Status == agent.ToolSuccess
		}
		if b.ID == remembered {
			return b.ID, true
		}
	}
	return agent.BlockID{}, false
}

func (m *Model) applyWatchListResult(msg watchListResultMsg) tea.Cmd {
	if msg.epoch != m.conversationEpoch || msg.generation != m.watches.listTask.gen {
		return nil
	}
	m.watches.listTask.done()
	openPrompt := m.watches.openPromptAfterLoad
	m.watches.openPromptAfterLoad = false
	if msg.err != nil {
		orgDisabled, convMissing := classifyWatchError(msg.err)
		if orgDisabled {
			m.watches.disabled = true
			m.watches.followUps = nil
			m.watches.activeRun = false
			m.watches.stop()
			if openPrompt {
				return m.postNotice(notice(chat.NoticeWarn, nil, "Scheduled watches are not enabled for your organization."))
			}
			return nil
		}
		if convMissing {
			m.watches.conversationStopped = true
			m.watches.followUps = nil
			m.watches.activeRun = false
			m.watches.stop()
			if openPrompt {
				return m.postNotice(m.errorNotice("could not load watches", msg.err))
			}
			return nil
		}
		if openPrompt {
			return tea.Batch(m.postNotice(m.errorNotice("could not load watches", msg.err)), m.scheduleWatchPolls())
		}
		return m.scheduleWatchPolls()
	}
	hadOpen := len(m.watches.followUps) > 0
	open := make([]assistant.FollowUp, 0, len(msg.followUps))
	for _, fu := range msg.followUps {
		if fu.ConversationID == msg.conversationID && fu.State.IsOpen() {
			open = append(open, fu)
		}
	}
	m.watches.followUps = open
	var cmds []tea.Cmd
	if openPrompt {
		cmds = append(cmds, m.presentWatchesPrompt())
	}
	// If the last open watch just closed (e.g. a one-shot completed between run
	// polls), make one immediate runs read so we never miss its final output.
	if hadOpen && len(open) == 0 {
		cmds = append(cmds, m.fetchWatchRuns())
	}
	cmds = append(cmds, m.scheduleWatchPolls())
	return tea.Batch(cmds...)
}

func (m *Model) applyWatchRunsResult(msg watchRunsResultMsg) tea.Cmd {
	if msg.epoch != m.conversationEpoch || msg.generation != m.watches.runsTask.gen {
		return nil
	}
	m.watches.runsTask.done()
	if msg.err != nil {
		orgDisabled, convMissing := classifyWatchError(msg.err)
		if orgDisabled || convMissing {
			openPrompt := m.watches.openPromptAfterLoad
			m.watches.openPromptAfterLoad = false
			if orgDisabled {
				m.watches.disabled = true
			} else {
				m.watches.conversationStopped = true
			}
			m.watches.followUps = nil
			m.watches.activeRun = false
			m.watches.stop()
			if openPrompt && orgDisabled {
				return m.postNotice(notice(chat.NoticeWarn, nil, "Scheduled watches are not enabled for your organization."))
			}
			if openPrompt {
				return m.postNotice(m.errorNotice("could not load watches", msg.err))
			}
			return nil
		}
		return m.scheduleWatchPolls()
	}

	m.watches.activeRun = hasActiveWatchRun(msg.runs)
	if len(m.watches.runs) == 0 && len(msg.runs) == 0 {
		m.watches.hasBaseline = true
		return m.scheduleWatchPolls()
	}
	runs := mergeWatchRuns(m.watches.runs, msg.runs)
	m.watches.recordRunAnchors(runs, m.state.Blocks)

	if !m.watches.hasBaseline {
		m.watches.hasBaseline = true
		m.watches.seenRuns = make(map[string]assistant.FollowUpRunState, len(runs))
		baselineAt := m.watches.baselineAt
		if baselineAt.IsZero() {
			baselineAt = m.watches.clock()
		}
		reconcile := false
		for _, run := range runs {
			m.watches.seenRuns[run.ID] = run.State
			if !watchRunNeedsRefresh(run.State) {
				continue
			}
			// Reconcile silently if a run was created near or after the moment
			// this conversation's transcript was installed.
			// NOTE: runs expose only created_at, so a run is assumed to finish
			// within watchRecentBaselineWindow of being created.
			if !run.CreatedAt.IsZero() && baselineAt.Sub(run.CreatedAt) <= watchRecentBaselineWindow {
				reconcile = true
			}
		}
		m.watches.runs = runs
		m.watches.runMeta = nil
		m.syncTranscript()
		if reconcile {
			m.watches.refreshFailures = 0
			return tea.Batch(m.requestWatchRefresh(), m.scheduleWatchPolls())
		}
		return m.scheduleWatchPolls()
	}

	outcome := watchOutcomeNone
	needsRefresh := false
	for _, run := range runs {
		prev, seen := m.watches.seenRuns[run.ID]
		if !seen || prev != run.State {
			if watchRunNeedsRefresh(run.State) {
				needsRefresh = true
			}
			outcome = max(outcome, watchRunOutcome(run.State))
		}
	}
	nextSeen := make(map[string]assistant.FollowUpRunState, len(runs))
	for _, run := range runs {
		nextSeen[run.ID] = run.State
	}
	m.watches.seenRuns = nextSeen
	m.watches.runs = runs
	m.watches.runMeta = nil
	m.syncTranscript()

	var cmds []tea.Cmd
	if needsRefresh {
		m.watches.refreshFailures = 0
		m.watches.nextRefreshRetryAt = time.Time{}
		cmds = append(cmds, m.requestWatchRefresh())
		if !m.state.ReadOnly {
			cmds = append(cmds, m.fetchWatchList())
		}
	}
	if outcome != watchOutcomeNone {
		cmds = append(cmds, m.notifyWatchOutcome(outcome))
	}
	cmds = append(cmds, m.scheduleWatchPolls())
	return tea.Batch(cmds...)
}

func watchRunNeedsRefresh(state assistant.FollowUpRunState) bool {
	switch state {
	case assistant.FollowUpRunCompleted,
		assistant.FollowUpRunFailed,
		assistant.FollowUpRunCancelled,
		assistant.FollowUpRunRequiresAction:
		return true
	case assistant.FollowUpRunQueued,
		assistant.FollowUpRunRunning,
		assistant.FollowUpRunSkipped:
		return false
	}
	return false
}

func hasActiveWatchRun(runs []assistant.ConversationFollowUpRun) bool {
	for _, run := range runs {
		if run.State == assistant.FollowUpRunQueued || run.State == assistant.FollowUpRunRunning {
			return true
		}
	}
	return false
}

func watchRunOutcome(state assistant.FollowUpRunState) watchOutcome {
	switch state {
	case assistant.FollowUpRunRequiresAction:
		return watchOutcomeAttention
	case assistant.FollowUpRunFailed:
		return watchOutcomeFailed
	case assistant.FollowUpRunCompleted:
		return watchOutcomeCompleted
	case assistant.FollowUpRunQueued,
		assistant.FollowUpRunRunning,
		assistant.FollowUpRunCancelled,
		assistant.FollowUpRunSkipped:
		return watchOutcomeNone
	}
	return watchOutcomeNone
}

func (m *Model) requestWatchRefresh() tea.Cmd {
	if !agent.ValidConversationID(m.state.ConversationID) {
		return nil
	}
	// Keep pendingRefresh true until RefreshConversation actually succeeds so
	// canceled, timed-out, or interrupted refreshes are never lost.
	m.watches.pendingRefresh = true
	if m.op.busy() {
		return nil
	}
	if m.watches.refreshTask.running() {
		// Coalesce overlapping completions instead of cancelling an in-flight
		// history load; applyWatchRefreshResult will run one follow-up load.
		m.watches.refreshStale = true
		return nil
	}
	m.watches.refreshStale = false
	ctx, generation := m.watches.refreshTask.start(context.Background(), historyLoadTimeout)
	engine := m.engine
	epoch := m.conversationEpoch
	opGen := m.op.gen
	conversationID := m.state.ConversationID
	return func() tea.Msg {
		conversation, err := engine.LoadConversation(ctx, conversationID)
		return watchRefreshResultMsg{
			epoch:        epoch,
			generation:   generation,
			opGen:        opGen,
			ctx:          ctx,
			conversation: conversation,
			err:          err,
		}
	}
}

func (m *Model) flushWatchRefresh() tea.Cmd {
	if !m.watches.pendingRefresh || m.op.busy() || m.watches.refreshTask.running() || !m.watches.refreshDue(m.watches.clock()) {
		return nil
	}
	return m.requestWatchRefresh()
}

func (m *Model) applyWatchRefreshResult(msg watchRefreshResultMsg) tea.Cmd {
	if msg.epoch != m.conversationEpoch || msg.generation != m.watches.refreshTask.gen {
		return nil
	}
	if msg.err != nil {
		m.watches.refreshTask.done()
		m.watches.recordRefreshFailure()
		return m.scheduleWatchPolls()
	}
	if m.op.busy() {
		m.watches.refreshTask.done()
		return nil
	}
	if msg.opGen != m.op.gen {
		// Another turn, rename, or share ran while this history snapshot was in
		// flight; reload so we never overwrite newer conversation state.
		m.watches.refreshTask.done()
		return m.requestWatchRefresh()
	}
	if gate, ok := awaitedApprovalGate(m.engine.State(), m.watches.approvalGate); ok {
		m.watches.approvalGate = gate
	}
	remap, err := m.engine.RefreshConversation(msg.ctx, msg.conversation)
	m.watches.refreshTask.done()
	if err != nil {
		if errors.Is(err, agent.ErrConversationMismatch) {
			m.watches.pendingRefresh = false
			m.watches.refreshStale = false
			return nil
		}
		if !errors.Is(err, agent.ErrOperationActive) {
			m.watches.recordRefreshFailure()
		}
		return m.scheduleWatchPolls()
	}
	if len(remap) > 0 {
		for i := range m.notices {
			if to, ok := remap[m.notices[i].After]; ok {
				m.notices[i].After = to
			}
		}
		for runID, anchor := range m.watches.runAnchors {
			if to, ok := remap[anchor]; ok {
				m.watches.runAnchors[runID] = to
			}
		}
	}
	m.watches.pendingRefresh = false
	m.watches.refreshFailures = 0
	m.watches.nextRefreshRetryAt = time.Time{}
	m.engine.SettleRestoredTools(m.tools)
	if m.watches.refreshStale {
		m.watches.refreshStale = false
		return m.requestWatchRefresh()
	}
	return nil
}

func (w *watches) recordRefreshFailure() {
	w.refreshFailures++
	if w.refreshFailures < watchMaxRetries {
		w.nextRefreshRetryAt = time.Time{}
		return
	}
	shift := min(w.refreshFailures-watchMaxRetries, 4)
	backoff := min(watchRefreshRetryBase<<shift, watchRefreshRetryMax)
	w.nextRefreshRetryAt = w.clock().Add(backoff)
}

func (m *Model) notifyWatchOutcome(outcome watchOutcome) tea.Cmd {
	var message string
	switch outcome {
	case watchOutcomeCompleted:
		if !m.op.busy() {
			m.terminal.outcome = ansi.ProgramStateDone
		}
		message = "Bits scheduled check finished"
	case watchOutcomeFailed:
		if !m.op.busy() {
			m.terminal.outcome = ansi.ProgramStateError
		}
		message = "Bits scheduled check failed"
	case watchOutcomeAttention:
		if !m.op.busy() {
			m.terminal.outcome = ansi.ProgramStateError
		}
		message = "Bits watch needs attention"
	case watchOutcomeNone:
		return nil
	}
	if !m.terminal.focused {
		return tea.Raw(ansi.Notify(message))
	}
	return nil
}

// label formats a compact summary for the chat footer when watches are active.
func (w *watches) label(now time.Time) string {
	n := len(w.followUps)
	activeRun := w.hasActiveRun()
	if n == 0 && !activeRun {
		return ""
	}
	if n == 0 {
		return "watch checking…"
	}
	var base string
	if n == 1 {
		base = "1 watch"
	} else {
		base = fmt.Sprintf("%d watches", n)
	}
	var attention int
	var earliest time.Time
	for _, fu := range w.followUps {
		switch fu.State {
		case assistant.FollowUpActive:
			if next, ok := fu.Schedule.NextAt(now); ok && (earliest.IsZero() || next.Before(earliest)) {
				earliest = next
			}
		case assistant.FollowUpNeedsAttention, assistant.FollowUpWaitingForApproval:
			attention++
		case assistant.FollowUpCompleted, assistant.FollowUpCancelled, assistant.FollowUpExpired:
		}
	}
	parts := []string{base}
	switch {
	case activeRun:
		parts = append(parts, "checking…")
	case !earliest.IsZero():
		parts = append(parts, "next "+formatWatchTime(earliest, now))
	}
	if attention == 1 {
		parts = append(parts, "1 needs attention")
	} else if attention > 1 {
		parts = append(parts, fmt.Sprintf("%d need attention", attention))
	}
	return strings.Join(parts, " · ")
}

// recordRunAnchors remembers the tail block when a run is first seen, so an
// untimed live conversation keeps older dividers ahead of later prompts.
func (w *watches) recordRunAnchors(runs []assistant.ConversationFollowUpRun, blocks []agent.Block) {
	if len(runs) == 0 || len(blocks) == 0 {
		return
	}
	if w.runAnchors == nil {
		w.runAnchors = make(map[string]agent.BlockID, len(runs))
	}
	tail := blocks[len(blocks)-1].ID
	for _, run := range runs {
		if _, exists := w.runAnchors[run.ID]; !exists {
			w.runAnchors[run.ID] = tail
		}
	}
}

type watchRunNoticeMeta struct {
	id   uint64
	text string
}

func (w *watches) ensureRunMeta(now time.Time) []watchRunNoticeMeta {
	localNow := now.Local()
	year, day := localNow.Year(), localNow.YearDay()
	if len(w.runMeta) == len(w.runs) && w.runMetaYear == year && w.runMetaDay == day {
		return w.runMeta
	}
	meta := make([]watchRunNoticeMeta, len(w.runs))
	for i, run := range w.runs {
		header := watchRunLabel(run.State)
		if !run.CreatedAt.IsZero() {
			header += " · " + formatWatchTime(run.CreatedAt, now)
		}
		text := header
		if instruction := escape.SingleLine(strings.TrimSpace(run.Instruction)); instruction != "" {
			text += "\n" + ansi.Truncate(instruction, 200, "…")
		}
		meta[i] = watchRunNoticeMeta{
			id:   watchRunNoticeID(run.ID),
			text: text,
		}
	}
	w.runMeta = meta
	w.runMetaYear = year
	w.runMetaDay = day
	return meta
}

// runNotices builds transcript divider notices for scheduled check runs,
// anchored right before the assistant blocks produced by each run.
// Runs are kept sorted by CreatedAt, so anchoring advances a single cursor
// across blocks in O(blocks + runs).
//
// NOTE: ConversationFollowUpRun only exposes created_at (enqueue time), not a
// turn-start timestamp or message ID. A check queued while another turn is
// still streaming may therefore sit ahead of that turn's trailing blocks until
// the backend exposes a message boundary.
func (w *watches) runNotices(blocks []agent.Block) []chat.NoticeItem {
	if len(w.runs) == 0 {
		return nil
	}
	meta := w.ensureRunMeta(w.clock())
	items := make([]chat.NoticeItem, len(w.runs))
	var (
		bi          int
		after       agent.BlockID
		afterIdx    = -1
		hasTimed    bool
		prevRunMS   int64
		fallbackPos map[agent.BlockID]int
	)
	for i, run := range w.runs {
		runMS := run.CreatedAt.UnixMilli()
		if i > 0 && runMS < prevRunMS {
			bi, after, afterIdx, hasTimed = 0, agent.BlockID{}, -1, false
		}
		prevRunMS = runMS
		stoppedEarly := false
		for bi < len(blocks) {
			b := blocks[bi]
			if b.CreatedAt > 0 {
				if b.CreatedAt > runMS {
					stoppedEarly = true
					break
				}
				hasTimed = true
				after, afterIdx = b.ID, bi
			} else if !hasTimed {
				after, afterIdx = b.ID, bi
			}
			bi++
		}
		anchor := after
		if !stoppedEarly {
			if fallback := w.runAnchors[run.ID]; fallback != (agent.BlockID{}) {
				idx := -1
				if fallbackPos != nil {
					if pos, ok := fallbackPos[fallback]; ok {
						idx = pos
					}
				} else if i == len(w.runs)-1 {
					// Single trailing fallback: scan without allocating a map.
					for pos, b := range blocks {
						if b.ID == fallback {
							idx = pos
							break
						}
					}
				} else {
					// Multiple trailing runs: index only the requested fallback IDs.
					fallbackPos = make(map[agent.BlockID]int, len(w.runs)-i)
					for _, rem := range w.runs[i:] {
						if fb := w.runAnchors[rem.ID]; fb != (agent.BlockID{}) {
							fallbackPos[fb] = -1
						}
					}
					for pos, b := range blocks {
						if _, want := fallbackPos[b.ID]; want {
							fallbackPos[b.ID] = pos
						}
					}
					idx = fallbackPos[fallback]
				}
				if idx >= 0 && (!hasTimed || idx >= afterIdx) {
					anchor = fallback
				}
			}
		}
		items[i] = chat.NoticeItem{
			ID:     meta[i].id,
			After:  anchor,
			Notice: chat.Notice{Level: chat.NoticeWatch, Text: meta[i].text},
		}
	}
	return items
}

// mergeWatchRuns combines the latest server snapshot with previously observed
// final runs so older check dividers remain visible even after they age out of
// the backend's 100-run response window, without keeping evicted active or
// mutable requires_action runs stuck in a stale state.
func mergeWatchRuns(prev, next []assistant.ConversationFollowUpRun) []assistant.ConversationFollowUpRun {
	byID := make(map[string]assistant.ConversationFollowUpRun, len(prev)+len(next))
	for _, run := range prev {
		switch run.State {
		case assistant.FollowUpRunCompleted, assistant.FollowUpRunFailed, assistant.FollowUpRunCancelled, assistant.FollowUpRunSkipped:
			byID[run.ID] = run
		case assistant.FollowUpRunQueued, assistant.FollowUpRunRunning, assistant.FollowUpRunRequiresAction:
		}
	}
	for _, run := range next {
		byID[run.ID] = run
	}
	merged := make([]assistant.ConversationFollowUpRun, 0, len(byID))
	for _, run := range byID {
		merged = append(merged, run)
	}
	slices.SortStableFunc(merged, func(a, b assistant.ConversationFollowUpRun) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		if c := a.ScheduledFor.Compare(b.ScheduledFor); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	return merged
}

func watchRunLabel(state assistant.FollowUpRunState) string {
	switch state {
	case assistant.FollowUpRunQueued:
		return "Scheduled check queued"
	case assistant.FollowUpRunRunning:
		return "Scheduled check running"
	case assistant.FollowUpRunCompleted:
		return "Scheduled check"
	case assistant.FollowUpRunFailed:
		return "Scheduled check failed"
	case assistant.FollowUpRunCancelled:
		return "Scheduled check cancelled"
	case assistant.FollowUpRunRequiresAction:
		return "Scheduled check needs action"
	case assistant.FollowUpRunSkipped:
		return "Scheduled check skipped"
	}
	return "Scheduled check"
}

func watchRunNoticeID(runID string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte("watch-run:"))
	_, _ = h.Write([]byte(runID))
	return (1 << 63) | h.Sum64()
}

func formatWatchTime(at, now time.Time) string {
	localAt := at.Local()
	localNow := now.Local()
	if localAt.Year() == localNow.Year() && localAt.YearDay() == localNow.YearDay() {
		return localAt.Format("15:04")
	}
	return localAt.Format("Jan 2 15:04")
}

// openWatches handles /watches (and /followups): refreshes the active
// conversation's open watches and opens the management prompt.
func (m *Model) openWatches(argument string) tea.Cmd {
	if argument != "" {
		return m.postNotice(notice(chat.NoticeWarn, nil, "Usage: /watches (or /followups)"))
	}
	if m.watches.client == nil {
		return m.postNotice(notice(chat.NoticeWarn, nil, "Scheduled watches are not supported by this backend."))
	}
	if !agent.ValidConversationID(m.state.ConversationID) {
		return m.postNotice(notice(chat.NoticeWarn, nil, "Start a conversation before using /watches."))
	}
	if m.state.ReadOnly {
		m.watches.disabled = false
		m.watches.conversationStopped = false
		cmds := []tea.Cmd{m.fetchWatchRuns()}
		if m.watches.pendingRefresh || m.watches.needsApprovalRefresh(m.state) {
			m.watches.refreshFailures = 0
			m.watches.nextRefreshRetryAt = time.Time{}
			cmds = append(cmds, m.requestWatchRefresh())
			cmds = append(cmds, m.postNotice(notice(chat.NoticeInfo, nil, "Refreshing scheduled check results for this read-only conversation.")))
			return tea.Batch(cmds...)
		}
		cmds = append(cmds, m.postNotice(notice(chat.NoticeWarn, nil, "Cannot manage watches on a read-only conversation.")))
		return tea.Batch(cmds...)
	}
	if m.commandPrompt != nil {
		return m.postNotice(notice(chat.NoticeWarn, nil, "Close the open prompt, then run /watches again."))
	}
	if m.watches.actionTask.running() {
		return m.postNotice(notice(chat.NoticeWarn, nil, "Wait for the current watch action to finish."))
	}
	// Explicit /watches rechecks backend availability even if background polling
	// previously stopped on a 404/503.
	m.watches.disabled = false
	m.watches.conversationStopped = false
	m.watches.openPromptAfterLoad = true
	cmds := []tea.Cmd{m.fetchWatchList(), m.fetchWatchRuns()}
	if m.watches.pendingRefresh || m.watches.needsApprovalRefresh(m.state) {
		m.watches.refreshFailures = 0
		m.watches.nextRefreshRetryAt = time.Time{}
		cmds = append(cmds, m.requestWatchRefresh())
	}
	return tea.Batch(cmds...)
}

func (m *Model) presentWatchesPrompt() tea.Cmd {
	if m.mode != ModeChat || m.picker != nil || m.conversationTask.running() || !m.editor.Empty() {
		return nil
	}
	if len(m.watches.followUps) == 0 {
		if n := len(m.watches.runs); n == 1 {
			return m.postNotice(notice(chat.NoticeInfo, nil, "No active watches in this conversation (1 past check shown in transcript)."))
		} else if n > 1 {
			return m.postNotice(notice(chat.NoticeInfo, nil, "No active watches in this conversation (%d past checks shown in transcript).", n))
		}
		return m.postNotice(notice(chat.NoticeInfo, nil, "No active watches in this conversation."))
	}
	if m.commandPrompt != nil {
		return m.postNotice(notice(chat.NoticeWarn, nil, "Close the open prompt, then run /watches again."))
	}
	epoch := m.conversationEpoch
	prompt := newWatchPrompt(m.watches.followUps, m.watches.runs, m.watches.clock())
	openCommandPrompt(m, prompt, func(action watchPromptAction) tea.Cmd {
		if epoch != m.conversationEpoch {
			return nil
		}
		switch action.kind {
		case watchActionCancel:
			return m.cancelWatch(action.followUp)
		case watchActionResume:
			return m.resumeWatch(action.followUp)
		case watchActionOpenWeb:
			return m.openConversationInBrowser()
		case watchActionNone:
			return nil
		}
		return nil
	})
	return nil
}

func (m *Model) cancelWatch(fu assistant.FollowUp) tea.Cmd {
	if m.watches.client == nil {
		return nil
	}
	ctx, generation := m.watches.actionTask.start(context.Background(), watchRequestTimeout)
	client := m.watches.client
	epoch := m.conversationEpoch
	return func() tea.Msg {
		updated, err := client.CancelFollowUp(ctx, fu.ID)
		return watchActionResultMsg{
			epoch:      epoch,
			generation: generation,
			kind:       watchActionCancel,
			followUp:   fu,
			updated:    updated,
			err:        err,
		}
	}
}

func (m *Model) resumeWatch(fu assistant.FollowUp) tea.Cmd {
	if m.watches.client == nil {
		return nil
	}
	schedule := resumeScheduleFor(fu.Schedule, m.watches.clock())
	ctx, generation := m.watches.actionTask.start(context.Background(), watchRequestTimeout)
	client := m.watches.client
	epoch := m.conversationEpoch
	return func() tea.Msg {
		updated, err := client.ResumeFollowUp(ctx, fu.ID, schedule)
		return watchActionResultMsg{
			epoch:      epoch,
			generation: generation,
			kind:       watchActionResume,
			followUp:   fu,
			updated:    updated,
			err:        err,
		}
	}
}

func (m *Model) applyWatchActionResult(msg watchActionResultMsg) tea.Cmd {
	if msg.epoch != m.conversationEpoch || msg.generation != m.watches.actionTask.gen {
		return nil
	}
	m.watches.actionTask.done()
	label := ansi.Truncate(cmp.Or(escape.SingleLine(strings.TrimSpace(msg.followUp.Instruction)), msg.followUp.ID), 80, "…")
	switch msg.kind {
	case watchActionCancel:
		if msg.err != nil {
			return m.postNotice(m.errorNotice("could not cancel watch", msg.err))
		}
		m.watches.followUps = slices.DeleteFunc(m.watches.followUps, func(f assistant.FollowUp) bool {
			return f.ID == msg.followUp.ID
		})
		return tea.Batch(
			m.postNotice(cancelWatchNotice(msg.updated.State, label)),
			m.syncWatches(),
		)
	case watchActionResume:
		if msg.err != nil {
			return m.postNotice(m.errorNotice("could not resume watch", msg.err))
		}
		replaced := false
		for i, f := range m.watches.followUps {
			if f.ID == msg.updated.ID {
				m.watches.followUps[i] = msg.updated
				replaced = true
				break
			}
		}
		if !replaced && msg.updated.State.IsOpen() {
			m.watches.followUps = append(m.watches.followUps, msg.updated)
		}
		now := m.watches.clock()
		suffix := ""
		if next, ok := msg.updated.Schedule.NextAt(now); ok {
			suffix = " (next " + formatWatchTime(next, now) + ")"
		}
		return tea.Batch(
			m.postNotice(notice(chat.NoticeInfo, nil, "Resumed future checks for watch: %s%s", label, suffix)),
			m.syncWatches(),
		)
	case watchActionNone, watchActionOpenWeb:
		return nil
	}
	return nil
}

func cancelWatchNotice(state assistant.FollowUpState, label string) chat.Notice {
	switch state {
	case assistant.FollowUpCancelled:
		return notice(chat.NoticeInfo, nil, "Cancelled watch: %s", label)
	case assistant.FollowUpCompleted:
		return notice(chat.NoticeInfo, nil, "Watch already completed: %s", label)
	case assistant.FollowUpExpired:
		return notice(chat.NoticeInfo, nil, "Watch already expired: %s", label)
	case assistant.FollowUpActive, assistant.FollowUpWaitingForApproval, assistant.FollowUpNeedsAttention:
		return notice(chat.NoticeInfo, nil, "Watch is %s: %s", state, label)
	}
	return notice(chat.NoticeInfo, nil, "Watch updated (%s): %s", state, label)
}

// resumeScheduleFor builds a valid future schedule preserving a paused watch's
// cadence. Interval times use whole-second UTC precision to match server rules.
func resumeScheduleFor(prev assistant.FollowUpSchedule, now time.Time) assistant.FollowUpSchedule {
	base := now.UTC().Truncate(time.Second)
	switch prev.Kind {
	case assistant.FollowUpScheduleInterval:
		every := min(max(prev.EverySeconds, 60), 86400)
		maxOcc := min(max(prev.MaxOccurrences, 1), 288)
		step := time.Duration(every) * time.Second
		window := prev.EndsAt.Sub(prev.FirstAt).Truncate(time.Second)
		maxWindow := 30 * 24 * time.Hour
		if window <= 0 {
			window = time.Duration(maxOcc) * step
		}
		if window > maxWindow {
			window = maxWindow
		}
		first := base.Add(step)
		return assistant.FollowUpSchedule{
			Kind:           assistant.FollowUpScheduleInterval,
			EverySeconds:   every,
			FirstAt:        first,
			EndsAt:         first.Add(window),
			MaxOccurrences: maxOcc,
		}
	case assistant.FollowUpScheduleOnce:
		return assistant.FollowUpSchedule{
			Kind: assistant.FollowUpScheduleOnce,
			At:   base.Add(5 * time.Minute),
		}
	}
	return assistant.FollowUpSchedule{
		Kind: assistant.FollowUpScheduleOnce,
		At:   base.Add(5 * time.Minute),
	}
}

const watchPromptMinWidth = 28

type watchPromptState uint8

const (
	watchPromptOpen watchPromptState = iota
	watchPromptActed
	watchPromptDismissed
)

type watchPrompt struct {
	items         []assistant.FollowUp
	runCounts     map[string]int
	now           time.Time
	selector      *components.Selector
	theme         styles.Theme
	state         watchPromptState
	confirmCancel bool
	action        watchPromptAction
}

func newWatchPrompt(items []assistant.FollowUp, runs []assistant.ConversationFollowUpRun, now time.Time) *watchPrompt {
	counts := make(map[string]int, len(items))
	for _, run := range runs {
		counts[run.FollowUpID]++
	}
	rows := make([]components.Choice, len(items))
	for i, fu := range items {
		rows[i] = components.Choice{
			Label:  cmp.Or(escape.SingleLine(strings.TrimSpace(fu.Instruction)), fu.ID),
			Detail: watchRowDetail(fu, now),
		}
	}
	sel := components.NewSelector(rows, styles.Selector{})
	sel.SetAlignDetailRight(true)
	return &watchPrompt{
		items:     slices.Clone(items),
		runCounts: counts,
		now:       now,
		selector:  sel,
	}
}

func watchRowDetail(fu assistant.FollowUp, now time.Time) string {
	switch fu.State {
	case assistant.FollowUpWaitingForApproval:
		return "needs approval"
	case assistant.FollowUpNeedsAttention:
		return "needs attention"
	case assistant.FollowUpActive:
		if next, ok := fu.Schedule.NextAt(now); ok {
			return "next " + formatWatchTime(next, now)
		}
		return "active"
	case assistant.FollowUpCompleted:
		return "completed"
	case assistant.FollowUpCancelled:
		return "cancelled"
	case assistant.FollowUpExpired:
		return "expired"
	}
	return string(fu.State)
}

func watchCanResume(state assistant.FollowUpState) bool {
	return state == assistant.FollowUpWaitingForApproval || state == assistant.FollowUpNeedsAttention
}

func formatWatchScheduleSummary(fu assistant.FollowUp, runCount int, now time.Time) string {
	var parts []string
	switch fu.Schedule.Kind {
	case assistant.FollowUpScheduleOnce:
		if !fu.Schedule.At.IsZero() {
			parts = append(parts, "once at "+formatWatchTime(fu.Schedule.At, now))
		} else {
			parts = append(parts, "once")
		}
	case assistant.FollowUpScheduleInterval:
		parts = append(parts, "every "+formatWatchDuration(time.Duration(fu.Schedule.EverySeconds)*time.Second))
		if next, ok := fu.Schedule.NextAt(now); ok {
			parts = append(parts, "next "+formatWatchTime(next, now))
		}
		if !fu.Schedule.EndsAt.IsZero() {
			parts = append(parts, "until "+formatWatchTime(fu.Schedule.EndsAt, now))
		}
	}
	if runCount == 1 {
		parts = append(parts, "1 check run")
	} else if runCount > 1 {
		parts = append(parts, fmt.Sprintf("%d checks run", runCount))
	}
	switch fu.State {
	case assistant.FollowUpWaitingForApproval:
		parts = append(parts, "open in web to approve, or press r to resume future checks")
	case assistant.FollowUpNeedsAttention:
		parts = append(parts, "paused after failure — press r to resume future checks")
	case assistant.FollowUpActive, assistant.FollowUpCompleted, assistant.FollowUpCancelled, assistant.FollowUpExpired:
	}
	return strings.Join(parts, " · ")
}

func formatWatchDuration(d time.Duration) string {
	if d <= 0 {
		return "0s"
	}
	if d%time.Hour == 0 {
		return fmt.Sprintf("%dh", int(d/time.Hour))
	}
	if d%time.Minute == 0 {
		return fmt.Sprintf("%dm", int(d/time.Minute))
	}
	return fmt.Sprintf("%ds", int(d/time.Second))
}

func (p *watchPrompt) SetStyles(theme styles.Theme) {
	p.theme = theme
	p.selector.SetStyles(theme.Selector)
}

func (p *watchPrompt) Placement() components.Placement { return components.ReplacesInput }

func (p *watchPrompt) Result() (watchPromptAction, bool, bool) {
	switch p.state {
	case watchPromptOpen:
		return watchPromptAction{}, false, false
	case watchPromptActed:
		return p.action, false, true
	case watchPromptDismissed:
		return watchPromptAction{}, true, true
	}
	return watchPromptAction{}, false, false
}

func (p *watchPrompt) Update(msg tea.Msg) (tea.Cmd, bool) {
	if p.state != watchPromptOpen {
		return nil, true
	}
	key, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return nil, false
	}
	selected := p.items[p.selector.Index()]
	if p.confirmCancel {
		switch key.String() {
		case "enter", "y":
			p.action = watchPromptAction{kind: watchActionCancel, followUp: selected}
			p.state = watchPromptActed
		case "esc", "n":
			p.confirmCancel = false
		}
		return nil, true
	}
	switch key.String() {
	case "esc":
		p.state = watchPromptDismissed
	case "c", "x":
		p.confirmCancel = true
	case "r":
		if watchCanResume(selected.State) {
			p.action = watchPromptAction{kind: watchActionResume, followUp: selected}
			p.state = watchPromptActed
		}
	case "o":
		p.action = watchPromptAction{kind: watchActionOpenWeb, followUp: selected}
		p.state = watchPromptActed
	case "shift+tab", "k":
		p.selector.UpdateKey("up")
	case "tab", "j":
		p.selector.UpdateKey("down")
	default:
		p.selector.UpdateKey(key.String())
	}
	return nil, true
}

func (p *watchPrompt) Layout(slot components.Slot) (string, bool) {
	if len(p.items) == 0 {
		return "", false
	}
	width := max(1, slot.Width-4)
	selected := p.items[p.selector.Index()]
	header := []string{
		p.theme.Text.Primary.Bold(true).Render(ansi.Truncate("Scheduled watches", width, "…")),
		p.theme.Text.Tertiary.Render(strings.Repeat("─", width)),
	}
	detail := formatWatchScheduleSummary(selected, p.runCounts[selected.ID], p.now)
	hint := "↑↓ choose · c cancel · o web · esc close"
	if watchCanResume(selected.State) {
		hint = "↑↓ choose · c cancel · r resume · o web · esc close"
	}
	if p.confirmCancel {
		hint = "Cancel this watch? enter/y confirm · esc back"
	}
	footer := []string{
		"",
		p.theme.Text.Secondary.Render(ansi.Truncate(detail, width, "…")),
		p.theme.Text.Tertiary.Render(ansi.Truncate(hint, width, "…")),
	}
	rows := slot.Height - len(header) - len(footer)
	list, _ := p.selector.ViewWindow(width, max(1, rows))
	content := strings.Join(append(append(header, list), footer...), "\n")
	return lipgloss.NewStyle().Padding(0, 2).Render(content), rows >= 1 && slot.Width >= watchPromptMinWidth
}
