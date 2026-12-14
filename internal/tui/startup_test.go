package tui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/agent/fake"
	"github.com/datadog-labs/bits-cli/internal/tui/chat"
	"github.com/datadog-labs/bits-cli/internal/tui/graphics"
	loginui "github.com/datadog-labs/bits-cli/internal/tui/login"
)

// Login commands may also contain terminal status reports and a progress tick.
func startupChatResult(t *testing.T, cmd tea.Cmd) chatBuiltMsg {
	t.Helper()
	for _, msg := range flattenMsgs(t, cmd) {
		if built, ok := msg.(chatBuiltMsg); ok {
			return built
		}
	}
	t.Fatal("login command produced no chat result")
	return chatBuiltMsg{}
}

// newFakeChat builds a chat on the fake backend, as startup does after login.
func newFakeChat(context.Context) (*Model, error) {
	return New(Config{Engine: agent.New(fake.New(), agent.Config{})}), nil
}

func TestStartupLoginHandsOffToChat(t *testing.T) {
	loginModel := loginui.New(context.Background(), nil)
	builds := 0
	root := NewStartup(context.Background(), nil, loginModel, func(ctx context.Context) (*Model, error) {
		builds++
		return newFakeChat(ctx)
	})

	_, _ = root.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	_, _ = root.Update(tea.BackgroundColorMsg{Color: lipgloss.Color("#FFFFFF")})
	loginView := root.View()
	if !loginView.AltScreen || loginView.MouseMode != tea.MouseModeCellMotion {
		t.Fatalf("login view alt=%t mouse=%v", loginView.AltScreen, loginView.MouseMode)
	}

	root.terminal.graphics.Support = graphics.Supported // as the probe during login found
	model, cmd := root.Update(loginui.CompletedMsg{})
	if model != root || cmd == nil || builds != 0 {
		t.Fatalf("completion model=%p root=%p cmd=%v calls=%d", model, root, cmd != nil, builds)
	}
	model, initCmd := root.Update(startupChatResult(t, cmd))
	chat, ok := model.(*Model)
	if !ok || initCmd == nil {
		t.Fatalf("chat result returned %T and init=%v, want the chat initialized", model, initCmd != nil)
	}
	if builds != 1 || chat.mode != ModeChat {
		t.Fatalf("calls=%d mode=%v", builds, chat.mode)
	}
	if chat.terminal.width != 80 || chat.terminal.height != 24 || chat.list.Width() != 80 {
		t.Fatalf("cached layout width=%d height=%d list=%d", chat.terminal.width, chat.terminal.height, chat.list.Width())
	}
	if chat.terminal.styles.IsDark {
		t.Fatal("light terminal theme was lost during handoff")
	}
	// The splash upload may still be in flight on Startup's queue.
	if chat.terminal.graphics.Support != graphics.Supported || chat.terminal.images != root.terminal.images {
		t.Fatal("handoff lost graphics detection or the image queue")
	}
	chatView := chat.View()
	if !chatView.AltScreen || chatView.MouseMode != chat.chatMouseMode {
		t.Fatalf("chat view alt=%t mouse=%v", chatView.AltScreen, chatView.MouseMode)
	}

	_, _ = chat.Update(tea.KeyPressMsg{Code: 'x', Text: "x"})
	if got := chat.editor.Value(); got != "x" {
		t.Fatalf("editor value = %q, want focused input after handoff", got)
	}
}

