package tui

import (
	"fmt"
	"strings"

	"charm.land/bubbles/v2/textarea"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/datadog-labs/bits-cli/internal/tui/chat"
	"github.com/datadog-labs/bits-cli/internal/tui/editor"
)

// externalPrompt is a draft that came from outside Bits, such as a deep link.
// While it is marked, a warning shows above the composer and Enter sends the
// draft as text: whoever wrote the link must not run a command through it.
// Edits keep the mark; only an empty composer clears it.
type externalPrompt struct {
	pending string // the draft, until chat is laid out to show it
	marked  bool
	// refusedWidth is the terminal width at which the composer last could not
	// hold the pending draft, or 0.
	refusedWidth int
}

// warningRows is the height of externalPromptView, which truncates to a row.
const warningRows = 1

// syncExternalPrompt fills the composer with the pending draft once chat
// shows, which after a startup login is the handoff, and clears the mark once
// the composer is empty. The draft opens at its start, so it reads from the
// top.
//
// The composer caps its rows, so a draft it cannot hold whole stays pending
// rather than load cut: the user would review and send a different prompt.
// Only a width change can make it fit, and probing a long draft takes
// milliseconds, so it is retried only then, and only into an empty composer so
// that it never replaces what the user typed or attached.
func (m *Model) syncExternalPrompt() tea.Cmd {
	p := &m.externalPrompt
	retry := p.refusedWidth == 0 || (m.terminal.width != p.refusedWidth && m.editor.Empty())
	if p.pending != "" && m.mode == ModeChat && retry {
		if !m.editor.Fits(p.pending) {
			first := p.refusedWidth == 0
			p.refusedWidth = m.terminal.width
			if first {
				return m.postNotice(notice(chat.NoticeWarn, nil, "The link's prompt is too long to show and was not loaded."))
			}
			return nil
		}
		cmd := m.editor.LoadDraft(editor.HistoryEntry{Text: p.pending, Caret: &textarea.Position{}})
		*p = externalPrompt{marked: true}
		return cmd
	}
	if m.editor.Value() == "" {
		p.marked = false
	}
	return nil
}

// externalPromptView is the warning row above a marked draft, aligned with
// the footer, or "" when there is none. It counts the draft's rows scrolled
// out of view above and below, so none can hide unnoticed.
//
// The row is built from whole parts in priority order: where the draft came
// from, the counts, then the advice. A part that does not fit is dropped
// rather than cut, and a narrow row trades the full label and counts for
// short ones, then the counts for an arrow in the indent, before it gives up
// the cue. Even "Link draft ↓" is wider than the minimum width leaves.
func (m *Model) externalPromptView() string {
	if !m.externalPrompt.marked {
		return ""
	}
	above, below := m.editor.RowsAbove(), m.editor.RowsBelow()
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
	const (
		label  = "Prompt from an external link"
		short  = "Link draft"
		review = " · review before pressing Enter"
	)
	width, indent := m.lowerPaneText()
	room := max(1, width-indent)
	fits := func(parts ...string) bool { return ansi.StringWidth(strings.Join(parts, "")) <= room }
	gutter := strings.Repeat(" ", indent)
	var row string
	switch {
	case fits("!  ", label, more):
		// The advice is about the composer's Enter: a prompt holding the
		// keyboard, such as a docked card, takes Enter for itself.
		if m.focus() == focusEditor && fits("!  ", label, more, review) {
			more += review
		}
		row = m.terminal.styles.Chat.NoticeWarn.Render("!") + "  " + m.terminal.styles.Chat.NoticeText.Render(label) + m.terminal.styles.Text.Tertiary.Render(more)
	case fits(short, compact):
		row = m.terminal.styles.Chat.NoticeWarn.Render(short) + m.terminal.styles.Text.Tertiary.Render(compact)
	case cue != "" && indent >= 2:
		gutter = m.terminal.styles.Text.Tertiary.Render(cue) + strings.Repeat(" ", indent-1)
		row = m.terminal.styles.Chat.NoticeWarn.Render(short)
	default:
		row = m.terminal.styles.Chat.NoticeWarn.Render(short)
	}
	return gutter + ansi.Truncate(row, room, "…")
}
