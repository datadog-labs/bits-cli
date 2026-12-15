package tui

import (
	"context"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tui/chat"
	"github.com/datadog-labs/bits-cli/internal/tui/editor"
	"github.com/datadog-labs/bits-cli/internal/tui/escape"
)

// submit routes slash commands through their active-operation policy. A prompt
// starts a turn when idle, after any paused queue, or else joins the engine's
// queue; Enter on an empty draft sends a paused queue. A turn starts only once
// the previous one's end is read, so one turn is shown at a time. The user
// block is added by the engine (it owns the transcript), so it arrives as the
// turn's first event.
func (m *Model) submit() (tea.Model, tea.Cmd) {
	raw := m.editor.Value()
	text := strings.TrimSpace(raw)
	attachments := m.editor.Attachments()
	if text == "" && len(attachments) == 0 {
		if m.editor.QueuePaused() && !m.op.busy() {
			return m, m.startTurn(m.engine.SendQueued, agent.TurnInput{})
		}
		return m, nil
	}
	if text == "" {
		text = " "
	}

	var skillInvocation *agent.SkillInvocation
	var library, libraryArguments string
	var libraryInvocation bool
	// A draft from outside Bits is sent as text, as reviewed, so a link
	// cannot run a command, skill or exit for the user, and trimming cannot
	// strip, say, a code snippet's indentation.
	//
	// NOTE: a sent external draft recalled from history is unmarked and parsed
	// as usual. That takes a deliberate recall, and full access still asks
	// for confirmation.
	external := m.externalPrompt.marked
	if external {
		if strings.TrimSpace(raw) != "" {
			text = raw
		}
	} else {
		if len(attachments) == 0 && isExitWord(raw) {
			m.openExitCard()
			return m, nil
		}
		library, libraryArguments, libraryInvocation = parseSkillsLibraryInvocation(raw)
		if libraryInvocation && library == "" {
			return m, m.openSkillsLibrary()
		}
		if libraryInvocation {
			// Resolved after the busy guard below.
		} else if name, arguments, ok := parseClientSkillInvocation(raw); ok {
			skillInvocation = &agent.SkillInvocation{Name: name, Arguments: arguments}
			text = raw
		} else if short, arguments, ok := m.skillsLibrary.sentInvocation(raw); ok {
			library, libraryArguments, libraryInvocation = short, arguments, true
		} else if name, argument, ok := parseCommand(raw); ok {
			if definition, known := lookupCommand(name); known && definition.id == commandSkillsLibrary {
				return m, m.openSkillsLibrary()
			} else if !known {
				if wait, ok := m.awaitSkillsLibrary(); ok {
					return m, wait
				}
			}
			if definition, known := lookupCommand(name); known && definition.id == commandCd {
				argument = commandRemainder(raw) // a path keeps its runs of spaces
			}
			m.editor.Reset()
			m.stopEntitySearch()
			return m.dispatchCommand(name, argument)
		}
	}
	// Only a turn accepts prompts behind it; other operations, a pending
	// follow-up, and a /cd still loading keep the draft. startTurn refuses
	// the turn during a /cd too; checking first keeps what was typed.
	if m.op.then != thenNothing || (m.op.busy() && m.op.kind != opTurn) || m.changingDirectory {
		return m, nil
	}
	// Once the menu has loaded, an unknown name keeps the draft for correction.
	// Otherwise the engine resolves the name and fails the turn if it is unknown.
	if skillInvocation != nil && m.skillMenu.skills != nil {
		if _, known := m.skillMenu.skills[skillInvocation.Name]; !known {
			return m, m.postNotice(notice(chat.NoticeWarn, nil, "Unknown client skill: %s", escape.Inline(skillInvocation.Name)))
		}
	}
	// The engine refuses the turn too; refusing here keeps the draft.
	if m.state.ReadOnly {
		return m, m.postNotice(noticeForError("", agent.ErrReadOnlyConversation))
	}
	in := agent.TurnInput{Message: text, Skill: skillInvocation}
	if libraryInvocation {
		resolved, feedback, ok := m.skillsLibraryTurn(library, libraryArguments)
		if !ok {
			return m, feedback
		}
		in = resolved
	}
	in.Context = contextFromAttachments(attachments)
	// Behind a turn, or a queue still waiting, the prompt joins the queue.
	if m.op.busy() || len(m.state.Queued) > 0 {
		id, err := m.engine.Queue(in)
		if err != nil {
			return m, m.postNotice(noticeForError("", err))
		}
		m.editor.RememberQueuedMentions(uint64(id), in.Message)
		if external {
			m.externalPrompt.queued = append(m.externalPrompt.queued, id)
		}
		m.editor.Reset()
		closeFileSearch := m.stopCompletionSearches()
		m.state = m.engine.State() // the event that publishes it follows
		if m.op.busy() {
			return m, closeFileSearch
		}
		// Prompts keep their order: the waiting ones go first, and the run
		// sends this one after them.
		return m, tea.Batch(closeFileSearch, m.startTurn(m.engine.SendQueued, agent.TurnInput{}))
	}
	m.editor.Reset()
	return m, tea.Batch(m.stopCompletionSearches(), m.startTurn(m.engine.StartTurn, in))
}

