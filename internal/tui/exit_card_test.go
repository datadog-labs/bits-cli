package tui

import (
	"context"
	"image"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/tui/chat"
	"github.com/datadog-labs/bits-cli/internal/tui/editor"
)

func newExitCardModel(t *testing.T, width, height int) *Model {
	t.Helper()
	m := newModelWithSpy(t)
	m.Update(tea.WindowSizeMsg{Width: width, Height: height})
	return m
}

// labelAt returns the screen cell where label starts in the drawn view.
func labelAt(t *testing.T, m *Model, label string) image.Point {
	t.Helper()
	for y, line := range strings.Split(ansi.Strip(m.View().Content), "\n") {
		if x := strings.Index(line, label); x >= 0 {
			return image.Pt(ansi.StringWidth(line[:x]), y)
		}
	}
	t.Fatalf("%q is not drawn", label)
	return image.Point{}
}

// openCard opens the exit card and lays the frame out, as an update does.
func openCard(m *Model) {
	m.openExitCard()
	m.relayout()
}

func drawnView(t *testing.T, m *Model) *uv.ScreenBuffer {
	t.Helper()
	buf := uv.NewScreenBuffer(m.terminal.width, m.terminal.height)
	buf.Method = ansi.GraphemeWidth
	uv.NewStyledString(m.View().Content).Draw(&buf, buf.Bounds())
	return &buf
}

// drawnCardRect finds the card in a stripped view from its title, two cells
// inside the border's left edge (border and padding), and from the border's
// corners.
func drawnCardRect(t *testing.T, view string) image.Rectangle {
	t.Helper()
	lines := strings.Split(view, "\n")
	for y, line := range lines {
		title := strings.Index(line, "Exit Bits?")
		if title < 0 {
			continue
		}
		x := len([]rune(line[:title])) - 2
		borderRow := []rune(lines[y-1])
		right := x + slices.Index(borderRow[x:], '╮') + 1
		for bottom := y; bottom < len(lines); bottom++ {
			if strings.ContainsRune(lines[bottom], '╰') {
				return image.Rect(x, y-1, right, bottom+1)
			}
		}
	}
	t.Fatalf("no card in the view:\n%s", view)
	return image.Rectangle{}
}

func openedCardRect(t *testing.T, m *Model) image.Rectangle {
	t.Helper()
	openCard(m)
	defer m.closeExitCard()
	return drawnCardRect(t, ansi.Strip(m.View().Content))
}

func TestExitCardRendersCopy(t *testing.T) {
	m := newExitCardModel(t, 120, 40)
	openCard(m)
	view := ansi.Strip(m.View().Content)
	for _, want := range []string{
		"Exit Bits?",
		"Your conversation is saved. You can pick up where you left off anytime.",
		"Quit",
		"Keep working",
		"ESC x",
	} {
		if !strings.Contains(view, want) {
			t.Errorf("view does not contain %q:\n%s", want, view)
		}
	}
}

func TestExitCardHighlightFollowsSelection(t *testing.T) {
	m := newExitCardModel(t, 120, 40)
	openCard(m)
	m.exitCard.buttons.Selected = exitKeepWorking
	m.relayout()
	buf := drawnView(t, m)
	fill := hexOf(m.terminal.styles.ExitCard.Selected.GetBackground())
	quitAt, keepAt := labelAt(t, m, "Quit"), labelAt(t, m, "Keep working")
	quit := buf.Lines[quitAt.Y][quitAt.X]
	keep := buf.Lines[keepAt.Y][keepAt.X]
	if hexOf(keep.Style.Bg) != fill || hexOf(quit.Style.Bg) == fill {
		t.Fatalf("the highlight fill did not move to Keep working: quit bg %s, keep bg %s, fill %s",
			hexOf(quit.Style.Bg), hexOf(keep.Style.Bg), fill)
	}
}

func TestExitCardCentered(t *testing.T) {
	m := newExitCardModel(t, 120, 40)
	openCard(m)
	rect := drawnCardRect(t, ansi.Strip(m.View().Content))
	if want := image.Pt((120-rect.Dx())/2, (40-rect.Dy())/2); rect.Min != want {
		t.Fatalf("card at %v, want %v", rect.Min, want)
	}
}

