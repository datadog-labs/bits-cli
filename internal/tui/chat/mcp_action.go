package chat

import (
	"cmp"
	"fmt"
	"image"
	"net/url"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/tools/spec"
	"github.com/datadog-labs/bits-cli/internal/tui/components"
	"github.com/datadog-labs/bits-cli/internal/tui/escape"
	"github.com/datadog-labs/bits-cli/internal/tui/styles"
	"github.com/datadog-labs/bits-cli/internal/tui/textwrap"
)

const (
	mcpActionDraftHint  = "tab to choose"
	mcpActionWheelDelta = 3
)

type mcpActionButton uint8

const (
	mcpButtonOpenBrowser mcpActionButton = iota
	mcpButtonRetry
	mcpButtonCancel
)

// mcpActionPrompt asks the user to complete an external action (such as OAuth
// sign-in) and retry or cancel a paused MCP tool call.
type mcpActionPrompt struct {
	input    spec.MCPToolErrorInput
	details  spec.MCPToolErrorDetails
	loginURL string // resolved openable HTTPS login URL, if any
	detail   string // optional server display_content explanation
	openURL  func(string) tea.Cmd
	buttons  []mcpActionButton
	choices  components.ButtonRow[mcpActionButton]
	dismiss  image.Rectangle
	window   components.Window
	decision spec.MCPActionDecision
	panel    components.Panel
	theme    styles.Theme
}

var _ ToolPrompt = (*mcpActionPrompt)(nil)

func newMCPActionPrompt(call agent.ToolCall, host ToolPromptHost) ToolPrompt {
	input, err := spec.ParseMCPToolError(call.Input)
	if err != nil {
		return nil
	}
	details := input.Details()
	loginURL := details.ResolveLoginURL(host.WebOrigin)
	var buttons []mcpActionButton
	if loginURL != "" && host.OpenURL != nil {
		buttons = append(buttons, mcpButtonOpenBrowser)
	}
	buttons = append(buttons, mcpButtonRetry, mcpButtonCancel)
	p := &mcpActionPrompt{
		input:    input,
		details:  details,
		loginURL: loginURL,
		detail:   strings.TrimSpace(call.Detail),
		openURL:  host.OpenURL,
		buttons:  buttons,
	}
	p.choices.Selected = buttons[0]
	return p
}

func (p *mcpActionPrompt) Placement() components.Placement { return components.Docked }

func (p *mcpActionPrompt) PressableAt(pt image.Point) bool {
	return pt.In(p.dismiss) || p.choices.Covers(pt)
}

func (p *mcpActionPrompt) SetStyles(theme styles.Theme) {
	p.theme = theme
	p.panel.SetStyles(theme.Approval.Panel)
}

func (p *mcpActionPrompt) Result() (any, bool) {
	if p.decision == "" {
		return nil, false
	}
	return p.decision, true
}

func (p *mcpActionPrompt) Update(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case tea.MouseClickMsg:
		if msg.Button == tea.MouseLeft && image.Pt(msg.X, msg.Y).In(p.dismiss) {
			p.decision = spec.MCPActionCancel
			return nil, true
		}
		pressed, used := p.choices.Update(msg)
		if pressed {
			return p.activate(), true
		}
		return nil, used
	case tea.MouseWheelMsg:
		switch msg.Button {
		case tea.MouseWheelUp:
			p.window = p.window.Scrolled(-mcpActionWheelDelta)
		case tea.MouseWheelDown:
			p.window = p.window.Scrolled(mcpActionWheelDelta)
		default:
		}
		return nil, true
	case tea.KeyPressMsg:
		if pressed, used := p.choices.Update(msg); used {
			if pressed {
				return p.activate(), true
			}
			return nil, true
		}
		switch msg.String() {
		case "pgup":
			p.window = p.window.Scrolled(-p.window.PageSize())
		case "pgdown":
			p.window = p.window.Scrolled(p.window.PageSize())
		case "esc":
			p.decision = spec.MCPActionCancel
		default:
			return nil, false
		}
		return nil, true
	}
	return nil, false
}

func (p *mcpActionPrompt) activate() tea.Cmd {
	switch p.choices.Selected {
	case mcpButtonOpenBrowser:
		// Advance focus to Retry so pressing Enter after completing auth retries immediately.
		p.choices.Selected = mcpButtonRetry
		if p.openURL != nil && p.loginURL != "" {
			return p.openURL(p.loginURL)
		}
	case mcpButtonRetry:
		p.decision = spec.MCPActionRetry
	case mcpButtonCancel:
		p.decision = spec.MCPActionCancel
	}
	return nil
}

