package tui

import (
	"context"

	tea "charm.land/bubbletea/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	loginui "github.com/datadog-labs/bits-cli/internal/tui/login"
	"github.com/datadog-labs/bits-cli/internal/tui/splash"
	"github.com/datadog-labs/bits-cli/internal/tui/styles"
	"github.com/datadog-labs/bits-cli/internal/workspace"
)

// Startup is the program's first model when chat needs a login. Login and chat
// share one Bubble Tea program so the alternate screen stays up across OAuth:
// once login completes, Startup builds the chat, hands it the terminal, and
// returns it from Update, which makes it the program's model.
type Startup struct {
	login *loginui.Model
	// build makes the chat once login has persisted credentials.
	build func(context.Context) (*Model, error)
	ctx   context.Context
	// buildTask is the running build. Quitting stops it, so its result drops.
	buildTask task
	stopping  bool
	err       error  // why the build failed
	chat      *Model // the chat Startup handed off to

	terminal             terminal
	workspaceDisplayPath string
}

type chatBuiltMsg struct {
	generation uint64
	chat       *Model
	err        error
}

// NewStartup shows login, then builds the chat with build, which runs off the
// Bubble Tea goroutine with a context that ends if the user quits first.
func NewStartup(ctx context.Context, ws *workspace.Workspace, login *loginui.Model, build func(context.Context) (*Model, error)) *Startup {
	s := &Startup{login: login, build: build, ctx: ctx, terminal: newTerminal()}
	if ws != nil {
		s.workspaceDisplayPath = ws.DisplayPath()
	}
	return s
}

// Init probes the terminal during login so the logo is ready at the handoff.
func (s *Startup) Init() tea.Cmd {
	return tea.Batch(s.login.Init(), s.terminal.graphics.Query())
}

// Update routes msg to login, notes what the terminal reports, and returns the
// chat once it is built.
func (s *Startup) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	s.terminal.update(msg)
	if cmd, ok := s.terminal.images.Handle(msg); ok {
		return s, cmd
	}
	var cmd tea.Cmd
	switch msg := msg.(type) {
	case tea.FocusMsg, tea.BlurMsg, terminalTickMsg:
		// The terminal handled them above.
	case uv.PrimaryDeviceAttributesEvent, tea.TerminalVersionMsg, uv.CellSizeEvent, uv.KittyGraphicsEvent, tea.ColorProfileMsg:
		if s.terminal.observe(msg) {
			cmd = s.terminal.images.Enqueue(splash.Transmit())
		}
	case loginui.CompletedMsg:
		cmd = s.startBuild()
	case chatBuiltMsg:
		// Stopping advances the generation, so a stopped build's chat drops.
		if msg.generation != s.buildTask.gen {
			if msg.chat != nil {
				msg.chat.Detach()
			}
			break
		}
		s.buildTask.done()
		if msg.err != nil {
			s.err = msg.err
			cmd = tea.Quit
			break
		}
		s.chat = msg.chat
		return s.chat, s.chat.adopt(s.terminal)
	default:
		if isCtrlZ(msg) {
			cmd = tea.Suspend
			break
		}
		cmd = s.updateLogin(msg)
	}
	return s, tea.Batch(cmd, s.syncTerminalStatus())
}

func (s *Startup) startBuild() tea.Cmd {
	if s.buildTask.running() || s.stopping {
		return nil
	}
	build := s.build
	ctx, generation := s.buildTask.start(s.ctx, 0)
	return func() tea.Msg {
		chat, err := build(ctx)
		return chatBuiltMsg{generation: generation, chat: chat, err: err}
	}
}

// updateLogin passes msg to login, keeping the size and theme chat starts with.
func (s *Startup) updateLogin(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		s.terminal.width, s.terminal.height = msg.Width, msg.Height
	case tea.BackgroundColorMsg:
		s.terminal.styles = styles.Default(msg.IsDark())
	}
	_, cmd := s.login.Update(msg)
	if isCtrlC(msg) || s.login.Canceled() {
		s.stopping = true
		s.buildTask.stop()
	}
	return cmd
}

// View shows login, titled like chat.
func (s *Startup) View() tea.View {
	view := s.login.View()
	view.ReportFocus = true
	if s.stopping || s.err != nil {
		return view
	}
	return s.terminal.view(view, s.programStatus(), s.workspaceDisplayPath, "")
}

// programStatus waits on the user to sign in, then works while chat builds.
func (s *Startup) programStatus() ansi.ProgramStatus {
	if s.buildTask.running() {
		return ansi.ProgramStatus{State: ansi.ProgramStateWorking, App: "bits"}
	}
	return ansi.ProgramStatus{State: ansi.ProgramStateBlocked, Kind: ansi.ProgramStatusKindAuth, App: "bits"}
}

func (s *Startup) syncTerminalStatus() tea.Cmd {
	if s.stopping || s.err != nil {
		return nil // the closing view clears terminal state in the final frame
	}
	return s.terminal.sync(s.programStatus().State)
}

// Err reports why login did not reach chat: loginui.ErrCanceled when the user
// canceled it, or the error building chat failed with. It is nil when the user
// quit while chat was being built.
func (s *Startup) Err() error {
	if s.login.Canceled() {
		return loginui.ErrCanceled
	}
	return s.err
}

// Detach detaches the chat Startup handed off to, if any; see Model.Detach.
func (s *Startup) Detach() {
	s.terminal.graphics.Close()
	if s.chat != nil {
		s.chat.Detach()
	}
}
