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

// WidgetAction is what a click on a widget does.
type WidgetAction uint8

const (
	WidgetNone         WidgetAction = iota
	WidgetWeb                       // open the web sandbox
	WidgetConversation              // open the conversation in Datadog
)

// widgetSuffix shows the action attached to the title.
var widgetSuffix = map[WidgetAction]string{
	WidgetWeb:          " ↗",
	WidgetConversation: " · Open conversation ↗",
}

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
	Hidden  bool
}

// animated reports whether the view depends on the frame counter.
func (v WidgetView) animated() bool { return v.Loading != "" }

// hasHeader reports whether Bits draws its own title row above the widget. A
// painted local app or an untitled loading spinner has no header row.
func (v WidgetView) hasHeader() bool {
	return v.Title != "" || v.Action != WidgetNone
}

func renderWidgetView(v WidgetView, c renderContext) string {
	width := max(1, c.width)
	var lines []string
	if v.hasHeader() {
		lines = append(lines, widgetHeader(v, width, c))
	}
	lines = append(lines, widgetBox(v, width)...)
	if v.Loading != "" {
		glyph, style := statusGlyph(agent.ToolRunning, c.sty, c.frame)
		lines = append(lines, ansi.Truncate(widgetTitlePad+style.UnsetBackground().Render(glyph)+" "+c.sty.Meta.Render(v.Loading), width, "…"))
	}
	if v.Note != "" {
		lines = append(lines, ansi.Truncate(widgetTitlePad+c.sty.Meta.Render(escape.SingleLine(v.Note)), width, "…"))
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

// widgetBox draws the painted image aligned with markdown's left indent.
func widgetBox(v WidgetView, width int) []string {
	img := v.Image
	img.Columns = min(img.Columns, width)
	if img.Rows <= 0 || img.ID == 0 {
		return nil
	}
	pad := strings.Repeat(" ", widgetLeft(width, img.Columns))
	plain := lipgloss.NewStyle()
	rows := make([]string, img.Rows)
	for y := range rows {
		rows[y] = pad + img.Row(y, 0, img.Columns, plain)
	}
	return rows
}