func TestExitCardDismissRect(t *testing.T) {
	m := newExitCardModel(t, 120, 40)
	openCard(m)
	r := m.exitCard.dismiss.Add(m.frame.popup.Min)
	line := strings.Split(ansi.Strip(m.View().Content), "\n")[r.Min.Y]
	if got := ansi.Cut(line, r.Min.X, r.Max.X); got != "ESC x" {
		t.Errorf("dismiss rect %v covers %q, want %q", r, got, "ESC x")
	}
}

func TestExitCardNarrowWraps(t *testing.T) {
	m := newExitCardModel(t, 44, 20)
	openCard(m)
	lines := strings.Split(ansi.Strip(m.View().Content), "\n")
	for _, line := range lines {
		if width := ansi.StringWidth(line); width > 44 {
			t.Fatalf("line is %d cells wide, want at most 44: %q", width, line)
		}
	}
	var words []string
	for _, line := range lines {
		words = append(words, strings.Fields(strings.Trim(line, " │"))...)
	}
	joined := strings.Join(words, " ")
	if !strings.Contains(joined, "Your conversation is saved. You can pick up where you left off anytime.") {
		t.Fatalf("the body was truncated, not wrapped:\n%s", strings.Join(lines, "\n"))
	}
}

func TestExitCardCompactKeepsKeyHint(t *testing.T) {
	m := newExitCardModel(t, 24, 20)
	openCard(m)
	view := ansi.Strip(m.View().Content)
	if !strings.Contains(strings.Join(strings.Fields(view), " "), "enter quit · esc keep working") {
		t.Fatalf("the compact card lost its key hint:\n%s", view)
	}
	for _, line := range strings.Split(view, "\n") {
		if width := ansi.StringWidth(line); width > 24 {
			t.Fatalf("line is %d cells wide, want at most 24: %q", width, line)
		}
	}
}

func TestExitCardCompactHintFollowsSelection(t *testing.T) {
	m := newExitCardModel(t, 24, 20)
	openCard(m)
	m.Update(exitCardKey("", tea.KeyTab))
	view := strings.Join(strings.Fields(ansi.Strip(m.View().Content)), " ")
	if !strings.Contains(view, "enter/esc keep working") || strings.Contains(view, "enter quit") {
		t.Fatalf("the compact hint did not follow the highlight to Keep working:\n%s", view)
	}
}

// styledText returns the cells of the closed view that hold text outside the
// card, where the fade is the only thing that can change them.
func styledText(t *testing.T, m *Model, card image.Rectangle) map[image.Point]uv.Cell {
	t.Helper()
	cells := map[image.Point]uv.Cell{}
	buf := drawnView(t, m)
	for y, line := range buf.Lines {
		for x, cell := range line {
			at := image.Pt(x, y)
			if at.In(card) || strings.TrimSpace(cell.Content) == "" || cell.Style.Fg == nil {
				continue
			}
			cells[at] = cell
		}
	}
	return cells
}

func TestExitCardFadesBehind(t *testing.T) {
	m := newExitCardModel(t, 120, 40)
	card := openedCardRect(t, m)
	before := styledText(t, m, card)
	if len(before) == 0 {
		t.Fatal("the closed view has no styled text to compare")
	}

	openCard(m)
	buf := drawnView(t, m)
	faded := 0
	for at, was := range before {
		now := buf.Lines[at.Y][at.X]
		if now.Content != was.Content {
			t.Fatalf("cell %v changed text from %q to %q", at, was.Content, now.Content)
		}
		if got, want := hexOf(now.Style.Fg), hexOf(fadeColor(was.Style.Fg, m.terminal.styles.Background)); got != want {
			t.Fatalf("cell %v fg = %s, want %s (faded from %s)", at, got, want, hexOf(was.Style.Fg))
		}
		if hexOf(now.Style.Fg) != hexOf(was.Style.Fg) {
			faded++
		}
	}
	if faded == 0 {
		t.Fatal("no cell behind the card changed color")
	}
}

func TestExitCardMonochromeSkipsFade(t *testing.T) {
	m := newExitCardModel(t, 120, 40)
	m.terminal.monochrome = true
	card := openedCardRect(t, m)
	before := styledText(t, m, card)
	if len(before) == 0 {
		t.Fatal("the closed view has no styled text to compare")
	}

	openCard(m)
	buf := drawnView(t, m)
	for at, was := range before {
		if got := hexOf(buf.Lines[at.Y][at.X].Style.Fg); got != hexOf(was.Style.Fg) {
			t.Fatalf("cell %v fg = %s, want it unfaded %s", at, got, hexOf(was.Style.Fg))
		}
	}
	if view := ansi.Strip(m.View().Content); !strings.Contains(view, "Exit Bits?") {
		t.Fatalf("the card is missing in monochrome:\n%s", view)
	}
}

