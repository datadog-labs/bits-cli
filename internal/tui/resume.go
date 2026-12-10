package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tui/conversations"
	"github.com/datadog-labs/bits-cli/internal/tui/styles"
)

// resumeMaxRows caps the visible offer, not the list of conversations that can
// be browsed. Shorter terminals show fewer rows.
const resumeMaxRows = 12

const (
	resumeTitle     = "Resume from a recent conversation with Bits?"
	resumeHint      = " ↑/↓ browse · start typing for a new conversation "
	resumeLoading   = "Loading conversations…"
	resumeColumnGap = 2

	// Narrower than this a title truncates to noise, so the row shows only its
	// timestamp. Eight still leaves a word or two beside the ellipsis.
	resumeMinTitleWidth = 8
)

// resumeBlockHeight is the block's height for the given row count: a title, a
// blank row, the rows separated by blanks, the scroll indicator, and the hint.
func resumeBlockHeight(rows int) int { return 2*rows + 3 }

// resume is the startup conversation offer. It owns its list read, the
// selection and a scroll hint; visibility is the caller's decision.
type resume struct {
	conversations []assistant.ConversationSummary

	selected int

	// top is a hint that window() refines, never the rendered window itself.
	top int

	// task is the list read; while it runs the offer shows a loading row.
	task task
	// epoch is the conversation the list was read for, once started is set.
	epoch   uint64
	started bool
	frame   int // activity frame for the loading row

	now func() time.Time
}

// setConversations replaces the offer, returning to the first row. It applies
// the same normalisation as the full picker, so "recent" means the same thing
// in both places whatever order the backend answered in.
func (r *resume) setConversations(summaries []assistant.ConversationSummary) {
	r.conversations = conversations.Ordered(summaries)
	r.reset()
}

func (r *resume) reset() { r.selected, r.top = 0, 0 }

func (r *resume) selectLast(visible int) {
	if len(r.conversations) == 0 {
		r.reset()
		return
	}
	r.selected = len(r.conversations) - 1
	r.top = r.window(visible)
}

func (r *resume) empty() bool { return len(r.conversations) == 0 }

func (r *resume) loading() bool { return r.task.running() }

// rows is how many rows the block has to show: one loading row while the
// read runs, the conversations otherwise.
func (r *resume) rows() int {
	if r.loading() {
		return 1
	}
	return len(r.conversations)
}

// move walks the selection by delta, clamping at both ends, and slides the
// scroll hint so the selection stays inside the window.
func (r *resume) move(delta, visible int) {
	if r.empty() || visible < 1 {
		return
	}
	r.selected = min(max(r.selected+delta, 0), len(r.conversations)-1)
	r.top = r.window(visible)
}

// window is the index of the first rendered row for a window of visible rows.
// It is derived rather than stored: visible changes independently of the
// selection (a resize, an approval block docking), so every path that renders
// or measures the window must call this instead of reading r.top. A stored top
// goes stale in both directions — a grown window reads past the end of the
// slice, a shrunken one leaves the selection off-screen.
func (r *resume) window(visible int) int {
	// The offer fills the window even at the end; the picker's explicit pages
	// can instead leave a partial final page.
	top := min(r.top, max(0, len(r.conversations)-visible))
	start, _ := conversations.WindowBounds(len(r.conversations), r.selected, top, visible)
	return start
}

func (r *resume) selectedID() (string, bool) {
	if r.empty() || r.selected < 0 || r.selected >= len(r.conversations) {
		return "", false
	}
	return r.conversations[r.selected].ConversationID, true
}

// view renders exactly resumeBlockHeight(visible) rows, none wider than
// width, or "" when there is nothing to show.
func (r *resume) view(theme styles.Theme, width, visible int) string {
	return r.viewFocused(theme, width, visible, true, true)
}

// viewFocused is view with the selection unmarked while another list holds
// the cursor, and an optional trailing hint line.
func (r *resume) viewFocused(theme styles.Theme, width, visible int, focused, showHint bool) string {
	if r.rows() == 0 {
		return ""
	}
	lines := []string{
		ansi.Truncate(theme.Text.Primary.Bold(true).Render(resumeTitle), width, "…"),
		"",
	}
	if r.loading() {
		// The same row the /resume picker shows, and a blank indicator.
		label := conversations.LoadingLabel(theme, r.frame, resumeLoading)
		lines = append(lines, ansi.Truncate(theme.Selector.Marker+label, width, "…"), "")
	} else {
		visible = min(max(visible, 1), len(r.conversations))
		top := r.window(visible)
		for i := top; i < top+visible; i++ {
			if i > top {
				lines = append(lines, "")
			}
			lines = append(lines, r.row(theme, width, i, focused))
		}
		lines = append(lines, r.indicator(theme, width, visible))
	}
	if showHint {
		lines = append(lines, offerHint(theme, width, resumeHint))
	}
	return strings.Join(lines, "\n")
}