func (p *mcpActionPrompt) Layout(slot components.Slot) (string, bool) {
	width, focused := slot.Width, slot.Focused
	title := "Action Required"
	if slot.Waiting > 1 {
		title += " · " + strconv.Itoa(slot.Waiting) + " waiting"
	}
	header := fmt.Sprintf("Action required for %q", escape.Inline(p.input.ToolName))
	sty := p.theme.Approval
	renderBody := func(w int) string {
		var parts []string
		explanation := cmp.Or(p.detail, p.details.Message)
		if explanation != "" {
			parts = append(parts, textwrap.WrapProseText(w, escape.Multiline(explanation), sty.Detail))
		} else if reason := cmp.Or(p.details.Code, p.details.ErrorType); reason != "" {
			parts = append(parts, textwrap.WrapProseText(w, fmt.Sprintf("Reason: %s", escape.Inline(reason)), sty.Detail))
		}
		if p.loginURL != "" {
			// Show the parsed destination host clearly on one row so Panel's
			// height budget matches the rendered frame and long OAuth URLs
			// never hide the host; the OSC 8 destination keeps the full URL.
			label := formatLinkLabel(p.loginURL, max(1, w))
			link := ansi.SetHyperlink(p.loginURL) +
				p.theme.Text.Link.Render(label) +
				ansi.ResetHyperlink()
			parts = append(parts, link)
		}
		if len(parts) == 0 {
			parts = append(parts, textwrap.WrapProseText(w, "Complete the required action and select Retry to continue.", sty.Detail))
		}
		return strings.Join(parts, "\n")
	}
	content := components.PanelContent{
		Title:   title,
		Dismiss: "ESC x",
		BodyHeader: func(w int) string {
			return textwrap.WrapProseText(w, header, sty.Text)
		},
		ScrollOffset:   p.window.Offset,
		ScrollHint:     "pgup/pgdown scroll",
		ScrollableBody: renderBody,
		BodyFooter: func(w int) string {
			return p.renderActions(w, focused)
		},
		BodyFooterGap: 1,
		CompactTitle:  title,
		CompactBody: func(w int) string {
			return strings.Join([]string{
				textwrap.WrapProseText(w, header, sty.Text),
				renderBody(w),
				p.renderActions(w, focused),
			}, "\n")
		},
		TinyMessage: "Resize terminal to continue",
	}
	layout := p.panel.Layout(width, slot.Height, content)
	p.window = layout.Window
	offset := image.Pt((width-lipgloss.Width(layout.View))/2, 0)
	p.dismiss = layout.Dismiss.Add(offset)
	body := layout.Body.Add(offset)
	var placed []components.PlacedButton[mcpActionButton]
	if body.Dx() > 0 {
		rows, compact, ok := p.layoutButtons(body.Dx())
		if ok {
			y0 := body.Max.Y - (len(rows) + 1)
			for r, row := range rows {
				origin := image.Pt(body.Min.X, y0+r)
				_, rects := components.JoinButtons(p.buttonChips(row, compact, focused))
				for n, rect := range rects {
					placed = append(placed, components.PlacedButton[mcpActionButton]{Key: row[n], At: rect.Add(origin).Intersect(body)})
				}
			}
		}
	}
	p.choices.Place(placed, focused)
	view := lipgloss.PlaceHorizontal(width, lipgloss.Left, lipgloss.NewStyle().MarginLeft(offset.X).Render(layout.View))
	return view, body.Dx() > 0 && len(placed) == len(p.buttons)
}

// formatLinkLabel keeps the parsed destination host visible on one row when
// truncating a long HTTPS OAuth URL.
func formatLinkLabel(raw string, width int) string {
	clean := escape.Inline(raw)
	if ansi.StringWidth(clean) <= width {
		return clean
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ansi.Truncate(clean, width, "…")
	}
	host := escape.Inline(u.Host)
	rest := escape.Inline(u.RequestURI())
	if rest != "" && rest != "/" {
		combined := host + rest
		if ansi.StringWidth(host)+2 <= width {
			return ansi.Truncate(combined, width, "…")
		}
	}
	return ansi.Truncate(host, width, "…")
}

// layoutButtons arranges all actions into rows that fit width without dropping
// any action: full labels on one row, then compact labels on one row, then
// compact labels wrapped across rows. Returns ok=false only if a single button
// cannot fit width.
func (p *mcpActionPrompt) layoutButtons(width int) ([][]mcpActionButton, bool, bool) {
	if width <= 0 || len(p.buttons) == 0 {
		return nil, false, false
	}
	rowWidth := func(btns []mcpActionButton, compact bool) int {
		joined, _ := components.JoinButtons(p.buttonChips(btns, compact, false))
		return ansi.StringWidth(joined)
	}
	if rowWidth(p.buttons, false) <= width {
		return [][]mcpActionButton{p.buttons}, false, true
	}
	if rowWidth(p.buttons, true) <= width {
		return [][]mcpActionButton{p.buttons}, true, true
	}
	var rows [][]mcpActionButton
	var current []mcpActionButton
	for _, btn := range p.buttons {
		if rowWidth([]mcpActionButton{btn}, true) > width {
			return nil, true, false
		}
		candidate := append(append([]mcpActionButton(nil), current...), btn)
		if len(current) > 0 && rowWidth(candidate, true) > width {
			rows = append(rows, current)
			current = []mcpActionButton{btn}
		} else {
			current = candidate
		}
	}
	if len(current) > 0 {
		rows = append(rows, current)
	}
	return rows, true, true
}

func (p *mcpActionPrompt) renderActions(width int, focused bool) string {
	rows, compact, ok := p.layoutButtons(width)
	var lines []string
	if ok {
		for _, row := range rows {
			joined, _ := components.JoinButtons(p.buttonChips(row, compact, focused))
			lines = append(lines, joined)
		}
	}
	hint := ""
	if !focused {
		hint = p.theme.Approval.Detail.Render(ansi.Truncate(mcpActionDraftHint, max(1, width), "…"))
	}
	lines = append(lines, hint)
	return strings.Join(lines, "\n")
}

func (p *mcpActionPrompt) buttonChips(visible []mcpActionButton, compact, focused bool) []string {
	sty := p.theme.Approval
	chips := make([]string, len(visible))
	for i, btn := range visible {
		style := sty.Action
		if focused && btn == p.choices.Selected {
			style = sty.Selected
		}
		chips[i] = style.Render(mcpActionButtonLabel(btn, compact))
	}
	return chips
}

func mcpActionButtonLabel(btn mcpActionButton, compact bool) string {
	switch btn {
	case mcpButtonOpenBrowser:
		if compact {
			return "Open"
		}
		return "Open in browser"
	case mcpButtonRetry:
		return "Retry"
	case mcpButtonCancel:
		return "Cancel"
	}
	return ""
}
