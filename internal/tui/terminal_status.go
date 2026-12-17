package tui

import (
	"path/filepath"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/tui/escape"
	"github.com/datadog-labs/bits-cli/internal/tui/graphics"
	"github.com/datadog-labs/bits-cli/internal/tui/splash"
	"github.com/datadog-labs/bits-cli/internal/tui/styles"
)

const terminalTickInterval = 100 * time.Millisecond

type terminalTickMsg struct{}

// terminal is what the program knows about the terminal and keeps there: its
// size, theme, and graphics support, the images it stores, and the title
// animation, turn outcome, and notification focus.
type terminal struct {
	// Dimensions are cached so a chat installed after startup login can be laid
	// out immediately; Bubble Tea does not replay its initial size event.
	width  int
	height int
	styles styles.Theme // dark until detected
	// monochrome is a terminal that cannot paint color; set from ColorProfileMsg.
	monochrome bool
	// graphics is whether the terminal paints Kitty images, from its answer to
	// the probe and any image it rejected.
	graphics graphics.Detection
	// images orders the raw writes, mostly images, to the terminal.
	images *graphics.Queue

	outcome     ansi.ProgramState
	frame       int
	tickPending bool
	focused     bool
}

func newTerminal() terminal {
	return terminal{styles: styles.Default(true), images: &graphics.Queue{}, focused: true}
}

func (t *terminal) update(msg tea.Msg) {
	switch msg.(type) {
	case tea.FocusMsg:
		t.focused = true
	case tea.BlurMsg:
		t.focused = false
	case tea.KeyPressMsg, tea.PasteMsg, tea.MouseClickMsg:
		t.outcome = ""
	case terminalTickMsg:
		t.tickPending = false
		t.frame = (t.frame + 1) % 20
	}
}

// observe records the terminal's answers to the probes, in login and chat
// alike. It reports whether the terminal turned out to paint the splash image,
// which the caller then sends.
func (t *terminal) observe(msg tea.Msg) bool {
	switch msg := msg.(type) {
	case uv.PrimaryDeviceAttributesEvent:
		return t.graphics.ObserveDeviceAttributes()
	case tea.TerminalVersionMsg:
		t.graphics.ObserveTerminalVersion(msg.Name)
	case uv.CellSizeEvent:
		t.graphics.ObserveCellSize(msg.Width, msg.Height)
	case uv.KittyGraphicsEvent:
		t.graphics.Observe(msg, splash.ImageID)
	case tea.ColorProfileMsg:
		// Selection is the only paint that needs it: when colors are off,
		// ultraviolet drops Fg and Bg but keeps attributes.
		t.monochrome = msg.Profile == colorprofile.NoTTY || msg.Profile == colorprofile.ASCII
		t.graphics.ObserveColorProfile(msg.Profile)
	}
	return false
}

func (m *Model) terminalProgramStatus() ansi.ProgramStatus {
	status := ansi.ProgramStatus{State: ansi.ProgramStateIdle, App: "bits"}
	switch {
	case m.shown != nil && m.shown.waiting() && m.op.stop != stopAll:
		status.State, status.Kind = ansi.ProgramStateBlocked, ansi.ProgramStatusKindQuestion
		if _, ok := m.shown.(*approvalAsk); ok {
			status.Kind = ansi.ProgramStatusKindPermission
		}
	case m.op.busy() || m.conversationTask.running() || m.mode == ModeTermInit:
		status.State = ansi.ProgramStateWorking
	case m.commandPrompt != nil:
		status.State, status.Kind = ansi.ProgramStateBlocked, ansi.ProgramStatusKindQuestion
	case m.terminal.outcome != "":
		status.State = m.terminal.outcome
	}
	return status
}

// terminalView lets Bubble Tea emit status with the frame, preserving ordering
// during fast transitions and restoring it after terminal suspension.
func (m *Model) terminalView(view tea.View) tea.View {
	view.ReportFocus = true
	if m.widgets.closed {
		return view
	}
	if m.resumeCommand != nil && m.state.ConversationID != "" {
		view.ProgramResume = m.resumeCommand(m.state.ConversationID)
	}
	return m.terminal.view(view, m.terminalProgramStatus(), m.workspaceDisplayPath, m.state.Title)
}

// view titles the window after the workspace and the conversation, either of
// which may be empty, and reports status.
func (t *terminal) view(view tea.View, status ansi.ProgramStatus, workspaceDisplayPath, title string) tea.View {
	view.ProgramStatus = &status
	view.WindowTitle = "Bits"
	if status.State == ansi.ProgramStateWorking {
		view.WindowTitle = t.styles.Chat.StatusSpinner.Frame(t.frame*2) + " Bits"
	}
	if workspaceDisplayPath != "" {
		view.WindowTitle += " | " + ansi.Truncate(escape.SingleLine(filepath.Base(workspaceDisplayPath)), 80, "…")
	}
	if title != "" {
		view.WindowTitle += " | " + ansi.Truncate(escape.SingleLine(title), 80, "…")
	}
	if status.State == ansi.ProgramStateWorking {
		// Value is ignored for indeterminate progress. Changing it once a
		// second refreshes Ghostty's progress timeout through the renderer.
		view.ProgressBar = tea.NewProgressBar(tea.ProgressBarIndeterminate, t.frame/10)
	}
	return view
}

// One clock animates the title and keeps the terminal's progress bar alive,
// including when the transcript is hidden or has not received its first token.
func (m *Model) syncTerminalStatus() tea.Cmd {
	if m.widgets.closed {
		return nil // the closing view clears terminal state in the final frame
	}
	return m.terminal.sync(m.terminalProgramStatus().State)
}

// sync runs the clock while the program works.
func (t *terminal) sync(state ansi.ProgramState) tea.Cmd {
	if state != ansi.ProgramStateWorking {
		t.frame = 0
		return nil
	}
	if t.tickPending {
		return nil
	}
	t.tickPending = true
	return tea.Tick(terminalTickInterval, func(time.Time) tea.Msg { return terminalTickMsg{} })
}

func (m *Model) observeTerminalOutcome(ev agent.Event) tea.Cmd {
	if m.op.kind != opTurn || !ev.Terminal() {
		return nil
	}
	switch {
	case m.op.stop == stopAll || ev.Kind == agent.EventCanceled:
		m.terminal.outcome = ""
	case ev.Kind == agent.EventError:
		m.terminal.outcome = ansi.ProgramStateError
	case ev.Kind == agent.EventDone:
		m.terminal.outcome = ansi.ProgramStateDone
		if !m.terminal.focused {
			return tea.Raw(ansi.Notify("Bits finished"))
		}
	}
	return nil
}