func (r *resume) row(theme styles.Theme, width, index int, focused bool) string {
	summary := r.conversations[index]
	return offerRow(theme, width, focused && index == r.selected, conversations.SafeTitle(summary),
		conversations.Activity(summary, r.now()))
}

// offerRow is a marker and title on the left with aside flushed right, padded
// so the whole row measures exactly width.
func offerRow(theme styles.Theme, width int, selected bool, title, aside string) string {
	// An unfocused title sits at the secondary level: the offer is an aside, so
	// only the focused row competes with the transcript for attention.
	marker, style := theme.Selector.Marker, theme.Text.Secondary
	asideStyle := theme.Text.Tertiary
	if selected {
		marker, style = theme.Selector.SelectedMarker, theme.Selector.Selected
		// The aside joins the title's accent, without taking its weight.
		asideStyle = asideStyle.Foreground(style.GetForeground())
	}
	left := ansi.StringWidth(marker)
	titleWidth := width - left - ansi.StringWidth(aside) - resumeColumnGap

	if titleWidth >= resumeMinTitleWidth {
		// Callers pass single-line titles.
		title = ansi.Truncate(title, titleWidth, "…")
	} else {
		title = ""
	}
	pad := max(1, width-left-ansi.StringWidth(title)-ansi.StringWidth(aside))
	row := style.Render(marker+title) + strings.Repeat(" ", pad) + asideStyle.Render(aside)
	return ansi.Truncate(row, width, "…")
}

// indicator reports what the window hides. The row is always present, blank
// when everything is visible, so scrolling never changes the block's height.
// It derives the window exactly as view does, so the counts can never describe
// a window that was not rendered.
func (r *resume) indicator(theme styles.Theme, width, visible int) string {
	return scrollIndicator(theme, width, len(r.conversations), r.window(visible), visible)
}

func scrollIndicator(theme styles.Theme, width, count, top, visible int) string {
	switch below, above := count-top-visible, top; {
	case below > 0:
		return ansi.Truncate(theme.Text.Tertiary.Render(fmt.Sprintf("↓ %d more below", below)), width, "…")
	case above > 0:
		return ansi.Truncate(theme.Text.Tertiary.Render(fmt.Sprintf("↑ %d more above", above)), width, "…")
	default:
		return ""
	}
}

// offerHint centres the key help between horizontal rules, dropping the rules
// when they would not fit.
func offerHint(theme styles.Theme, width int, label string) string {
	if ansi.StringWidth(label) >= width {
		return ansi.Truncate(theme.Text.Tertiary.Render(strings.TrimSpace(label)), width, "…")
	}
	remaining := width - ansi.StringWidth(label)
	left := remaining / 2
	return theme.Text.Tertiary.Render(
		strings.Repeat("─", left) + label + strings.Repeat("─", remaining-left))
}

type recentConversationsMsg struct {
	generation uint64
	result     agent.ConversationListResult
}

// syncResume reloads the offer once per conversation, as soon as a new one is
// empty and idle: at startup and after /new, never over a restored transcript.
func (m *Model) syncResume() tea.Cmd {
	if m.engine == nil || m.op.busy() || m.state.ConversationID != "" || len(m.state.Blocks) != 0 {
		return nil
	}
	if m.resume.started && m.resume.epoch == m.conversationEpoch {
		return nil
	}
	m.resume.epoch, m.resume.started = m.conversationEpoch, true
	return tea.Batch(m.fetchRecentConversations(), m.fetchAttention())
}

// fetchRecentConversations clears the offer and reloads it, as /resume does
// each time it opens. The read does not claim engine state, so it cannot fail
// the user's first turn with ErrOperationActive; a newer read or a stop drops
// its result.
func (m *Model) fetchRecentConversations() tea.Cmd {
	if m.engine == nil {
		return nil
	}
	m.resume.setConversations(nil)
	ctx, generation := m.resume.task.start(context.Background(), historyLoadTimeout)
	engine := m.engine
	return func() tea.Msg {
		// Match /resume's list: the visible row budget must not hide older
		// conversations from navigation.
		return recentConversationsMsg{generation: generation, result: engine.ListConversations(ctx, 0)}
	}
}

// applyRecentConversations installs the current read's result. A failed
// background read the user never asked for stays silent and hides the offer.
func (m *Model) applyRecentConversations(msg recentConversationsMsg) {
	if msg.generation != m.resume.task.gen {
		return
	}
	m.resume.task.done()
	if msg.result.Err == nil {
		m.resume.setConversations(msg.result.Conversations)
	}
}
