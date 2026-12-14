package tui

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"

	tea "charm.land/bubbletea/v2"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/tools"
	"github.com/datadog-labs/bits-cli/internal/tui/chat"
	"github.com/datadog-labs/bits-cli/internal/tui/components"
)

// ask is a tool call waiting for user input. Approvals mirror the transcript;
// interactive tool requests arrive on tools.UI. The chat shows one at a time.
type ask interface {
	callID() string
	prompt() components.Prompt
	// deliver sends the answer and reports whether it succeeded, with a
	// follow-up command to run when it did, or nil when there is none.
	deliver() (tea.Cmd, bool)
	// waiting reports whether the request still needs an answer.
	waiting() bool
}

// approvalAsk is one call the transcript lists as awaiting approval.
type approvalAsk struct {
	block  agent.Block
	panel  *approvalPrompt
	decide func(callID string, decision agent.ApprovalDecision) bool
	// grant makes the permissions change a choice comes with.
	grant    func(approvalGrant) tea.Cmd
	answered bool // the decision reached the engine
	settled  bool // the transcript no longer lists the call
}

func (a *approvalAsk) callID() string            { return a.block.ToolCallID() }
func (a *approvalAsk) prompt() components.Prompt { return a.panel }
func (a *approvalAsk) waiting() bool             { return !a.answered && !a.settled }

func (a *approvalAsk) deliver() (tea.Cmd, bool) {
	if a.answered || a.panel.decision == "" {
		return nil, false
	}
	// Grant first: the engine releases every parked call the change covers,
	// this one included, and the answer then settles it if nothing did.
	cmd := a.grant(a.panel.grant)
	a.answered = a.decide(a.callID(), a.panel.decision)
	return cmd, a.answered
}

// toolAsk is the interactive UI a client tool asks through.
type toolAsk struct {
	ui   *tools.Request
	form chat.ToolPrompt
	done bool // answered, or dropped with its round
}

func (t *toolAsk) callID() string            { return t.ui.Call.ID }
func (t *toolAsk) prompt() components.Prompt { return t.form }
func (t *toolAsk) waiting() bool             { return !t.done && t.ui.Context().Err() == nil }

func (t *toolAsk) deliver() (tea.Cmd, bool) {
	answer, answered := t.form.Result()
	if t.done || !answered {
		return nil, false
	}
	t.ui.Respond(answer, nil)
	t.done = true
	return nil, true
}

type toolUIOpenedMsg struct{ request *tools.Request }

func waitToolUI(ui *tools.UI) tea.Cmd {
	if ui == nil {
		return nil
	}
	return func() tea.Msg { return toolUIOpenedMsg{request: <-ui.Requests()} }
}

func (m *Model) openToolUI(ui *tools.Request) {
	// A tool may present before a requested stop reaches its context.
	if ui.Context().Err() != nil || m.op.stop != stopNone {
		return
	}
	form, ok := chat.NewToolPrompt(ui.Call)
	if !ok {
		ui.Respond(nil, fmt.Errorf("no interactive UI for tool %q", ui.Call.Name))
		return
	}
	form.SetStyles(m.terminal.styles)
	m.toolUIs = append(m.toolUIs, &toolAsk{ui: ui, form: form})
	m.reshow()
}

// syncApprovals mirrors pending calls while preserving each prompt's state.
func (m *Model) syncApprovals(pending []agent.Block) {
	listed := make(map[string]bool, len(pending))
	for _, block := range pending {
		id := block.ToolCallID()
		listed[id] = true
		if m.approvals[id] != nil {
			continue
		}
		panel := newApprovalPrompt(block)
		panel.SetStyles(m.terminal.styles)
		m.approvals[id] = &approvalAsk{
			block: block,
			panel: panel,
			decide: func(id string, decision agent.ApprovalDecision) bool {
				// A stale call was settled otherwise, such as by the grant.
				err := m.engine.Decide(id, decision)
				return err == nil || errors.Is(err, agent.ErrStale)
			},
			grant: func(grant approvalGrant) tea.Cmd {
				switch grant {
				case grantNone:
				case grantSession:
					// A call no longer parked needs no grant; the decision follows.
					_ = m.engine.GrantSessionFor(block.ToolCallID())
				case grantFullAccess:
					return m.setPermissionsMode(agent.ModeSkipPermissions)
				}
				return nil
			},
		}
	}
	maps.DeleteFunc(m.approvals, func(id string, a *approvalAsk) bool {
		a.settled = !listed[id]
		return a.settled
	})
	m.reshow()
}