func TestExitCardBlursEditor(t *testing.T) {
	m := newExitCardModel(t, 120, 40)
	openCard(m)
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	if m.focus() != focusExitCard {
		t.Fatalf("focus = %v, want focusExitCard", m.focus())
	}
	if m.editor.Focused() {
		t.Fatal("the editor kept focus behind the card")
	}
}

func TestExitCardSurvivesTooSmall(t *testing.T) {
	m := newExitCardModel(t, 120, 40)
	openCard(m)
	m.Update(tea.WindowSizeMsg{Width: 6, Height: 4})
	if view := ansi.Strip(m.View().Content); !strings.Contains(view, "Resize") {
		t.Fatalf("too-small frame did not show the resize hint:\n%s", view)
	}
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	if !m.exitCard.open {
		t.Fatal("the card closed across a resize")
	}
	rect := drawnCardRect(t, ansi.Strip(m.View().Content))
	if want := image.Pt((120-rect.Dx())/2, (40-rect.Dy())/2); rect.Min != want {
		t.Fatalf("card at %v, want it re-centered at %v", rect.Min, want)
	}
}

func exitCardKey(text string, code rune) tea.KeyPressMsg {
	return tea.KeyPressMsg{Text: text, Code: code}
}

func quitsIn(cmd tea.Cmd) bool {
	if cmd == nil || isTickCmd(cmd) {
		return false
	}
	switch msg := cmd().(type) {
	case tea.QuitMsg:
		return true
	case tea.BatchMsg:
		return slices.ContainsFunc(msg, quitsIn)
	}
	return false
}

func TestExitCardEnterQuits(t *testing.T) {
	m := newExitCardModel(t, 120, 40)
	openCard(m)
	_, cmd := m.Update(exitCardKey("", tea.KeyEnter))
	if !quitsIn(cmd) {
		t.Fatal("enter on Quit did not quit")
	}
}

func TestExitCardEscCloses(t *testing.T) {
	m := newExitCardModel(t, 120, 40)
	m.editor.Update(tea.PasteMsg{Content: "half a prompt"})
	openCard(m)
	_, cmd := m.Update(exitCardKey("", tea.KeyEscape))
	if m.exitCard.open || quitsIn(cmd) {
		t.Fatalf("esc: open %v, quit %v", m.exitCard.open, quitsIn(cmd))
	}
	if got := m.editor.Value(); got != "half a prompt" {
		t.Fatalf("draft = %q, want it untouched", got)
	}
}

func TestExitCardTabThenEnterKeepsWorking(t *testing.T) {
	m := newExitCardModel(t, 120, 40)
	openCard(m)
	m.Update(exitCardKey("", tea.KeyTab))
	if m.exitCard.buttons.Selected != exitKeepWorking {
		t.Fatalf("selected = %v after tab, want Keep working", m.exitCard.buttons.Selected)
	}
	_, cmd := m.Update(exitCardKey("", tea.KeyEnter))
	if m.exitCard.open || quitsIn(cmd) {
		t.Fatalf("enter on Keep working: open %v, quit %v", m.exitCard.open, quitsIn(cmd))
	}
}

func TestExitCardArrowsAndShiftTabMoveHighlight(t *testing.T) {
	for _, tc := range []struct {
		name string
		key  tea.KeyPressMsg
	}{
		{"left", exitCardKey("", tea.KeyLeft)},
		{"right", exitCardKey("", tea.KeyRight)},
		{"shift+tab", tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newExitCardModel(t, 120, 40)
			openCard(m)
			m.Update(tc.key)
			if m.exitCard.buttons.Selected != exitKeepWorking {
				t.Fatalf("selected = %v, want Keep working", m.exitCard.buttons.Selected)
			}
			m.Update(tc.key)
			if m.exitCard.buttons.Selected != exitQuit {
				t.Fatalf("selected = %v, want Quit after a second press", m.exitCard.buttons.Selected)
			}
		})
	}
}

func TestExitCardTypingClosesAndTypes(t *testing.T) {
	m := newExitCardModel(t, 120, 40)
	m.editor.Update(tea.PasteMsg{Content: "fix "})
	openCard(m)
	m.Update(exitCardKey("t", 't'))
	if m.exitCard.open {
		t.Fatal("typing left the card open")
	}
	if got := m.editor.Value(); got != "fix t" {
		t.Fatalf("editor = %q, want %q", got, "fix t")
	}
}

