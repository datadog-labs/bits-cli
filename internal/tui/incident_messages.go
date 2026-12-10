package tui

import (
	"context"
	"math"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tui/cards"
	"github.com/datadog-labs/bits-cli/internal/tui/components"
	"github.com/datadog-labs/bits-cli/internal/tui/escape"
	"github.com/datadog-labs/bits-cli/internal/tui/textwrap"
)

// incidentMessages is the messages of an incident's timeline, such as its
// Slack channel's, as its card shows them in place of the card.
type incidentMessages struct {
	reply  *incidentMessagesMsg // nil while reading
	window components.Window    // the rows the last layout showed
	// body is the messages drawn at bodyWidth, kept because rendering their
	// markdown on every frame is slow.
	body      string
	bodyWidth int
}

type incidentMessagesMsg struct {
	gen      uint64
	messages []assistant.IncidentMessage
	err      error
}

// showIncidentMessages shows the messages of the card's incident on the card
// and reads them.
func (m *Model) showIncidentMessages() tea.Cmd {
	c := &m.entityCard
	c.markdown.SetLinks(m.links())
	c.page.messages = &incidentMessages{}
	c.controls.Selected = cards.Control{Role: cards.Buttons}
	ctx, gen := c.detailsTask.start(context.Background(), entityLookupTimeout)
	catalog, id := m.catalog, c.page.shown().Ref.Key
	return func() tea.Msg {
		if catalog == nil {
			return incidentMessagesMsg{gen: gen, err: errEntityLookupUnavailable}
		}
		messages, err := catalog.IncidentMessages(ctx, id)
		return incidentMessagesMsg{gen: gen, messages: messages, err: err}
	}
}

// applyMessages shows a read's result on the messages that asked for it.
func (c *entityCard) applyMessages(msg incidentMessagesMsg) {
	if msg.gen != c.detailsTask.gen || !c.open() || c.page.messages == nil {
		return
	}
	c.detailsTask.done()
	// The panel clamps the offset, so the messages open on the latest.
	c.page.messages.reply, c.page.messages.window.Offset = &msg, math.MaxInt
}

// closeMessages shows the card again.
func (c *entityCard) closeMessages() {
	c.detailsTask.stop()
	c.page.messages = nil
	c.controls.Selected = cards.Control{Role: cards.Buttons}
}

// messagesScroll reports how many rows msg scrolls the messages shown in
// window: the wheel, as on an approval, and a page per pgup or pgdown. A
// window that showed no page, such as while the card shows its title alone,
// does not scroll.
func messagesScroll(msg tea.Msg, window components.Window) (int, bool) {
	if window.Page == 0 {
		return 0, false
	}
	switch msg := msg.(type) {
	case tea.MouseWheelMsg:
		rows := wheelDirection(msg.Button) * mouseWheelDelta
		return rows, rows != 0
	case tea.KeyPressMsg:
		switch msg.String() {
		case "pgup":
			return -window.PageSize(), true
		case "pgdown":
			return window.PageSize(), true
		}
	}
	return 0, false
}

// messagesBody draws the messages in width cells, each under its author and
// when it was posted: the time alone on now's day, else the day too.
// NOTE: the drawn messages keep the day they were drawn on; a card left open
// past midnight shows yesterday's times without their day.
// NOTE: links and tags draw as in the answer, but the card presses only its
// own controls: a link opens with the terminal's own click, a tag not at all.
func (c *entityCard) messagesBody(v *incidentMessages, width int, now time.Time) string {
	// Every row fits width: the panel counts the body's rows before its frame
	// would wrap a longer one.
	sty := c.theme.Card
	switch r := v.reply; {
	case r == nil:
		return sty.Muted.Render(textwrap.CutRight("Reading messages…", width))
	case r.err != nil:
		return sty.Warn.Render(textwrap.CutRight("Could not read the messages.", width))
	case len(r.messages) == 0:
		return sty.Muted.Render(textwrap.CutRight("No messages yet.", width))
	}
	if v.body != "" && v.bodyWidth == width {
		return v.body
	}
	parts := make([]string, len(v.reply.messages))
	for i, message := range v.reply.messages {
		at := message.At.In(now.Location())
		layout := "Jan 2 15:04"
		if sameDay(at, now) {
			layout = "15:04"
		}
		// A long name is cut before the time.
		var author string
		if message.Author != "" {
			author = sty.Plain.Bold(true).Render(escape.SingleLine(message.Author))
		}
		head := textwrap.Fit(width, author, sty.Muted.Render(" · "), sty.Muted.Render(at.Format(layout)), textwrap.CutRight)
		// Each message renders alone, so one that leaves a fence open cannot
		// swallow the next.
		text := strings.TrimRight(c.markdown.Render(message.Text, width, c.chat), "\n ")
		parts[i] = head + "\n" + text
	}
	v.body, v.bodyWidth = strings.Join(parts, "\n\n"), width
	return v.body
}

func sameDay(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.Date()
	return ay == by && am == bm && ad == bd
}
