package tui

import (
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/datadog-labs/bits-cli/internal/tui/editor"
)

// externalPrompt is a draft that came from outside Bits, such as a deep link.
// While it is marked, a warning shows above the composer and Enter sends the
// draft as text: whoever wrote the link must not run a command through it.
// Edits keep the mark; only an empty composer clears it.
type externalPrompt struct {
	pending string // the draft, until chat is laid out to show it
	marked  bool
}

// syncExternalPrompt fills the composer with the pending draft once chat
// shows, which after a startup login is the handoff, and clears the mark once
// the composer is empty.
//
// A draft taller than the composer opens at its head, where a reviewer starts.
//
// NOTE: the composer caps its content in wrapped rows as it does a paste, so
// a prompt that wraps to very many rows in a narrow terminal may be cut.
func (m *Model) syncExternalPrompt() tea.Cmd {
	p := &m.externalPrompt
	if p.pending != "" && m.mode == ModeChat {
		cmd := m.editor.LoadDraftForReview(editor.HistoryEntry{Text: p.pending})
		p.pending, p.marked = "", true
		return cmd
	}
	if m.editor.Value() == "" {
		p.marked = false
	}
	return nil
}

// externalPromptWarnings are the warning's wordings, longest first. The
// narrowest still says the draft came from a link, which a truncated longer
// one would cut.
var externalPromptWarnings = []struct{ label, hint string }{
	{"Prompt from an external link", " · review before pressing Enter"},
	{"Prompt from an external link", ""},
	{"From a link", ""},
}

// externalPromptView is the warning row above a marked draft, aligned with
// the footer, or "" when there is none. It uses the longest wording that fits.
func (m *Model) externalPromptView() string {
	if !m.externalPrompt.marked {
		return ""
	}
	width, indent := m.lowerPaneText()
	var row string
	for _, w := range externalPromptWarnings {
		row = m.terminal.styles.Chat.NoticeWarn.Render("!") + "  " + m.terminal.styles.Chat.NoticeText.Render(w.label) +
			m.terminal.styles.Text.Tertiary.Render(w.hint)
		if lipgloss.Width(row) <= width-indent {
			break
		}
	}
	return strings.Repeat(" ", indent) + ansi.Truncate(row, max(1, width-indent), "…")
}
