package tui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tui/cards"
	"github.com/datadog-labs/bits-cli/internal/tui/chat"
	"github.com/datadog-labs/bits-cli/internal/tui/conversations"
	"github.com/datadog-labs/bits-cli/internal/tui/escape"
	"github.com/datadog-labs/bits-cli/internal/tui/styles"
)

type attentionKind string

const (
	attentionIncident attentionKind = "incident"
	attentionMonitor  attentionKind = "monitor"
)

type attentionItem struct {
	kind   attentionKind
	key    string // incident public ID ("42") or monitor ID ("12345")
	title  string
	status string // active, stable, Alert
	level  string // SEV-n or P1..P5
	since  time.Time
}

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
	items    []attentionItem // active incidents, alerting monitors, then stable incidents
	selected int
	top      int
	focused  bool
	task     task
	now      func() time.Time
}

func (a *attention) set(items []attentionItem) {
	a.items = items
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
func (a *attention) row(theme styles.Theme, width int, item attentionItem, selected bool) string {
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
	status := strings.ToUpper(escape.SingleLine(item.status))
	if status == "" {
		status = "LIVE"
	}
	prefix := titleStyle.Render(marker) + pillStyle.Render(fmt.Sprintf("%-6s", status)) + "  "

	title := escape.SingleLine(item.title)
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
func attentionAlert(item attentionItem) bool {
	switch item.kind {
	case attentionIncident:
		if strings.EqualFold(item.status, "stable") {
			return false
		}
		return item.level == "" || item.level == "SEV-0" || item.level == "SEV-1" || item.level == "SEV-2"
	case attentionMonitor:
		return item.level == "" || item.level == "P1" || item.level == "P2"
	}
	return false
}

func attentionPrefix(item attentionItem) string {
	switch item.kind {
	case attentionIncident:
		return "Incident IR-" + item.key
	case attentionMonitor:
		return "Monitor"
	}
	return ""
}

// aside is "Incident IR-2 · SEV-2 · 15h" for an incident, "Monitor · P2 · 16h"
// for a monitor.
func (a *attention) aside(item attentionItem) string {
	parts := []string{attentionPrefix(item)}
	if level := escape.SingleLine(item.level); level != "" {
		parts = append(parts, level)
	}
	if !item.since.IsZero() {
		parts = append(parts, cards.Elapsed(a.now().Sub(item.since)))
	}
	return strings.Join(parts, " · ")
}

func attentionRef(item attentionItem) cards.Ref {
	switch item.kind {
	case attentionIncident:
		return cards.Ref{Kind: cards.Incident, Key: item.key}
	case attentionMonitor:
		return cards.Ref{Kind: cards.Monitor, Key: item.key}
	}
	return cards.Ref{}
}

// openAttention opens the selected incident or monitor's entity card above the
// composer so the user can inspect it, read messages, or start a conversation
// with it attached.
func (m *Model) openAttention(item attentionItem) tea.Cmd {
	return m.openEntityCard(chat.LinkHit{Ref: attentionRef(item)})
}

type attentionMsg struct {
	generation uint64
	items      []attentionItem
	err        error
}

// fetchAttention runs beside fetchRecentConversations and, like it, clears
// the list, never claims engine state, and drops a superseded result.
func (m *Model) fetchAttention() tea.Cmd {
	if m.attentionSource == nil {
		return nil
	}
	m.attention.set(nil)
	ctx, generation := m.attention.task.start(context.Background(), historyLoadTimeout)
	src, now := m.attentionSource, m.attention.now()
	return func() tea.Msg {
		items, err := loadAttention(ctx, src, attentionLimit, now)
		return attentionMsg{generation: generation, items: items, err: err}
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
	m.attention.set(msg.items)
}

// loadAttention lists up to limit live incidents and recently triggered
// alerting monitors for the current user. Only a missing identity fails it.
func loadAttention(ctx context.Context, src AttentionSource, limit int, now time.Time) ([]attentionItem, error) {
	if limit <= 0 {
		return nil, nil
	}

	// Start team discovery concurrently with CurrentUser; only the monitor
	// branch waits on it so a slow teams response cannot delay incidents.
	teamsCh := make(chan []string, 1)
	go func() {
		handles, err := src.UserTeamHandles(ctx)
		if err != nil {
			handles = nil
		}
		teamsCh <- handles
	}()

	user, err := src.CurrentUser(ctx)
	if err != nil {
		return nil, err
	}

	var (
		wg        sync.WaitGroup
		incidents []assistant.Incident
		monitors  []assistant.AlertingMonitor
	)
	// Each source is fetched independently; one's error must not hide the other.
	if user.Handle != "" {
		wg.Go(func() {
			var err error
			if incidents, err = src.ActiveIncidents(ctx, user.Handle, limit, now); err != nil {
				incidents = nil
			}
		})
	}
	wg.Go(func() {
		teams := <-teamsCh
		if user.Handle == "" && len(teams) == 0 {
			return
		}
		var err error
		if monitors, err = src.RecentAlertingMonitors(ctx, user.Handle, teams, limit); err != nil {
			monitors = nil
		}
	})
	wg.Wait()
	if err := ctx.Err(); err != nil && (errors.Is(err, context.Canceled) || (len(incidents) == 0 && len(monitors) == 0)) {
		return nil, err
	}

	var out []attentionItem
	for _, incident := range incidents {
		level := incident.Severity
		if level == "UNKNOWN" {
			level = ""
		}
		out = append(out, attentionItem{
			kind:   attentionIncident,
			key:    strconv.FormatInt(incident.PublicID, 10),
			title:  incident.Title,
			status: incident.State,
			level:  level,
			since:  incident.Created,
		})
	}
	for _, monitor := range monitors {
		var level string
		if monitor.Priority > 0 {
			level = "P" + strconv.Itoa(monitor.Priority)
		}
		out = append(out, attentionItem{
			kind:   attentionMonitor,
			key:    strconv.FormatInt(monitor.ID, 10),
			title:  monitor.Name,
			status: "Alert",
			level:  level,
			since:  monitor.Triggered,
		})
	}
	slices.SortStableFunc(out, func(a, b attentionItem) int {
		return cmp.Or(
			cmp.Compare(attentionBucket(a), attentionBucket(b)),
			cmp.Compare(attentionLevelRank(a.level), attentionLevelRank(b.level)),
			b.since.Compare(a.since),
		)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func attentionBucket(item attentionItem) int {
	switch item.kind {
	case attentionIncident:
		if strings.EqualFold(item.status, "stable") {
			return 2
		}
		return 0
	case attentionMonitor:
		return 1
	}
	return 3
}

func attentionLevelRank(level string) int {
	switch level {
	case "SEV-0":
		return 0
	case "SEV-1", "P1":
		return 1
	case "SEV-2", "P2":
		return 2
	case "SEV-3", "P3":
		return 3
	case "SEV-4", "P4":
		return 4
	case "SEV-5", "P5":
		return 5
	default:
		return 6
	}
}
