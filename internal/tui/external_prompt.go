package tui

import (
	"strconv"
	"strings"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/datadog-labs/bits-cli/internal/tui/editor"
)

// externalPromptCountRunes is the length past which the warning counts the
// draft, since a long prompt hides most of its text below the composer.
const externalPromptCountRunes = 1000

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
// NOTE: the composer caps its content as it does a paste, so a prompt of very
// many lines may be cut; the warning counts what the composer holds.
func (m *Model) syncExternalPrompt() tea.Cmd {
	p := &m.externalPrompt
	if p.pending != "" && m.mode == ModeChat {
		cmd := m.editor.LoadDraft(editor.HistoryEntry{Text: p.pending})
		p.pending, p.marked = "", true
		return cmd
	}
	if m.editor.Value() == "" {
		p.marked = false
	}
	return nil
}

// externalPromptView is the warning row above a marked draft, aligned with
// the footer, or "" when there is none.
func (m *Model) externalPromptView() string {
	if !m.externalPrompt.marked {
		return ""
	}
	text := "Prompt from an external link"
	if n := utf8.RuneCountInString(m.editor.Value()); n > externalPromptCountRunes {
		text += " · " + strconv.Itoa(n) + " characters"
	}
	width, indent := m.lowerPaneText()
	row := m.styles.Chat.NoticeWarn.Render("!") + "  " + m.styles.Chat.NoticeText.Render(text)
	return strings.Repeat(" ", indent) + ansi.Truncate(row, max(1, width-indent), "…")
}