// An external draft waits through login and fills the composer at the
// handoff, still unsent.
func TestStartupLoginKeepsExternalPrompt(t *testing.T) {
	root := NewStartup(context.Background(), nil, loginui.New(context.Background(), nil), func(context.Context) (*Model, error) {
		return New(Config{Engine: agent.New(fake.New(), agent.Config{}), ExternalPrompt: "from a link"}), nil
	})
	_, _ = root.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	_, cmd := root.Update(loginui.CompletedMsg{})
	model, _ := root.Update(startupChatResult(t, cmd))
	m, ok := model.(*Model)
	if !ok || m.mode != ModeChat {
		t.Fatalf("model = %T, want chat after the handoff", model)
	}
	if got := m.editor.Value(); got != "from a link" || !strings.Contains(ansi.Strip(m.View().Content), "Prompt from an external link") {
		t.Fatalf("editor = %q, want the draft under the warning:\n%s", got, ansi.Strip(m.View().Content))
	}
	if m.op.busy() || m.initialPrompt != "" || len(m.state.UserPrompts()) != 0 {
		t.Fatalf("operation = %v, initial prompt = %q; want nothing sent", m.op.kind, m.initialPrompt)
	}
}

// A detached model's subscription ends while the engine lives on, even with
// the turn's events still queued.
func TestDetachEndsTheEngineSubscription(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		engine := agent.New(fake.New(), agent.Config{})
		defer engine.Close() // the bubble requires its goroutines to exit
		m := New(Config{Engine: engine})
		if _, err := engine.StartTurn(context.Background(), agent.TurnInput{Message: "hello"}); err != nil {
			t.Fatal(err)
		}
		m.Detach()
		synctest.Wait()
		if _, ok := <-m.events; ok {
			t.Fatal("the subscription outlived Detach")
		}
	})
}

// runStartupProgram launches root inside a synctest bubble and ensures early
// assertion failures still stop the program and drain Bubble Tea's detached
// Tick/Blink timers before the bubble exits.
func runStartupProgram(t *testing.T, loginModel *loginui.Model) (*tea.Program, *synchronizedBuffer, <-chan error) {
	t.Helper()
	output := &synchronizedBuffer{}
	root := NewStartup(t.Context(), nil, loginModel, func(context.Context) (*Model, error) {
		m := New(Config{Engine: agent.New(fake.New(), agent.Config{})})
		t.Cleanup(m.engine.Close)
		return m, nil
	})
	program := tea.NewProgram(root,
		tea.WithInput(bytes.NewReader(nil)),
		tea.WithOutput(output),
		tea.WithWindowSize(80, 24),
		tea.WithEnvironment([]string{"TERM=xterm-256color"}),
		tea.WithoutSignalHandler(),
	)
	done := make(chan error, 1)
	exited := make(chan struct{})
	go func() {
		_, err := program.Run()
		done <- err
		close(exited)
	}()
	t.Cleanup(func() {
		program.Kill()
		<-exited
		// Advance the virtual clock past pending Bubble Tea Tick/Blink timers so
		// their detached command goroutines finish before the synctest bubble exits.
		time.Sleep(time.Second)
	})
	return program, output, done
}

func TestStartupHandoffKeepsOneAltScreenSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		loginModel := loginui.New(t.Context(), func(context.Context, string, <-chan string, func(loginui.BrowserStatus)) error {
			return nil
		})
		program, output, done := runStartupProgram(t, loginModel)

		waitForOutput(t, output, "Choose your Datadog site")
		program.Send(tea.KeyPressMsg{Code: tea.KeyEnter})
		waitForOutput(t, output, "Authentication complete")
		waitForOutput(t, output, "Ask Bits…")
		program.Quit()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			program.Kill()
			t.Fatal("program did not stop")
		}

		terminalOutput := output.String()
		if got := strings.Count(terminalOutput, ansi.SetModeAltScreenSaveCursor); got != 1 {
			t.Errorf("alternate-screen enters = %d, want 1", got)
		}
		if got := strings.Count(terminalOutput, ansi.ResetModeAltScreenSaveCursor); got != 1 {
			t.Errorf("alternate-screen exits = %d, want one final teardown", got)
		}
		plain := ansi.Strip(terminalOutput)
		loginAt := strings.Index(plain, "Choose your Datadog site")
		completeAt := strings.Index(plain, "Authentication complete")
		chatAt := strings.Index(plain, "Ask Bits…")
		enterAt := strings.Index(terminalOutput, ansi.SetModeAltScreenSaveCursor)
		rawLoginAt := strings.Index(terminalOutput, "Choose your Datadog site")
		rawChatAt := strings.Index(terminalOutput, "Ask Bits…")
		exitAt := strings.Index(terminalOutput, ansi.ResetModeAltScreenSaveCursor)
		if loginAt < 0 || completeAt <= loginAt || chatAt <= completeAt ||
			enterAt < 0 || rawLoginAt <= enterAt || rawChatAt <= rawLoginAt || exitAt <= rawChatAt {
			t.Fatalf("render order login=%d complete=%d chat=%d enter=%d raw-login=%d raw-chat=%d exit=%d",
				loginAt, completeAt, chatAt, enterAt, rawLoginAt, rawChatAt, exitAt)
		}
	})
}