// recoverQueue returns the prompts a stopped turn left unsent to the
// composer, in front of the draft, when they can be sent as one prompt from
// there. Otherwise they stay paused and send first on the next Enter.
func (m *Model) recoverQueue() tea.Cmd {
	queued := m.engine.State().Queued
	ids := make([]agent.QueueID, len(queued))
	for i, q := range queued {
		ids[i] = q.ID
	}
	// A link draft that was sent is no longer queued to return.
	external := &m.externalPrompt.queued
	*external = slices.DeleteFunc(*external, func(id agent.QueueID) bool { return !slices.Contains(ids, id) })
	if len(queued) == 0 {
		return nil
	}
	draft, ok := m.recoveredDraft(queued)
	if !ok {
		return nil
	}
	if err := m.engine.Unqueue(ids...); err != nil {
		return m.postNotice(noticeForError("", err))
	}
	m.state = m.engine.State() // the event that publishes it follows
	// A link draft among them keeps the whole draft marked, so it is still
	// sent as reviewed and runs nothing.
	m.externalPrompt.marked = m.externalPrompt.marked || len(*external) > 0
	*external = nil
	return tea.Batch(m.editor.LoadDraft(draft), m.stopCompletionSearches())
}

// recoveredDraft composes queued and the draft into one, if Enter on it would
// send them as one request with the same context. The engine would send them
// that way too.
func (m *Model) recoveredDraft(queued []agent.QueuedPrompt) (editor.HistoryEntry, bool) {
	raw, attachments := m.editor.Value(), m.editor.Attachments()
	if isCommandDraft(raw, attachments) {
		return editor.HistoryEntry{}, false
	}
	prompts := queued
	if strings.TrimSpace(raw) != "" || len(attachments) > 0 {
		prompts = append(slices.Clone(queued), agent.QueuedPrompt{Message: raw, Context: contextFromAttachments(attachments)})
	}
	if _, n := agent.BatchQueued(prompts); n != len(prompts) {
		return editor.HistoryEntry{}, false
	}
	items := make([]editor.QueuedPrompt, len(queued))
	for i, q := range queued {
		items[i] = queuedEditorPrompt(q)
	}
	draft, fits := m.editor.ComposeQueued(items)
	// A skill prompt is queued as its "/name" invocation, and a text prompt
	// trimmed, so " /new" would now run /new: neither can lead a draft.
	if !fits || isCommandDraft(draft.Text, draft.Attachments) {
		return editor.HistoryEntry{}, false
	}
	return draft, true
}

// isCommandDraft reports whether Enter would run text as a command or skill,
// or offer to exit, instead of sending it.
func isCommandDraft(text string, attachments []editor.Attachment) bool {
	_, _, command := parseCommand(text)
	return command || (len(attachments) == 0 && isExitWord(text))
}

// startTurn starts a turn through start and shows it, or its failure. Every
// turn starts here, so here it waits for a /cd still loading: it would run
// in the old directory, and keep the engine busy so the /cd fails.
func (m *Model) startTurn(start func(context.Context, agent.TurnInput) (agent.RunID, error), in agent.TurnInput) tea.Cmd {
	if m.changingDirectory {
		return m.postNotice(notice(chat.NoticeWarn, nil, "Wait for the current /cd to finish."))
	}
	in.Tools, in.OnDeny, in.Capabilities = m.tools, agent.DenyContinue, m.turnCapabilities()
	ctx, cancel := context.WithCancel(context.Background())
	if !m.begin(opTurn, cancel) {
		return nil
	}
	run, err := start(ctx, in)
	m.chatPhase = chat.PhaseWaiting
	failed := m.watchRun(run, err)
	// Submitting always jumps to the tail and re-engages auto-follow, so the
	// user sees their message and the incoming reply even if they had scrolled up.
	m.list.ScrollToBottom()
	return failed
}

// sendInitialPrompt starts a fresh chat's first turn with the startup prompt.
func (m *Model) sendInitialPrompt() tea.Cmd {
	if m.initialPrompt == "" {
		return nil
	}
	in := agent.TurnInput{Message: m.initialPrompt}
	m.initialPrompt = ""
	return m.startTurn(m.engine.StartTurn, in)
}

// queueInitialPrompt hands the startup prompt to the engine queue once a
// restore has ended.
func (m *Model) queueInitialPrompt() tea.Cmd {
	if m.initialPrompt == "" {
		return nil
	}
	in := agent.TurnInput{Message: m.initialPrompt}
	m.initialPrompt = ""
	if _, err := m.engine.Queue(in); err != nil {
		return m.postNotice(noticeForError("", err))
	}
	m.state = m.engine.State() // the event that publishes it follows
	return nil
}

// syncQueue mirrors the engine's queue into the editor. Only a turn drains
// prompts; other exclusive operations leave them waiting for Enter.
func (m *Model) syncQueue() {
	items := make([]editor.QueuedPrompt, len(m.state.Queued))
	for i, q := range m.state.Queued {
		items[i] = queuedEditorPrompt(q)
	}
	m.editor.SetQueue(items, m.op.kind != opTurn)
}

func queuedEditorPrompt(q agent.QueuedPrompt) editor.QueuedPrompt {
	return editor.QueuedPrompt{ID: uint64(q.ID), HistoryEntry: editorPrompt(q.Message, entities(q.Context))}
}

func entities(context *assistant.AssistantContext) []assistant.ContextEntity {
	if context == nil {
		return nil
	}
	return context.Entities
}
