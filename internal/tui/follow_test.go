package tui

import (
	"fmt"
	"image/color"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tui/chat"
	"github.com/datadog-labs/bits-cli/internal/tui/styles"
)

func followTestModel(t *testing.T) *Model {
	m := newBareModel(t)
	m.mode = ModeChat
	m.resize(60, 16)
	m.relayout()
	m.state.Blocks = []agent.Block{{
		ID:   agent.BlockID{Scope: agent.ScopeMessage, Key: "response"},
		Role: assistant.RoleAssistant, Kind: assistant.KindText,
		Markdown: &assistant.MarkdownPayload{Content: strings.Repeat("response row\n\n", 40)},
	}}
	m.syncTranscript()
	m.list.ScrollToBottom()
	return m
}

func TestFollowControlReturnsToStreamingTailWithoutGrowingView(t *testing.T) {
	m := followTestModel(t)
	m.relayout()
	if !m.frame.follow.Empty() {
		t.Fatal("control shown at bottom")
	}
	m.list.ScrollBy(-4)
	m.relayout()
	top := m.list.VisibleSurface().Top
	m.chatPhase = chat.PhaseStreaming
	m.op = operation{kind: opTurn, run: 1}
	m.state.Blocks[0].Markdown.Content += "\n\nnew output"
	m.state.Blocks[0].Rev++
	m.syncTranscript()
	m.relayout()
	view := m.View().Content
	if m.list.VisibleSurface().Top != top || m.list.Following() {
		t.Fatal("streaming moved the reading position")
	}
	if lipgloss.Height(view) != m.terminal.height || !strings.Contains(ansi.Strip(view), "New activity · ↓ Jump to latest") {
		t.Fatalf("missing control or changed view height:\n%s", ansi.Strip(view))
	}
	for _, width := range []int{12, 24, 60} {
		m.resize(width, 16)
		m.relayout()
		view = m.View().Content
		if m.frame.follow.Empty() || lipgloss.Width(view) > width || lipgloss.Height(view) != m.terminal.height {
			t.Fatalf("width %d: missing target or incorrect view dimensions", width)
		}
	}
	m.chatPhase = chat.PhaseIdle
	m.relayout()
	if idle := ansi.Strip(m.View().Content); !strings.Contains(idle, "↓ Jump to latest") || strings.Contains(idle, "New activity") {
		t.Fatalf("completed response should keep a plain return control:\n%s", idle)
	}
	m.chatPhase = chat.PhaseStreaming
	m.relayout()
	view = m.View().Content
	area := m.frame.follow
	if area.Max.Y != m.frame.composerGap.Max.Y {
		t.Fatalf("control leaves an extra row below it: area=%v gap=%v", area, m.frame.composerGap)
	}
	contentY := area.Min.Y + 1 // the rounded border occupies the top and bottom rows.
	row := strings.Split(ansi.Strip(view), "\n")[contentY]
	if !strings.Contains(row, "Jump to latest") {
		t.Fatalf("target row does not match visible control: %q", row)
	}
	mouse := tea.Mouse{X: area.Min.X, Y: contentY, Button: tea.MouseLeft}
	m.Update(tea.MouseClickMsg(mouse))
	if m.selection.selecting() || m.list.Following() {
		t.Fatal("button press started selection or jumped before release")
	}
	m.Update(tea.MouseReleaseMsg(mouse))
	if !m.list.Following() || !m.list.AtBottom() {
		t.Fatal("button release did not resume following")
	}
	m.state.Blocks[0].Markdown.Content += "\n\nnext output"
	m.state.Blocks[0].Rev++
	m.syncTranscript()
	m.View()
	if !m.list.AtBottom() || !m.frame.follow.Empty() {
		t.Fatal("subsequent output was not followed or control stayed visible")
	}
}

func TestFollowControlCancelsReleaseAndYieldsToOtherSurfaces(t *testing.T) {
	for _, action := range []string{"outside", "selection", "resize", "mode"} {
		t.Run(action, func(t *testing.T) {
			m := followTestModel(t)
			m.list.ScrollBy(-4)
			m.relayout()
			area := m.frame.follow
			mouse := tea.Mouse{X: area.Min.X, Y: area.Min.Y, Button: tea.MouseLeft}
			m.Update(tea.MouseClickMsg(mouse))
			switch action {
			case "outside":
				mouse.X = 0
			case "selection":
				m.selection.begin(testSelectionFrame("abc", 3, 1), 0, 0)
			case "resize":
				m.resize(40, 16)
				m.relayout()
			case "mode":
				m.setMode(ModeStatus)
			}
			m.relayout()
			m.Update(tea.MouseReleaseMsg(mouse))
			if m.list.Following() || !m.follow.pressed.Empty() {
				t.Fatal("cancelled button gesture jumped or remained pressed")
			}
		})
	}
}

// TestFollowControlBorderUsesItsOwnToken covers the resting and hovered borders
// in both modes, reading the escape sequence the control emits: the resting edge
// must be the follow token and not the panel edge the other panels keep.
func TestFollowControlBorderUsesItsOwnToken(t *testing.T) {
	for _, test := range []struct {
		name   string
		isDark bool
	}{
		{name: "dark", isDark: true},
		{name: "light", isDark: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			theme := styles.Default(test.isDark)
			m := followTestModel(t)
			m.applyStyles(theme)
			m.chatPhase = chat.PhaseStreaming
			m.op = operation{kind: opTurn, run: 1}
			m.list.ScrollBy(-4)
			m.relayout()

			resting := m.View().Content
			if m.frame.follow.Empty() {
				t.Fatal("control not shown")
			}
			if want := sgrForeground(t, theme.FollowBorder); !strings.Contains(resting, want) {
				t.Errorf("resting border %s missing; want the follow token, not the panel edge", want)
			}
			if panelEdge := sgrForeground(t, theme.Panel.Frame.GetBorderTopForeground()); strings.Contains(resting, panelEdge) {
				t.Errorf("resting border still paints the panel edge %s", panelEdge)
			}

			m.follow.hover = true
			if want := sgrForeground(t, theme.Input.Marker.GetForeground()); !strings.Contains(m.View().Content, want) {
				t.Errorf("hovered border %s missing; hover should reach the full accent", want)
			}
		})
	}
}

// sgrForeground renders the truecolor foreground sequence for a color, so the
// assertions above follow the tokens instead of pinning escape sequences.
func sgrForeground(t *testing.T, c color.Color) string {
	t.Helper()
	return sgrColor(t, 38, c)
}

// sgrColor renders a truecolor sequence for layer 38 (foreground) or 48
// (background).
func sgrColor(t *testing.T, layer int, c color.Color) string {
	t.Helper()
	r, g, b, _ := c.RGBA()
	return fmt.Sprintf("%d;2;%d;%d;%d", layer, r>>8, g>>8, b>>8)
}