// synchronizedBuffer permits deterministic observation while Bubble Tea's
// renderer is still writing from its own goroutine.
type synchronizedBuffer struct {
	mu sync.Mutex
	bytes.Buffer
}

func (b *synchronizedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.Write(p)
}

func (b *synchronizedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.String()
}

func waitForOutput(t *testing.T, output *synchronizedBuffer, text string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(ansi.Strip(output.String()), text) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("terminal output did not contain %q", text)
}

func TestStartupHandoffTinyTerminalShowsBoundedResizePrompt(t *testing.T) {
	for _, size := range []struct{ width, height int }{{10, 2}, {24, 4}} {
		t.Run(fmt.Sprintf("%dx%d", size.width, size.height), func(t *testing.T) {
			root := NewStartup(context.Background(), nil, loginui.New(context.Background(), nil), newFakeChat)
			_, _ = root.Update(tea.WindowSizeMsg{Width: size.width, Height: size.height})
			_, build := root.Update(loginui.CompletedMsg{})
			chat, _ := root.Update(startupChatResult(t, build))
			view := chat.View().Content
			if !strings.Contains(ansi.Strip(view), "Resize") {
				t.Fatalf("view = %q, want resize prompt", ansi.Strip(view))
			}
			lines := strings.Split(view, "\n")
			if len(lines) > size.height {
				t.Fatalf("height = %d, want <= %d", len(lines), size.height)
			}
			for _, line := range lines {
				if width := ansi.StringWidth(line); width > size.width {
					t.Fatalf("line width = %d, want <= %d", width, size.width)
				}
			}
		})
	}
}

func TestStartupLoginCompletionIsSingleFlight(t *testing.T) {
	builds := 0
	root := NewStartup(context.Background(), nil, loginui.New(context.Background(), nil), func(ctx context.Context) (*Model, error) {
		builds++
		return newFakeChat(ctx)
	})
	_, first := root.Update(loginui.CompletedMsg{})
	_, duplicate := root.Update(loginui.CompletedMsg{})
	if first == nil || duplicate != nil {
		t.Fatalf("first=%v duplicate=%v", first != nil, duplicate != nil)
	}
	model, _ := root.Update(startupChatResult(t, first))
	if chat, ok := model.(*Model); builds != 1 || !ok || chat.mode != ModeChat {
		t.Fatalf("builds=%d model=%T", builds, model)
	}
}

func TestStartupBuildErrorQuitsWithStoredError(t *testing.T) {
	want := errors.New("load persisted login")
	root := NewStartup(context.Background(), nil, loginui.New(context.Background(), nil), func(context.Context) (*Model, error) {
		return nil, want
	})
	_, cmd := root.Update(loginui.CompletedMsg{})
	_, quit := root.Update(startupChatResult(t, cmd))
	if !errors.Is(root.Err(), want) {
		t.Fatalf("startup error = %v", root.Err())
	}
	if _, ok := quit().(tea.QuitMsg); !ok {
		t.Fatalf("build failure command = %T, want tea.QuitMsg", quit())
	}
}