// dropToolUIs lets go of every tool UI once its round stops, before their
// contexts end. Approvals follow the transcript.
func (m *Model) dropToolUIs() {
	for _, t := range m.toolUIs {
		t.done = true
	}
	m.toolUIs = nil
	m.reshow()
}

// clearAsks forgets every ask when the operation they belong to ends.
func (m *Model) clearAsks() {
	m.approvals = make(map[string]*approvalAsk)
	m.toolUIs, m.shown = nil, nil
	// The keyboard stays on an entity card shown over the asks.
	m.promptFocused = m.promptFocused && m.entityCard.open()
}

// reshow keeps the current request or docks the earliest pending call. A
// docking ask that takes the keyboard closes the completion menu.
// It also drops cancelled tool UIs.
func (m *Model) reshow() {
	m.toolUIs = slices.DeleteFunc(m.toolUIs, func(t *toolAsk) bool { return !t.waiting() })
	if m.shown != nil && m.shown.waiting() {
		return
	}
	// The next ask keeps the keyboard where the user left it. One that docks
	// with none before it docks drafting over a draft, so the Enter meant for
	// the message cannot answer it.
	// The keyboard goes back to the composer only from an ask that held it:
	// without one, the flag may belong to a docked prompt that is no ask.
	drafting := !m.promptFocused
	if m.shown == nil {
		drafting = !m.editor.Empty()
	} else {
		m.shown = nil
		m.promptFocused = m.promptFocused && m.entityCard.open()
	}
	waiting := m.waitingAsks()
	if len(waiting) == 0 {
		return
	}
	// An ask that needs the user takes the card's place.
	m.entityCard.close()
	m.shown = slices.MinFunc(waiting, m.compareAsks)
	// Not draftOver: a command prompt may show over the ask.
	m.promptFocused = !drafting || m.shown.prompt().Placement() != components.Docked
	if m.promptFocused {
		m.editor.CloseMenu()
	}
}

// draftOver hands the keyboard to the composer if the shown prompt is
// docked, so the user can write a message while it waits. A docked prompt
// shown in the composer's place keeps it: the composer is hidden.
func (m *Model) draftOver() {
	if p := m.prompt(); p != nil && p.Placement() == components.Docked && !m.frame.replaced {
		m.promptFocused = false
	}
}

// promptHasKeyboard reports whether the shown prompt takes the keys: one in
// the composer's place always does, a docked one unless the user drafts.
func (m *Model) promptHasKeyboard() bool {
	p := m.prompt()
	return p != nil && (m.promptFocused || p.Placement() == components.ReplacesInput)
}

// waitingAsks returns the asks that still need the user, in no order.
func (m *Model) waitingAsks() []ask {
	asks := make([]ask, 0, len(m.approvals)+len(m.toolUIs))
	for _, a := range m.approvals {
		if a.waiting() {
			asks = append(asks, a)
		}
	}
	for _, t := range m.toolUIs {
		asks = append(asks, t)
	}
	return asks
}

// compareAsks orders asks by their call's place in the transcript. Tools of
// one batch run concurrently, so arrival order is up to the scheduler. Calls
// not in the transcript yet come last; the call ID breaks ties.
func (m *Model) compareAsks(a, b ask) int {
	position := func(x ask) int {
		if i := slices.IndexFunc(m.state.Blocks, func(block agent.Block) bool { return block.ToolCallID() == x.callID() }); i >= 0 {
			return i
		}
		return len(m.state.Blocks)
	}
	return cmp.Or(cmp.Compare(position(a), position(b)), cmp.Compare(a.callID(), b.callID()))
}

// updatePrompt applies msg to the shown prompt: the command prompt, the
// shown ask, whose answer it then delivers, or the follow-up suggestions;
// once an answer is delivered, the next ask is shown.
func (m *Model) updatePrompt(msg tea.Msg) (tea.Cmd, bool) {
	if m.commandPrompt != nil {
		return m.updateCommandPrompt(msg)
	}
	if m.entityCard.open() {
		return m.updateEntityCard(msg)
	}
	if m.shown == nil {
		if m.followUpsPrompt() != nil {
			return m.updateFollowUps(msg)
		}
		return nil, false
	}
	cmd, used := m.shown.prompt().Update(msg)
	if followUp, delivered := m.shown.deliver(); delivered {
		cmd = tea.Batch(cmd, followUp)
		m.reshow()
	}
	return cmd, used
}

// stopTools answers ctrl+x on a shown prompt: the engine stops the
// client-tool round, settling its approvals and tool UIs, or the whole
// operation when it cannot.
func (m *Model) stopTools() {
	if m.engine.StopTools() == nil {
		m.op.stop = max(m.op.stop, stopTools)
		m.dropToolUIs()
	} else {
		m.cancelOperation()
	}
}
