package chat

import (
	"cmp"
	"slices"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/tui/escape"
	"github.com/datadog-labs/bits-cli/internal/tui/graphics"
	"github.com/datadog-labs/bits-cli/internal/tui/textwrap"
)

// WidgetAction is what a click on a widget or its separate web link does.
type WidgetAction uint8

const (
	WidgetNone         WidgetAction = iota
	WidgetOpen                      // open the interactive panel
	WidgetRetry                     // retry a failed preview
	WidgetWeb                       // open the web sandbox
	WidgetConversation              // open the conversation in Datadog
)

// widgetSuffix shows the action attached to the title.
var widgetSuffix = map[WidgetAction]string{
	WidgetOpen:         " ⧉",
	WidgetRetry:        " · Retry",
	WidgetWeb:          " ↗",
	WidgetConversation: " · " + conversationLinkLabel,
}

const conversationLinkLabel = "Open conversation ↗"

// WidgetView is one card the transcript draws for an app block. The tui decides
// the cards from the app, capabilities and operation state; the list only
// renders them. An empty slice in SetWidgetViews hides the block.
type WidgetView struct {
	Title string
	// Image reserves a full-width band Rows tall when Rows > 0, and paints the
	// picture, Columns wide and centered, once ID > 0.
	Image   graphics.Image
	Loading string // spinner label: a badge over the box, or a line without one
	Note    string // one muted line, such as a failure reason
	Action  WidgetAction
	Link    WidgetAction // a separately labeled link below the card
}

func widgetCardsAnimated(cards []WidgetView) bool {
	return slices.ContainsFunc(cards, func(v WidgetView) bool { return v.Loading != "" })
}

// widgetCardAt maps a block-local row to the card it falls on, returning its
// action, card index, and card row span [start, start+height). Blank separator
// rows between stacked cards return WidgetNone.
func widgetCardAt(cards []WidgetView, row, width int) (action WidgetAction, index, start, height int) {
	pos := 0
	for i, card := range cards {
		h := card.height(width)
		if row < pos+h {
			return card.actionAt(row-pos, h), i, pos, h
		}
		pos += h
		if i < len(cards)-1 {
			if row == pos {
				return WidgetNone, 0, 0, 0
			}
			pos++
		}
	}
	return WidgetNone, 0, 0, 0
}

func (v WidgetView) actionAt(row, height int) WidgetAction {
	if v.Link != WidgetNone && row == height-1 {
		return v.Link
	}
	return v.Action
}

func (v WidgetView) height(width int) int {
	h := 1 + max(0, v.Image.Rows)
	badged := v.Image.Rows > 0 && v.Loading != "" && max(1, width) >= 3
	if v.Loading != "" && !badged {
		h++
	}
	if v.Note != "" {
		h++
	}
	if v.Link != WidgetNone {
		h++
	}
	return h
}

func renderWidgetViews(cards []WidgetView, c renderContext) string {
	parts := make([]string, len(cards))
	for i, card := range cards {
		parts[i] = renderWidgetView(card, c)
	}
	return strings.Join(parts, "\n\n")
}

func renderWidgetView(v WidgetView, c renderContext) string {
	width := max(1, c.width)
	lines := []string{widgetHeader(v, width, c)}
	box, badged := widgetBox(v, width, c)
	lines = append(lines, box...)
	if v.Loading != "" && !badged {
		glyph, style := statusGlyph(agent.ToolRunning, c.sty, c.frame)
		lines = append(lines, ansi.Truncate(widgetTitlePad+style.UnsetBackground().Render(glyph)+" "+c.sty.Meta.Render(v.Loading), width, "…"))
	}
	if v.Note != "" {
		lines = append(lines, ansi.Truncate(widgetTitlePad+c.sty.Meta.Render(escape.SingleLine(v.Note)), width, "…"))
	}
	if v.Link != WidgetNone {
		label := "Open chart in Datadog ↗"
		if v.Link == WidgetConversation {
			label = conversationLinkLabel
		}
		lines = append(lines, ansi.Truncate(widgetTitlePad+c.sty.ToolName.Foreground(c.sty.MarkdownLink).Render(label), width, "…"))
	}
	return strings.Join(lines, "\n")
}

// widgetTitlePad indents the title, and the lines under it, like the
// markdown around them.
const widgetTitlePad = "  "

// widgetHeader is the title row: padded, on the band's surface across the
// full width, so title and image read as one card.
func widgetHeader(v WidgetView, width int, c renderContext) string {
	title := c.sty.ToolName.Background(c.sty.WidgetBox.GetBackground())
	if v.Action != WidgetNone {
		title = title.Foreground(c.sty.MarkdownLink)
	}
	suffix := widgetSuffix[v.Action]
	name := title.Render(cmp.Or(escape.SingleLine(v.Title), "Datadog view"))
	head := c.sty.WidgetBox.Render(widgetTitlePad) +
		textwrap.Fit(width-len(widgetTitlePad), name, "", title.Render(suffix), textwrap.CutRight)
	if fill := width - lipgloss.Width(head); fill > 0 {
		head += c.sty.WidgetBox.Render(strings.Repeat(" ", fill))
	}
	return ansi.Truncate(head, width, "")
}

// widgetBox draws a band across the full width, the image centered in it: an
// empty surface until the pixels arrive, and the loading badge spliced over
// the band's center cells. It reports whether the badge fit.
func widgetBox(v WidgetView, width int, c renderContext) ([]string, bool) {
	img := v.Image
	img.Columns = min(img.Columns, width)
	if img.Rows <= 0 {
		return nil, false
	}
	surface := func(n int) string {
		if n <= 0 {
			return ""
		}
		return c.sty.WidgetBox.Render(strings.Repeat(" ", n))
	}
	left := (width - img.Columns) / 2
	// cells draws band columns [from, to): the image where it lies, surface
	// around it.
	cells := func(y, from, to int) string {
		l, r := max(from, left), min(to, left+img.Columns)
		if img.ID == 0 || l >= r {
			return surface(to - from)
		}
		return surface(l-from) + img.Row(y, l-left, r-left, c.sty.WidgetBox) + surface(to-r)
	}
	badge := widgetBadge(v.Loading, width, c)
	badgeWidth := 0
	if len(badge) > 0 {
		badgeWidth = lipgloss.Width(badge[0])
	}
	if len(badge) > img.Rows {
		badge = badge[1:2]
	}
	top, at := (img.Rows-len(badge))/2, (width-badgeWidth)/2
	rows := make([]string, img.Rows)
	for y := range rows {
		if b := y - top; b >= 0 && b < len(badge) {
			rows[y] = cells(y, 0, at) + badge[b] + cells(y, at+badgeWidth, width)
			continue
		}
		rows[y] = cells(y, 0, width)
	}
	return rows, len(badge) > 0
}

// widgetBadge is the running pill padded by a blank row above and below. A
// box too narrow for the label keeps the spinner alone.
func widgetBadge(label string, columns int, c renderContext) []string {
	if label == "" {
		return nil
	}
	glyph, style := statusGlyph(agent.ToolRunning, c.sty, c.frame)
	middle := style.Render("  " + glyph + "  " + label + "  ")
	if lipgloss.Width(middle) > columns {
		middle = style.Render(" " + glyph + " ")
	}
	if lipgloss.Width(middle) > columns {
		return nil
	}
	blank := style.Render(strings.Repeat(" ", lipgloss.Width(middle)))
	return []string{blank, middle, blank}
}