func TestExitCardSpaceTypesButTabToggles(t *testing.T) {
	m := newExitCardModel(t, 120, 40)
	m.editor.Update(tea.PasteMsg{Content: "a"})
	openCard(m)
	m.Update(exitCardKey(" ", tea.KeySpace))
	if m.exitCard.open || m.editor.Value() != "a " {
		t.Fatalf("space: open %v, editor %q", m.exitCard.open, m.editor.Value())
	}

	openCard(m)
	m.Update(exitCardKey("", tea.KeyTab))
	if !m.exitCard.open || m.exitCard.buttons.Selected != exitKeepWorking || m.editor.Value() != "a " {
		t.Fatalf("tab: open %v, selected %v, editor %q", m.exitCard.open, m.exitCard.buttons.Selected, m.editor.Value())
	}
}

func TestExitCardPasteLandsInComposer(t *testing.T) {
	m := newExitCardModel(t, 120, 40)
	m.editor.Update(tea.PasteMsg{Content: "a"})
	openCard(m)
	m.Update(tea.PasteMsg{Content: "bc"})
	if m.exitCard.open {
		t.Fatal("paste left the card open")
	}
	if got := m.editor.Value(); got != "abc" {
		t.Fatalf("editor = %q, want %q", got, "abc")
	}
}

func TestExitCardDropsReflexInputForAPromptBehindIt(t *testing.T) {
	for _, tc := range []struct {
		name string
		msg  tea.Msg
	}{
		{"navigation key", exitCardKey("j", 'j')},
		{"option key", exitCardKey("2", '2')},
		{"bracket", exitCardKey("]", ']')},
		{"paste", tea.PasteMsg{Content: "EU"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _ := startQuestions(t, agent.ModeSkipPermissions, questionInput, 1)
			waitQuestions(t, m)
			prompt := ansi.Strip(m.frame.promptView)
			if !strings.Contains(prompt, "› 1. US") {
				t.Fatalf("fixture does not start on the first option:\n%s", prompt)
			}
			editor := m.editor.Value()

			openCard(m)
			m.Update(tc.msg)

			if m.exitCard.open {
				t.Fatal("the card stayed open")
			}
			if dockedToolUI(m) == nil || m.focus() != focusPrompt {
				t.Fatalf("the prompt is not showing: focus %v", m.focus())
			}
			if got := ansi.Strip(m.frame.promptView); got != prompt {
				t.Fatalf("the prompt changed:\n%s\nwant\n%s", got, prompt)
			}
			if m.editor.Value() != editor {
				t.Fatalf("editor = %q, want %q", m.editor.Value(), editor)
			}
		})
	}
}

func TestExitCardClosesWhenLeavingChat(t *testing.T) {
	m := newExitCardModel(t, 120, 40)
	openCard(m)
	m.setMode(ModeStatus)
	if m.exitCard.open {
		t.Fatal("the card survived leaving chat")
	}
}

func clickAt(p image.Point) tea.MouseClickMsg {
	return tea.MouseClickMsg(tea.Mouse{X: p.X, Y: p.Y, Button: tea.MouseLeft})
}

