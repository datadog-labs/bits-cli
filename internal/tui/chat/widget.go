package chat

import (
	"cmp"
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
	WidgetRetry                     // retry a failed preview
	WidgetWeb                       // open the web sandbox
	WidgetConversation              // open the conversation in Datadog
)

// widgetSuffix shows the action attached to the title.
var widgetSuffix = map[WidgetAction]string{
	WidgetRetry:        " · Retry",
	WidgetWeb:          " ↗",
	WidgetConversation: " · " + conversationLinkLabel,
}

const conversationLinkLabel = "Open conversation ↗"

// WidgetView is what the transcript draws for an app block. The tui decides
// it from the app, capabilities and operation state; the list only renders it.
type WidgetView struct {
	Title string
	// Image reserves a box Rows tall and Columns wide, aligned with the
	// markdown around it, when Rows > 0, and paints the picture once ID > 0.
	Image   graphics.Image
	Loading string // spinner label: a badge over the box, or a line without one
	Note    string // one muted line, such as a failure reason
	Action  WidgetAction
	Link    WidgetAction // a separately labeled link below the card
	Hidden  bool
}

// animated reports whether the view depends on the frame counter.
func (v WidgetView) animated() bool { return v.Loading != "" }

// hasHeader reports whether Bits draws its own title row above the widget. A
// painted widget without a title or an action has its own chrome.
func (v WidgetView) hasHeader() bool {
	return v.Image.Rows == 0 || v.Loading != "" || v.Title != "" || v.Action != WidgetNone
}

func (v WidgetView) actionAt(row, height int) WidgetAction {
	if v.Link != WidgetNone && row == height-1 {
		return v.Link
	}
	return v.Action
}

func renderWidgetView(v WidgetView, c renderContext) string {
	width := max(1, c.width)
	var lines []string
	if v.hasHeader() {
		lines = append(lines, widgetHeader(v, width, c))
	}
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

// widgetHeader is the title row: when an image box sits below it, it shares
// the box's left margin and width so title and image read as one card;
// without a box it spans the transcript with markdown's left indent.
func widgetHeader(v WidgetView, width int, c renderContext) string {
	title := c.sty.ToolName.Background(c.sty.WidgetBox.GetBackground())
	if v.Action != WidgetNone {
		title = title.Foreground(c.sty.MarkdownLink)
	}
	suffix := widgetSuffix[v.Action]
	name := title.Render(cmp.Or(escape.SingleLine(v.Title), "Datadog view"))
	left, barWidth := 0, width
	if v.Image.Rows > 0 && v.Image.Columns > 0 {
		barWidth = min(v.Image.Columns, width)
		left = widgetLeft(width, barWidth)
	}
	pad := widgetTitlePad
	if barWidth <= len(pad) {
		pad = ""
	}
	head := c.sty.WidgetBox.Render(pad) +
		textwrap.Fit(barWidth-len(pad), name, "", title.Render(suffix), textwrap.CutRight)
	if fill := barWidth - lipgloss.Width(head); fill > 0 {
		head += c.sty.WidgetBox.Render(strings.Repeat(" ", fill))
	}
	return strings.Repeat(" ", left) + ansi.Truncate(head, barWidth, "")
}

// widgetLeft aligns a widget image with markdown's left indent when room
// allows, and centers it when the transcript is too narrow for even margins.
func widgetLeft(width, columns int) int {
	if width-columns >= 2*len(widgetTitlePad) {
		return len(widgetTitlePad)
	}
	return max(0, (width-columns)/2)
}

// widgetBox draws the image box, aligned with markdown: the card's surface
// until the pixels arrive, with the loading badge centered over it, then the
// picture alone on the transcript, which matches the surface the browser drew
// it on. It reports whether the badge fit.
func widgetBox(v WidgetView, width int, c renderContext) ([]string, bool) {
	img := v.Image
	img.Columns = min(img.Columns, width)
	if img.Rows <= 0 {
		return nil, false
	}
	left := widgetLeft(width, img.Columns)
	blank := func(n int) string { return strings.Repeat(" ", max(0, n)) }
	plain := lipgloss.NewStyle()
	// cells draws columns [from, to): blank margins around the box, and in it
	// the surface while loading, then the image.
	cells := func(y, from, to int) string {
		l, r := max(from, left), min(to, left+img.Columns)
		if l >= r {
			return blank(to - from)
		}
		mid := c.sty.WidgetBox.Render(blank(r - l))
		if img.ID != 0 {
			mid = img.Row(y, l-left, r-left, plain)
		}
		return blank(l-from) + mid + blank(to-r)
	}
	badge := widgetBadge(v.Loading, img.Columns, c)
	badgeWidth := 0
	if len(badge) > 0 {
		badgeWidth = lipgloss.Width(badge[0])
	}
	if len(badge) > img.Rows {
		badge = badge[1:2]
	}
	top, at := (img.Rows-len(badge))/2, left+(img.Columns-badgeWidth)/2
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
