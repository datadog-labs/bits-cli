package tui

import (
	"fmt"
	"strings"

	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/tui/editor"
)

// externalPrompt is a draft that came from outside Bits, such as a deep link.
// While it is marked, a warning shows above the composer and Enter sends the
// draft as text: whoever wrote the link must not run a command through it.
// Edits keep the mark; only an empty composer clears it. While it waits to
// load, the same row says why.
type externalPrompt struct {
	pending string // the draft, until the composer can show it
	marked  bool
	// queued are the queued prompts sent from a marked draft, which mark the
	// draft again if a stopped turn returns them to the composer.
	queued []agent.QueueID
}

// syncExternalPrompt fills the composer with the pending draft once chat
// shows, which after a startup login is the handoff, and clears the mark once
// the composer is empty. The draft opens at its start, so it reads from the
// top.
//
// It loads only into an empty composer, so it never replaces what the user
// typed, pasted or attached, and only while Bits is idle with no command
// prompt open. The Enter that sends the user's text starts a turn, so it
// cannot also load the draft for a second Enter to send unreviewed, and a
// fork, which keeps the composer, cannot carry the draft into the fork. It
// loads whole, however tall, so what the user reviews is what Enter sends.
func (m *Model) syncExternalPrompt() tea.Cmd {
	p := &m.externalPrompt
	if p.pending != "" && m.waitingDraftLoads() {
		cmd := m.editor.LoadDraft(editor.HistoryEntry{Text: p.pending, Caret: &textarea.Position{}})
		p.pending, p.marked = "", true
		return cmd
	}
	if m.editor.Empty() {
		p.marked = false
	}
	return nil
}

// waitingDraftLoads reports whether a waiting draft may load now.
func (m *Model) waitingDraftLoads() bool {
	return m.mode == ModeChat && m.editor.Empty() && !m.op.busy() && m.commandPrompt == nil
}

// externalPromptLabels are the full, short and narrowest labels of the row
// above the composer: where a marked draft came from, or why a pending one
// waits. The narrowest fits the minimum width, so the states stay apart there
// too. All are "" when no row shows.
func (m *Model) externalPromptLabels() (label, short, floor string) {
	p := m.externalPrompt
	switch {
	case p.marked:
		return "Prompt from an external link", "Link draft", "Link draft"
	case p.pending == "" || m.mode != ModeChat || m.waitingDraftLoads():
		return "", "", ""
	}
	return "The link's prompt loads once the composer is empty and Bits is idle", "Link draft waiting", "Link: wait"
}

// externalPromptView is the row above the composer for an external draft, or
// "" when there is none. For a marked draft it counts the rows scrolled out
// of view above and below, so none can hide unnoticed.
//
// The row is built from whole parts in priority order: the label, the counts,
// then the advice. A part that does not fit is dropped rather than cut, and a
// narrow row trades the full label and counts for short ones, then the counts
// for an arrow in the indent, before it falls back to the narrowest label,
// which always fits. Even "Link draft ↓" is wider than the minimum width
// leaves.
func (m *Model) externalPromptView() string {
	label, short, floor := m.externalPromptLabels()
	if label == "" {
		return ""
	}
	var above, below int
	if m.externalPrompt.marked {
		above, below = m.editor.RowsAbove(), m.editor.RowsBelow()
	}
	var cue string
	switch {
	case above > 0 && below > 0:
		cue = "↕"
	case above > 0:
		cue = "↑"
	case below > 0:
		cue = "↓"
	}
	var more, compact string
	for _, hidden := range []struct {
		arrow, where string
		rows         int
	}{{"↑", "above", above}, {"↓", "below", below}} {
		switch {
		case hidden.rows == 1:
			more += fmt.Sprintf(" · %s 1 line %s", hidden.arrow, hidden.where)
		case hidden.rows > 1:
			more += fmt.Sprintf(" · %s %d lines %s", hidden.arrow, hidden.rows, hidden.where)
		}
		if hidden.rows > 0 {
			compact += fmt.Sprintf(" %s%d", hidden.arrow, hidden.rows)
		}
	}
	const review = " · review before pressing Enter"
	width, indent := m.lowerPaneText()
	room := max(1, width-indent)
	fits := func(parts ...string) bool { return ansi.StringWidth(strings.Join(parts, "")) <= room }
	gutter := strings.Repeat(" ", indent)
	var row string
	switch {
	case fits("!  ", label, more):
		// The advice is about the composer's Enter: a prompt holding the
		// keyboard, such as a docked card, takes Enter for itself.
		if m.externalPrompt.marked && m.focus() == focusEditor && fits("!  ", label, more, review) {
			more += review
		}
		row = m.terminal.styles.Chat.NoticeWarn.Render("!") + "  " + m.terminal.styles.Chat.NoticeText.Render(label) + m.terminal.styles.Text.Tertiary.Render(more)
	case fits(short, compact):
		row = m.terminal.styles.Chat.NoticeWarn.Render(short) + m.terminal.styles.Text.Tertiary.Render(compact)
	case cue != "" && indent >= 2:
		gutter = m.terminal.styles.Text.Tertiary.Render(cue) + strings.Repeat(" ", indent-1)
		row = m.terminal.styles.Chat.NoticeWarn.Render(floor)
	default:
		row = m.terminal.styles.Chat.NoticeWarn.Render(floor)
	}
	return gutter + ansi.Truncate(row, room, "…")
}