func TestExitCardClicks(t *testing.T) {
	open := func() *Model {
		m := scrolledFollowModel(t)
		if m.frame.follow.Empty() {
			t.Fatal("fixture shows no jump-to-latest control")
		}
		openCard(m)
		if m.frame.follow.Overlaps(m.frame.popup) {
			t.Fatalf("fixture card %v overlaps the control %v", m.frame.popup, m.frame.follow)
		}
		return m
	}

	// Quit starts selected, so one click quits.
	m := open()
	_, cmd := m.Update(clickAt(labelAt(t, m, "Quit")))
	if !quitsIn(cmd) {
		t.Fatal("click on Quit did not quit")
	}

	// A first click on Keep working selects it; the next one presses it.
	m = open()
	keep := labelAt(t, m, "Keep working")
	if _, cmd := m.Update(clickAt(keep)); !m.exitCard.open || quitsIn(cmd) || m.exitCard.buttons.Selected != exitKeepWorking {
		t.Fatalf("first click on Keep working: open %v, quit %v, selected %v", m.exitCard.open, quitsIn(cmd), m.exitCard.buttons.Selected)
	}
	if _, cmd := m.Update(clickAt(keep)); m.exitCard.open || quitsIn(cmd) {
		t.Fatalf("second click on Keep working: open %v, quit %v", m.exitCard.open, quitsIn(cmd))
	}

	m = open()
	if _, cmd := m.Update(clickAt(m.exitCard.dismiss.Min.Add(m.frame.popup.Min))); m.exitCard.open || quitsIn(cmd) {
		t.Fatalf("click on ESC x: open %v, quit %v", m.exitCard.open, quitsIn(cmd))
	}

	m = open()
	top := m.list.VisibleSurface().Top
	for name, msg := range map[string]tea.Msg{
		"outside the card": clickAt(image.Pt(0, 0)),
		"jump-to-latest":   clickAt(m.frame.follow.Min.Add(image.Pt(1, 1))),
		"wheel":            tea.MouseWheelMsg(tea.Mouse{X: 5, Y: 5, Button: tea.MouseWheelDown}),
		"motion":           tea.MouseMotionMsg(tea.Mouse{X: 5, Y: 5}),
	} {
		_, cmd := m.Update(msg)
		if !m.exitCard.open || quitsIn(cmd) {
			t.Fatalf("%s: open %v, quit %v", name, m.exitCard.open, quitsIn(cmd))
		}
		if m.list.VisibleSurface().Top != top || m.list.Following() {
			t.Fatalf("%s moved the transcript behind the card", name)
		}
		if click, ok := msg.(tea.MouseClickMsg); ok {
			m.Update(tea.MouseReleaseMsg(click))
		}
	}
}

func TestExitCardIgnoresSecondaryClicks(t *testing.T) {
	for _, button := range []tea.MouseButton{tea.MouseRight, tea.MouseMiddle} {
		m := newExitCardModel(t, 120, 40)
		openCard(m)
		at := labelAt(t, m, "Quit")
		_, cmd := m.Update(tea.MouseClickMsg(tea.Mouse{X: at.X, Y: at.Y, Button: button}))
		if !m.exitCard.open || quitsIn(cmd) {
			t.Fatalf("button %v on Quit: open %v, quit %v", button, m.exitCard.open, quitsIn(cmd))
		}
	}
}

func TestExitCardCtrlCStillQuits(t *testing.T) {
	m := newExitCardModel(t, 120, 40)
	openCard(m)
	_, cmd := m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	if !quitsIn(cmd) {
		t.Fatal("ctrl+c with the card open did not quit")
	}
}

func TestExitCardOpenClearsSelection(t *testing.T) {
	m := newExitCardModel(t, 120, 40)
	m.selection.begin(testSelectionFrame("abc", 3, 1), 0, 0)
	if !m.selection.active() {
		t.Fatal("fixture selection is not active")
	}
	openCard(m)
	if m.selection.active() {
		t.Fatal("opening the card kept the selection")
	}
	if view := ansi.Strip(m.View().Content); !strings.Contains(view, "Exit Bits?") {
		t.Fatalf("the card is missing:\n%s", view)
	}
}

func TestExitCardLeavesNoPopupWhenNotDrawn(t *testing.T) {
	m := newExitCardModel(t, 120, 40)
	openCard(m)
	if m.exitCard.dismiss.Empty() || m.frame.popup.Empty() {
		t.Fatal("fixture laid out no card")
	}
	m.Update(tea.WindowSizeMsg{Width: 6, Height: 4})
	if !m.frame.popup.Empty() {
		t.Fatalf("an undrawn card left a popup to click at %v", m.frame.popup)
	}
}

func pressEsc(m *Model) {
	m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
}

func startBlockedTurn(t *testing.T) *Model {
	t.Helper()
	backend := newCancellableConversationBackend()
	m := New(Config{Engine: agent.New(backend, agent.Config{ConversationID: "old"})})
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	setConversationInput(m, "active prompt")
	_, _ = m.submit()
	waitSignal(t, backend.sendStarted)
	t.Cleanup(func() { drainConversationRemote(t, m) })
	return m
}

func startApprovalTurn(t *testing.T) *Model {
	t.Helper()
	m, _ := newPermissionsModel(t, agent.ModeManual)
	setConversationInput(m, "Run the action")
	_, _ = m.submit()
	t.Cleanup(func() {
		m.cancelOperation()
		drainConversationRemote(t, m)
	})
	return m
}