func TestControlCAfterCompletedLoginInvalidatesPendingBuild(t *testing.T) {
	buildStarted := make(chan struct{})
	buildCanceled := make(chan struct{})
	loginModel := loginui.New(context.Background(), func(context.Context, string, <-chan string, func(loginui.BrowserStatus)) error {
		return nil
	})
	root := NewStartup(context.Background(), nil, loginModel, func(ctx context.Context) (*Model, error) {
		close(buildStarted)
		<-ctx.Done()
		close(buildCanceled)
		return nil, ctx.Err()
	})
	_, loginCmd := root.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	for _, msg := range flattenMsgs(t, loginCmd) {
		_, _ = root.Update(msg)
	}
	if !loginModel.Completed() {
		t.Fatal("test login did not reach persisted completion")
	}
	_, buildCmd := root.Update(loginui.CompletedMsg{})
	buildResult := make(chan tea.Msg, 1)
	go func() { buildResult <- startupChatResult(t, buildCmd) }()
	<-buildStarted

	_, quit := root.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	if _, ok := quit().(tea.QuitMsg); !ok {
		t.Fatalf("cancel command = %T, want tea.QuitMsg", quit())
	}
	select {
	case <-buildCanceled:
	case <-time.After(time.Second):
		t.Fatal("pending chat build context was not canceled")
	}
	model, _ := root.Update(<-buildResult)
	if model != root || root.chat != nil || root.Err() != nil || !root.stopping {
		t.Fatalf("model=%T chat=%v startup error=%v stopping=%t",
			model, root.chat != nil, root.Err(), root.stopping)
	}
}

func TestStartupLoginCancellationRemainsProgramExit(t *testing.T) {
	builds := 0
	root := NewStartup(context.Background(), nil, loginui.New(context.Background(), nil), func(context.Context) (*Model, error) {
		builds++
		return nil, nil
	})
	_, quit := root.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	if !errors.Is(root.Err(), loginui.ErrCanceled) || builds != 0 {
		t.Fatalf("startup error=%v builds=%d", root.Err(), builds)
	}
	if _, ok := quit().(tea.QuitMsg); !ok {
		t.Fatalf("cancel command = %T, want tea.QuitMsg", quit())
	}
}

func TestStartupLoginInitializesConversationRestore(t *testing.T) {
	root := NewStartup(context.Background(), nil, loginui.New(context.Background(), nil), func(context.Context) (*Model, error) {
		return New(Config{Engine: agent.New(fake.New(), agent.Config{ConversationID: "conversation-1"})}), nil
	})
	_, cmd := root.Update(loginui.CompletedMsg{})
	model, initCmd := root.Update(startupChatResult(t, cmd))
	m, ok := model.(*Model)
	if !ok || initCmd == nil || m.mode != ModeChat || m.chatPhase != chat.PhaseLoading {
		t.Fatalf("model=%T init=%v", model, initCmd != nil)
	}
	if m.ConversationID() != "conversation-1" {
		t.Fatalf("conversation id = %q", m.ConversationID())
	}
}

func TestStartupPastedCallbackContinuesIntoChat(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const callback = "pasted callback address"
		loginModel := loginui.New(t.Context(), func(ctx context.Context, _ string, callbacks <-chan string, report func(loginui.BrowserStatus)) error {
			report(loginui.BrowserStatus{
				AuthorizationURL: "https://app.datadoghq.com/authorize",
				OpenError:        errors.New("SSH session has no graphical display"),
			})
			select {
			case got := <-callbacks:
				if got != callback {
					return fmt.Errorf("unexpected callback %q", got)
				}
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		program, output, done := runStartupProgram(t, loginModel)
		waitForOutput(t, output, "Choose your Datadog site")
		program.Send(tea.KeyPressMsg{Code: tea.KeyEnter})
		waitForOutput(t, output, "Paste the full address")
		program.Send(tea.PasteMsg{Content: callback})
		program.Send(tea.KeyPressMsg{Code: tea.KeyEnter})
		waitForOutput(t, output, "Ask Bits…")
		program.Quit()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("program did not stop")
		}
	})
}
