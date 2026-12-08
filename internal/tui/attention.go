package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/tui/cards"
	"github.com/datadog-labs/bits-cli/internal/tui/chat"
	"github.com/datadog-labs/bits-cli/internal/tui/conversations"
	"github.com/datadog-labs/bits-cli/internal/tui/escape"
	"github.com/datadog-labs/bits-cli/internal/tui/styles"
)

const (
	// attentionRows caps the visible window; more items scroll within it.
	attentionRows = 5
	// attentionLimit is the most items fetched from the single-page sources.
	attentionLimit = 20
)

const (
	attentionTitle = "Jump to"
	attentionHint  = " ↑/↓ browse · enter to inspect · start typing for a new conversation "
)

// attention lists live incidents and recently alerting monitors below the
// resume offer. Resume holds focus by default; moving down past it (or
// pressing tab) moves the cursor here.
type attention struct {
	items    []agent.AttentionItem
	selected int
	top      int
	focused  bool
	task     task
	now      func() time.Time
}

func (a *attention) set(result agent.Attention) {
	a.items = result.Items
	a.selected, a.top, a.focused = 0, 0, false
}

func (a *attention) empty() bool { return len(a.items) == 0 }

func (a *attention) move(delta, visible int) {
	if a.empty() || visible < 1 {
		return
	}
	a.selected = min(max(a.selected+delta, 0), len(a.items)-1)
	a.top = a.window(visible)
}

func (a *attention) window(visible int) int {
	top := min(a.top, max(0, len(a.items)-visible))
	start, _ := conversations.WindowBounds(len(a.items), a.selected, top, visible)
	return start
}

// blockHeight is the list's height for rows: a title, a blank row, the visible
// rows separated by blanks, and a scroll indicator when more items exist.
func (a *attention) blockHeight(rows int) int {
	height := 2*rows + 1
	if len(a.items) > rows {
		height++
	}
	return height
}

// view renders exactly blockHeight(rows) rows, none wider than width, with
// row selected marked when focused. When showTabHint is true, a muted "Tab"
// hint sits beside the heading to show how to switch sections.
func (a *attention) view(theme styles.Theme, width, rows int, focused bool, showTabHint bool) string {
	heading := theme.Text.Primary.Bold(true).Render(attentionTitle)
	if showTabHint {
		heading += "  " + theme.Text.Tertiary.Render("Tab")
	}
	lines := []string{ansi.Truncate(heading, width, "…"), ""}
	visible := min(rows, len(a.items))
	top := a.window(visible)
	for i := top; i < top+visible; i++ {
		if i > top {
			lines = append(lines, "")
		}
		lines = append(lines, a.row(theme, width, a.items[i], focused && i == a.selected))
	}
	if len(a.items) > visible {
		lines = append(lines, scrollIndicator(theme, width, len(a.items), top, visible))
	}
	return strings.Join(lines, "\n")
}

// row renders one Jump to item: marker, colored status pill, truncated title,
// and right-aligned "Incident IR-2 · SEV-2 · 15h" / "Monitor · P2 · 16h" aside.
func (a *attention) row(theme styles.Theme, width int, item agent.AttentionItem, selected bool) string {
	marker, titleStyle := theme.Selector.Marker, theme.Text.Secondary
	asideStyle := theme.Text.Tertiary
	if selected {
		marker, titleStyle = theme.Selector.SelectedMarker, theme.Selector.Selected
		asideStyle = asideStyle.Foreground(titleStyle.GetForeground())
	}

	pillStyle := theme.Card.WarnPill
	if attentionAlert(item) {
		pillStyle = theme.Card.AlertPill
	}
	status := strings.ToUpper(escape.SingleLine(item.Status))
	if status == "" {
		status = "LIVE"
	}
	prefix := titleStyle.Render(marker) + pillStyle.Render(fmt.Sprintf("%-6s", status)) + "  "

	title := escape.SingleLine(item.Title)
	aside := a.aside(item)
	prefixWidth := ansi.StringWidth(prefix)
	asideWidth := ansi.StringWidth(aside)
	titleWidth := width - prefixWidth - asideWidth - resumeColumnGap
	if titleWidth >= resumeMinTitleWidth {
		title = ansi.Truncate(title, titleWidth, "…")
		gap := max(resumeColumnGap, width-prefixWidth-ansi.StringWidth(title)-asideWidth)
		return prefix + titleStyle.Render(title) + strings.Repeat(" ", gap) + asideStyle.Render(aside)
	}
	// Narrow terminal: drop the aside so the status pill and title stay readable.
	return ansi.Truncate(prefix+titleStyle.Render(title), width, "…")
}

// attentionAlert reports whether an item merits the red alert pill rather than
// the amber warning pill.
func attentionAlert(item agent.AttentionItem) bool {
	switch item.Kind {
	case agent.AttentionIncident:
		if strings.EqualFold(item.Status, "stable") {
			return false
		}
		return item.Level == "" || item.Level == "SEV-0" || item.Level == "SEV-1" || item.Level == "SEV-2"
	case agent.AttentionMonitor:
		return item.Level == "" || item.Level == "P1" || item.Level == "P2"
	}
	return false
}

func attentionPrefix(item agent.AttentionItem) string {
	switch item.Kind {
	case agent.AttentionIncident:
		return "Incident IR-" + item.Key
	case agent.AttentionMonitor:
		return "Monitor"
	}
	return ""
}

// aside is "Incident IR-2 · SEV-2 · 15h" for an incident, "Monitor · P2 · 16h"
// for a monitor.
func (a *attention) aside(item agent.AttentionItem) string {
	parts := []string{attentionPrefix(item)}
	if level := escape.SingleLine(item.Level); level != "" {
		parts = append(parts, level)
	}
	if !item.Since.IsZero() {
		parts = append(parts, cards.Elapsed(a.now().Sub(item.Since)))
	}
	return strings.Join(parts, " · ")
}

func attentionRef(item agent.AttentionItem) cards.Ref {
	switch item.Kind {
	case agent.AttentionIncident:
		return cards.Ref{Kind: cards.Incident, Key: item.Key}
	case agent.AttentionMonitor:
		return cards.Ref{Kind: cards.Monitor, Key: item.Key}
	}
	return cards.Ref{}
}

// openAttention opens the selected incident or monitor's entity card above the
// composer so the user can inspect it, read messages, or start a conversation
// with it attached.
func (m *Model) openAttention(item agent.AttentionItem) tea.Cmd {
	return m.openEntityCard(chat.LinkHit{Ref: attentionRef(item)})
}

type attentionMsg struct {
	generation uint64
	result     agent.Attention
	err        error
}

// fetchAttention runs beside fetchRecentConversations and, like it, clears
// the list, never claims engine state, and drops a superseded result.
func (m *Model) fetchAttention() tea.Cmd {
	if m.engine == nil {
		return nil
	}
	m.attention.set(agent.Attention{})
	ctx, generation := m.attention.task.start(context.Background(), historyLoadTimeout)
	engine, now := m.engine, m.attention.now()
	return func() tea.Msg {
		result, err := engine.Attention(ctx, attentionLimit, now)
		return attentionMsg{generation: generation, result: result, err: err}
	}
}

func (m *Model) applyAttention(msg attentionMsg) {
	if msg.generation != m.attention.task.gen {
		return
	}
	m.attention.task.done()
	// The user never asked for this, so failures stay silent.
	if msg.err != nil {
		return
	}
	m.attention.set(msg.result)
}