// startFork leaves a fork running: its command never runs, so the operation
// stays open until the test cancels it.
func startFork(t *testing.T) *Model {
	t.Helper()
	b := &tuiForkBackend{resumeBackend: newResumeBackend()}
	e := agent.New(b, agent.Config{ConversationID: forkSourceID})
	t.Cleanup(e.Close)
	m := New(Config{Engine: e})
	t.Cleanup(m.Detach)
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	if _, cmd := m.dispatchCommand("fork", ""); cmd == nil || m.op.kind != opFork {
		t.Fatalf("fork did not start: op %+v", m.op)
	}
	t.Cleanup(m.op.cancel)
	return m
}

func TestEscOpensExitCardOnlyAtEndOfChain(t *testing.T) {
	for _, tc := range []struct {
		name     string
		setup    func(t *testing.T) *Model
		wantOpen bool
		check    func(t *testing.T, m *Model)
	}{
		{
			name:     "idle, empty composer",
			setup:    func(t *testing.T) *Model { return newExitCardModel(t, 120, 40) },
			wantOpen: true,
		},
		{
			name: "idle, draft",
			setup: func(t *testing.T) *Model {
				m := newExitCardModel(t, 120, 40)
				setConversationInput(m, "half")
				return m
			},
			wantOpen: true,
			check: func(t *testing.T, m *Model) {
				if got := m.editor.Value(); got != "half" {
					t.Fatalf("draft = %q, want it untouched", got)
				}
			},
		},
		{
			name:  "turn running",
			setup: startBlockedTurn,
			check: func(t *testing.T, m *Model) {
				if m.op.stop != stopAll {
					t.Fatal("esc did not cancel the running turn")
				}
			},
		},
		{
			name: "wind-down after a cancel",
			setup: func(t *testing.T) *Model {
				m := startBlockedTurn(t)
				pressEsc(m)
				if m.op.run == 0 || m.op.stop != stopAll {
					t.Fatalf("fixture is not winding down: run %v, stop %v", m.op.run, m.op.stop)
				}
				return m
			},
			wantOpen: true,
		},
		{
			name:  "fork running",
			setup: startFork,
			check: func(t *testing.T, m *Model) {
				if m.op.kind != opFork || m.op.stop != stopAll {
					t.Fatalf("esc did not cancel the fork: op %+v", m.op)
				}
			},
		},
		{
			name: "fork winding down after a cancel",
			setup: func(t *testing.T) *Model {
				m := startFork(t)
				pressEsc(m)
				if m.op.kind != opFork || m.op.stop != stopAll {
					t.Fatalf("fixture is not winding down: op %+v", m.op)
				}
				return m
			},
			wantOpen: true,
		},
		{
			name: "logout in flight",
			setup: func(t *testing.T) *Model {
				m := newExitCardModel(t, 120, 40)
				m.logout = func(context.Context) (bool, error, error) { return true, nil, nil }
				m.startLogout()
				if m.op.kind != opLogout {
					t.Fatalf("fixture is not logging out: op %+v", m.op)
				}
				t.Cleanup(m.op.cancel)
				return m
			},
		},
		{
			name: "logout queued after a cancelled turn",
			setup: func(t *testing.T) *Model {
				m := startBlockedTurn(t)
				m.logout = func(context.Context) (bool, error, error) { return true, nil, nil }
				m.requestLogout()
				if m.op.then != thenLogout || m.op.stop != stopAll {
					t.Fatalf("fixture has no logout queued: op %+v", m.op)
				}
				return m
			},
		},
		{
			name: "completion menu open",
			setup: func(t *testing.T) *Model {
				m := newExitCardModel(t, 120, 40)
				m.editor.Update(tea.PasteMsg{Content: "/q"})
				if !m.editor.MenuOpen() {
					t.Fatal("fixture menu is not open")
				}
				return m
			},
			check: func(t *testing.T, m *Model) {
				if m.editor.MenuOpen() {
					t.Fatal("esc left the completion menu open")
				}
			},
		},
		{
			name: "chips focused",
			setup: func(t *testing.T) *Model {
				m := newExitCardModel(t, 120, 40)
				m.editor.AddAttachment(editor.Attachment{Type: "service", ID: "a", Label: "a"})
				m.Update(tea.KeyPressMsg{Code: tea.KeyBackspace})
				if !m.editor.ChipsFocused() {
					t.Fatal("fixture chips are not focused")
				}
				return m
			},
			check: func(t *testing.T, m *Model) {
				if m.editor.ChipsFocused() {
					t.Fatal("esc left the chips focused")
				}
			},
		},
		{
			name: "text selection active",
			setup: func(t *testing.T) *Model {
				m := newExitCardModel(t, 120, 40)
				m.selection.begin(testSelectionFrame("abc", 3, 1), 0, 0)
				if !m.selection.active() {
					t.Fatal("fixture selection is not active")
				}
				return m
			},
			check: func(t *testing.T, m *Model) {
				if m.selection.active() {
					t.Fatal("esc left the selection active")
				}
			},
		},
		{
			name: "approval prompt shown",
			setup: func(t *testing.T) *Model {
				m := startApprovalTurn(t)
				awaitPendingApproval(t, m)
				return m
			},
			check: func(t *testing.T, m *Model) {
				if waitingApprovals(m) != 0 {
					t.Fatal("the prompt did not receive the esc")
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := tc.setup(t)
			pressEsc(m)
			if m.exitCard.open != tc.wantOpen {
				t.Fatalf("card open = %v, want %v", m.exitCard.open, tc.wantOpen)
			}
			if tc.check != nil {
				tc.check(t, m)
			}
		})
	}
}

// scrolledFollowModel scrolls up from the tail and draws once, so the
// jump-to-latest control is on screen.
func scrolledFollowModel(t *testing.T) *Model {
	m := followTestModel(t)
	m.resize(60, 30)
	m.relayout()
	m.list.ScrollToBottom()
	m.list.ScrollBy(-4)
	m.relayout()
	return m
}

func TestExitCardOpenClearsHover(t *testing.T) {
	t.Run("transcript row", func(t *testing.T) {
		m := accordionTestModel(t)
		m.Update(tea.MouseMotionMsg{X: 0, Y: accordionRow(t, m)})
		if !m.list.Hovered() || !m.pointerIsHand {
			t.Fatalf("fixture is not hovering a row: hovered %v, hand %v", m.list.Hovered(), m.pointerIsHand)
		}
		openCard(m)
		m.Update(tea.MouseMotionMsg{X: 0, Y: accordionRow(t, m)})
		if m.list.Hovered() || m.pointerIsHand {
			t.Fatalf("hover survived the card: hovered %v, hand %v", m.list.Hovered(), m.pointerIsHand)
		}
	})

	t.Run("follow control", func(t *testing.T) {
		m := scrolledFollowModel(t)
		m.Update(tea.MouseMotionMsg{X: m.frame.follow.Min.X + 1, Y: m.frame.follow.Min.Y + 1})
		if !m.follow.hover || !m.pointerIsHand {
			t.Fatalf("fixture is not hovering the control: hover %v, hand %v", m.follow.hover, m.pointerIsHand)
		}
		openCard(m)
		m.Update(tea.MouseMotionMsg{X: 0, Y: 0})
		if m.follow.hover || m.pointerIsHand {
			t.Fatalf("hover survived the card: hover %v, hand %v", m.follow.hover, m.pointerIsHand)
		}
	})
}

func TestExitCardOpenDropsStaleFollowPress(t *testing.T) {
	m := scrolledFollowModel(t)
	m.Update(clickAt(m.frame.follow.Min.Add(image.Pt(1, 1))))
	if m.follow.pressed.Empty() {
		t.Fatal("fixture did not press the control")
	}
	openCard(m)
	if !m.follow.pressed.Empty() {
		t.Fatal("a press survived the card")
	}
}

func TestExitCardSuppressesHandWhileOpen(t *testing.T) {
	t.Run("transcript row", func(t *testing.T) {
		m := accordionTestModel(t)
		openCard(m)
		m.list.SetPointer(0, accordionRow(t, m))
		if !m.list.Hovered() {
			t.Fatal("fixture row is not hovered")
		}
		m.reconcilePointerShape()
		if m.pointerIsHand {
			t.Fatal("the hand showed over a hovered row while the card was open")
		}
	})

	t.Run("follow control", func(t *testing.T) {
		m := scrolledFollowModel(t)
		openCard(m)
		m.follow.hover = true
		m.reconcilePointerShape()
		if m.pointerIsHand {
			t.Fatal("the hand showed over the control while the card was open")
		}
	})
}

func TestIsExitWord(t *testing.T) {
	for raw, want := range map[string]bool{
		"exit":          true,
		"  QUIT  ":      true,
		":q":            true,
		"Exit":          true,
		":Q":            true,
		"exit the loop": false,
		"quit?":         false,
		":q!":           false,
		":wq":           false,
		"how do I exit": false,
		"/exit":         false,
		"exits":         false,
		"":              false,
	} {
		if got := isExitWord(raw); got != want {
			t.Errorf("isExitWord(%q) = %v, want %v", raw, got, want)
		}
	}
}

func TestSubmitExitWordOpensCardWithoutSending(t *testing.T) {
	for _, word := range []string{"exit", "QUIT", " :q "} {
		t.Run(word, func(t *testing.T) {
			m := newExitCardModel(t, 120, 40)
			setConversationInput(m, word)
			m.Update(exitCardKey("", tea.KeyEnter))

			if !m.exitCard.open {
				t.Fatal("the card did not open")
			}
			if got := m.editor.Value(); got != word {
				t.Fatalf("editor = %q, want the draft kept as %q", got, word)
			}
			if m.op.busy() {
				t.Fatalf("a turn started: op %+v", m.op)
			}
		})
	}
}

func TestSubmitExitWordWithAttachmentSends(t *testing.T) {
	backend := newCancellableConversationBackend()
	m := New(Config{Engine: agent.New(backend, agent.Config{ConversationID: "old"})})
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	t.Cleanup(func() {
		m.cancelOperation()
		drainConversationRemote(t, m)
	})
	setConversationInput(m, "exit")
	m.editor.AddAttachment(editor.Attachment{Type: "service", ID: "a", Label: "a"})

	_, _ = m.submit()

	if m.exitCard.open {
		t.Fatal("the card opened for a message with an attachment")
	}
	if !m.op.busy() {
		t.Fatal("no turn started")
	}
}

func TestSlashExitStillQuitsImmediately(t *testing.T) {
	for _, command := range []string{"/exit", "/quit"} {
		t.Run(command, func(t *testing.T) {
			m := newExitCardModel(t, 120, 40)
			setConversationInput(m, command)
			_, cmd := m.Update(exitCardKey("", tea.KeyEnter))

			if m.exitCard.open {
				t.Fatal("the card opened")
			}
			if !quitsIn(cmd) {
				t.Fatal("the command did not quit")
			}
		})
	}
}

func TestSubmitExitWordDuringTurnOpensCard(t *testing.T) {
	m := startBlockedTurn(t)
	t.Cleanup(m.cancelOperation)
	run := m.op.run
	setConversationInput(m, "quit")

	m.Update(exitCardKey("", tea.KeyEnter))

	if !m.exitCard.open {
		t.Fatal("the card did not open mid-turn")
	}
	if m.op.run != run || m.op.stop != stopNone {
		t.Fatalf("the turn was disturbed: op %+v", m.op)
	}
}

func TestPromptArrivingBehindCardWaits(t *testing.T) {
	m := startApprovalTurn(t)
	openCard(m)

	awaitPendingApproval(t, m)

	if m.focus() != focusExitCard {
		t.Fatalf("focus = %v, want the card to keep it", m.focus())
	}
	pressEsc(m)
	if m.exitCard.open || m.focus() != focusPrompt {
		t.Fatalf("after esc: card open %v, focus %v, want the prompt", m.exitCard.open, m.focus())
	}
	if m.op.stop != stopNone {
		t.Fatalf("esc cancelled the turn: op %+v", m.op)
	}
}

type recordingToolPrompt struct {
	chat.ToolPrompt
	updates []tea.Msg
}

func (p *recordingToolPrompt) Update(msg tea.Msg) (tea.Cmd, bool) {
	p.updates = append(p.updates, msg)
	return p.ToolPrompt.Update(msg)
}

type promptNudgeMsg struct{}

func TestNonInputMessagesReachAPromptBehindTheCard(t *testing.T) {
	m, _ := startQuestions(t, agent.ModeSkipPermissions, questionInput, 1)
	waitQuestions(t, m)
	ask := m.shown.(*toolAsk)
	recorder := &recordingToolPrompt{ToolPrompt: ask.form}
	ask.form = recorder
	openCard(m)

	m.Update(promptNudgeMsg{})

	if !slices.Contains(recorder.updates, tea.Msg(promptNudgeMsg{})) {
		t.Fatalf("the prompt behind the card missed the message: %v", recorder.updates)
	}
}
