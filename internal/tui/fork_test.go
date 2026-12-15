package tui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tui/chat"
	"github.com/datadog-labs/bits-cli/internal/tui/components"
)

const forkSourceID = "12345678-1234-1234-1234-123456781234"

// tuiForkBackend serves the source's history from source and every other
// history from the resume backend's queue.
type tuiForkBackend struct {
	*resumeBackend
	source    []assistant.Message
	calls     int
	messageID string
	err       error

	watched chan string
	replay  []assistant.Message
}

func (b *tuiForkBackend) Subscribe(ctx context.Context, id string, _ assistant.SubscribeOptions, fn func(assistant.Message) error) error {
	if b.watched != nil {
		b.watched <- id
	}
	for _, m := range b.replay {
		if err := fn(m); err != nil {
			return err
		}
	}
	if err := fn(assistant.AssistantMessage(assistant.ContentReplayComplete, assistant.Content{Type: assistant.ContentReplayComplete})); err != nil {
		return err
	}
	<-ctx.Done()
	return ctx.Err()
}

func (b *tuiForkBackend) ConversationHistory(ctx context.Context, in assistant.ConversationHistoryInput) (*assistant.ConversationHistoryResponse, error) {
	if in.ConversationID == forkSourceID {
		return history(b.source...), nil
	}
	return b.resumeBackend.ConversationHistory(ctx, in)
}

func (b *tuiForkBackend) ForkConversation(_ context.Context, _, messageID string) (*assistant.ConversationSummary, error) {
	b.calls++
	b.messageID = messageID
	if b.err != nil {
		return nil, b.err
	}
	return &assistant.ConversationSummary{ID: resumeConversationID, ConversationID: resumeConversationID}, nil
}

// forkResult runs a /fork with no prompt to pick through to its result.
func forkResult(t *testing.T, m *Model, cmd tea.Cmd) forkResultMsg {
	t.Helper()
	cmd = m.applyForkPoints(cmd().(forkPointsMsg))
	if cmd == nil || m.commandPrompt != nil {
		t.Fatal("fork asked for a prompt")
	}
	return cmd().(forkResultMsg)
}

func TestForkPicksPrompt(t *testing.T) {
	prompt := func(id, text string) assistant.Message {
		return assistant.Message{Role: "user", MessageID: id, Content: assistant.TextContent(text)}
	}
	answer := func(id string, forkable bool) assistant.Message {
		message := assistant.AssistantMessage(id, assistant.TextContent("answer"))
		message.Forkable = forkable
		return message
	}
	three := []assistant.Message{prompt("p1", "first"), answer("a1", true), prompt("p2", "stopped"), answer("a2", false), prompt("p3", "third"), answer("a3", true)}
	for _, tc := range []struct {
		name   string
		source []assistant.Message
		keys   []rune // nil forks without asking
		stale  bool
		other  bool // /turbo's prompt opens while the source loads
		forked bool
		want   string
	}{
		{name: "one prompt", source: three[:2], forked: true},
		{name: "no earlier fork point", source: three[2:], forked: true},
		{name: "latest", source: three, keys: []rune{tea.KeyEnter}, forked: true},
		{name: "earlier skips unforkable turn", source: three, keys: []rune{tea.KeyDown, tea.KeyEnter}, forked: true, want: "a1"},
		{name: "dismissed", source: three, keys: []rune{tea.KeyDown, tea.KeyEscape}},
		{name: "conversation changed", source: three, keys: []rune{tea.KeyDown, tea.KeyEnter}, stale: true},
		{name: "another prompt open", source: three, other: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &tuiForkBackend{resumeBackend: newResumeBackend(), source: tc.source}
			b.histories <- resumeHistoryReply{response: history(answer("copy", false))}
			e := agent.New(b, agent.Config{ConversationID: forkSourceID})
			defer e.Close()
			m := New(Config{Engine: e})
			m.setMode(ModeChat)
			defer m.Detach()
			_, cmd := m.dispatchCommand("fork", "")
			if tc.other {
				m.dispatchCommand("turbo", "")
			}
			cmd = m.applyForkPoints(cmd().(forkPointsMsg))
			if tc.other {
				if _, replaced := m.commandPrompt.form.(*forkPrompt); replaced || cmd != nil || m.op.busy() {
					t.Fatalf("replaced=%v cmd=%v busy=%v", replaced, cmd != nil, m.op.busy())
				}
				return
			}
			if (tc.keys == nil) != (m.commandPrompt == nil) {
				t.Fatalf("asked=%v, want asked=%v", m.commandPrompt != nil, tc.keys != nil)
			}
			if tc.keys != nil {
				if m.op.busy() {
					t.Fatal("prompt kept the operation")
				}
				if tc.stale {
					m.conversationEpoch++
				}
				for _, key := range tc.keys {
					cmd, _ = m.updateCommandPrompt(tea.KeyPressMsg(tea.Key{Code: key}))
				}
				if m.commandPrompt != nil {
					t.Fatal("prompt stayed open")
				}
			}
			if !tc.forked {
				if cmd != nil || b.calls != 0 || m.op.busy() {
					t.Fatalf("forked: calls=%d busy=%v", b.calls, m.op.busy())
				}
				return
			}
			m.applyForkResult(cmd().(forkResultMsg))
			if b.calls != 1 || b.messageID != tc.want || m.state.ConversationID != resumeConversationID {
				t.Fatalf("calls=%d messageID=%q conversation=%s notices=%+v", b.calls, b.messageID, m.state.ConversationID, m.notices)
			}
		})
	}
}

func TestForkPromptKeepsSelectionVisible(t *testing.T) {
	choices := []agent.ForkPoint{{Prompt: "latest"}, {Prompt: "middle", MessageID: "a2"}, {Prompt: "oldest\nprompt", MessageID: "a1"}}
	p := newForkPrompt(choices)
	e := agent.New(newResumeBackend(), agent.Config{})
	defer e.Close()
	m := New(Config{Engine: e})
	defer m.Detach()
	p.SetStyles(m.terminal.styles)
	p.Update(tea.KeyPressMsg(tea.Key{Code: tea.KeyUp})) // wraps to the oldest
	view, answerable := p.Layout(components.Slot{Width: 60, Height: 5})
	if !answerable || !strings.Contains(view, "oldest prompt") || strings.Contains(view, "latest") {
		t.Fatalf("answerable=%v view:\n%s", answerable, view)
	}
	if _, answerable = p.Layout(components.Slot{Width: 60, Height: 4}); answerable {
		t.Fatal("answerable without a row")
	}
}

func TestForkSwitchesInPlace(t *testing.T) {
	b := &tuiForkBackend{resumeBackend: newResumeBackend()}
	response := history(assistant.AssistantMessage("copy", assistant.TextContent("Copied answer")))
	response.Data.Attributes.ForkedFrom = &assistant.ForkedFrom{ConversationID: forkSourceID, ForkMessageID: "copy"}
	b.histories <- resumeHistoryReply{response: response}
	e := agent.New(b, agent.Config{ConversationID: forkSourceID})
	defer e.Close()
	m := New(Config{Engine: e})
	m.setMode(ModeChat)
	defer m.Detach()
	commands := &fakeCommands{running: 1}
	m.backgroundCommands.source = commands
	list := m.list
	_, cmd := m.dispatchCommand("branch", "")
	if cmd == nil || m.mode != ModeChat || !m.op.busy() {
		t.Fatalf("fork did not start in place: cmd=%v mode=%v op=%+v notices=%+v", cmd != nil, m.mode, m.op, m.notices)
	}
	m.editor.Focus()
	m.editor.Update(tea.PasteMsg{Content: "next draft"})
	m.applyForkResult(forkResult(t, m, cmd))
	if m.state.ConversationID != resumeConversationID || m.list != list || m.op.busy() || m.editor.Value() != "next draft" {
		t.Fatalf("fork state id=%s list=%v busy=%v draft=%q notices=%+v", m.state.ConversationID, m.list == list, m.op.busy(), m.editor.Value(), m.notices)
	}
	notices := m.transcriptNotices()
	// The fork marker, then the notice of the commands the fork stopped.
	if len(notices) != 2 || notices[0].Notice.Level != chat.NoticeFork || notices[0].After != m.state.Blocks[len(m.state.Blocks)-1].ID {
		t.Fatalf("notices=%+v", m.notices)
	}
	if !strings.Contains(notices[0].Notice.Text, forkSourceID) {
		t.Fatal("missing original identity")
	}
	// The source conversation's background commands do not follow the fork.
	if commands.stopped != 1 || notices[1].Notice.Text != "Opened the fork. Stopped 1 background command." {
		t.Fatalf("fork stopped %d commands, notices=%+v", commands.stopped, m.notices)
	}
}

func TestForkLoadFailureKeepsSourceAndCreatedID(t *testing.T) {
	b := &tuiForkBackend{resumeBackend: newResumeBackend()}
	b.histories <- resumeHistoryReply{err: errors.New("offline")}
	e := agent.New(b, agent.Config{ConversationID: forkSourceID})
	defer e.Close()
	m := New(Config{Engine: e})
	m.setMode(ModeChat)
	defer m.Detach()
	commands := &fakeCommands{running: 1}
	m.backgroundCommands.source = commands
	_, cmd := m.dispatchCommand("fork", "")
	m.applyForkResult(forkResult(t, m, cmd))
	if m.state.ConversationID != forkSourceID || m.op.busy() || b.calls != 1 || commands.stopped != 0 {
		t.Fatal("failure changed state")
	}
	if !strings.Contains(m.notices[len(m.notices)-1].Notice.Text, resumeConversationID) {
		t.Fatal("lost created fork identity")
	}
}

func TestForkGuards(t *testing.T) {
	for _, kind := range []string{"empty", "busy", "arguments", "duplicate"} {
		t.Run(kind, func(t *testing.T) {
			b := &tuiForkBackend{resumeBackend: newResumeBackend()}
			e := agent.New(b, agent.Config{ConversationID: forkSourceID})
			defer e.Close()
			m := New(Config{Engine: e})
			defer m.Detach()
			argument := ""
			switch kind {
			case "empty":
				m.state.ConversationID = ""
			case "busy":
				m.op.kind = opRestore
			case "arguments":
				argument = "name"
			case "duplicate":
				_, _ = m.dispatchCommand("fork", "")
				defer m.op.cancel()
			}
			_, cmd := m.dispatchCommand("fork", argument)
			if cmd != nil || b.calls != 0 {
				t.Fatal("guard started work")
			}
		})
	}
}

func TestForkCancellationAndFollowUps(t *testing.T) {
	for _, action := range []string{"cancel", "new", "logout", "quit", "stale"} {
		t.Run(action, func(t *testing.T) {
			b := &tuiForkBackend{resumeBackend: newResumeBackend()}
			b.histories <- resumeHistoryReply{response: history(assistant.AssistantMessage("copy", assistant.TextContent("Copied answer")))}
			e := agent.New(b, agent.Config{ConversationID: forkSourceID})
			defer e.Close()
			m := New(Config{Engine: e})
			defer m.Detach()
			_, cmd := m.dispatchCommand("fork", "")
			msg := forkResult(t, m, cmd)
			switch action {
			case "cancel":
				m.cancelOperation()
			case "new":
				m.requestNewConversation()
			case "logout":
				m.logout = func(context.Context) (bool, error, error) { return true, nil, nil }
				m.requestLogout()
			case "quit":
				m.quit()
			case "stale":
				m.op.gen++
				defer m.op.cancel()
			}
			m.applyForkResult(msg)
			if m.state.ConversationID == resumeConversationID {
				t.Fatal("canceled fork installed")
			}
			switch action {
			case "new":
				if m.state.ConversationID != "" || m.op.busy() {
					t.Fatal("new did not drain")
				}
				if !strings.Contains(m.notices[len(m.notices)-1].Notice.Text, resumeConversationID) {
					t.Fatal("new conversation lost fork recovery notice")
				}
			case "logout":
				if m.op.kind != opLogout {
					t.Fatal("logout did not drain")
				}
				m.op.cancel()
			case "stale":
				if m.op.kind != opFork {
					t.Fatal("stale result ended newer operation")
				}
			default:
				if m.op.busy() {
					t.Fatal("cancel did not drain")
				}
				if !strings.Contains(m.notices[len(m.notices)-1].Notice.Text, resumeConversationID) {
					t.Fatal("lost created ID after cancellation")
				}
			}
		})
	}
}

func TestForkDoesNotResumeCopiedTools(t *testing.T) {
	b := &tuiForkBackend{resumeBackend: newResumeBackend()}
	call := assistant.AssistantMessage("pending", assistant.Content{Type: assistant.ContentClientToolCall, Tool: &assistant.ToolPayload{ToolCallID: "pending", IsClientSide: true, Metadata: &assistant.ToolMetadata{Name: "input", Input: "{}"}}})
	response := history(call)
	response.Data.Attributes.ForkedFrom = &assistant.ForkedFrom{ConversationID: forkSourceID, ForkMessageID: call.MessageID}
	b.histories <- resumeHistoryReply{response: response}
	toolSet, err := agent.NewToolSet(agent.Tool{Definition: assistant.ClientTool{Name: "input"}, Resumable: true, Handler: func(context.Context, agent.ToolCall) (agent.ToolResult, error) {
		t.Error("fork executed copied tool")
		return agent.ToolResult{}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	e := agent.New(b, agent.Config{ConversationID: forkSourceID})
	defer e.Close()
	m := New(Config{Engine: e, Tools: toolSet})
	defer m.Detach()
	_, cmd := m.dispatchCommand("fork", "")
	follow := m.applyForkResult(forkResult(t, m, cmd))
	if follow != nil || m.op.busy() || e.OperationActive() {
		t.Fatal("fork started an operation")
	}
	if e.SettleRestoredTools(toolSet) {
		t.Fatal("copied call remained resumable")
	}
	if len(m.state.Blocks) != 1 || m.state.Blocks[0].Tool.Status != agent.ToolCancelled {
		t.Fatal("copied call was not settled")
	}
}

// blockedForkHistory blocks reading the history of one conversation until
// the read is canceled.
type blockedForkHistory struct {
	*tuiForkBackend
	blocked string
	started chan struct{}
}

func (b *blockedForkHistory) ConversationHistory(ctx context.Context, in assistant.ConversationHistoryInput) (*assistant.ConversationHistoryResponse, error) {
	if in.ConversationID != b.blocked {
		return b.tuiForkBackend.ConversationHistory(ctx, in)
	}
	close(b.started)
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestForkCancelStopsHistoryRead(t *testing.T) {
	for _, blocked := range []string{forkSourceID, resumeConversationID} {
		t.Run(blocked, func(t *testing.T) {
			b := &blockedForkHistory{tuiForkBackend: &tuiForkBackend{resumeBackend: newResumeBackend()}, blocked: blocked, started: make(chan struct{})}
			e := agent.New(b, agent.Config{ConversationID: forkSourceID})
			defer e.Close()
			m := New(Config{Engine: e})
			defer m.Detach()
			_, cmd := m.dispatchCommand("fork", "")
			if blocked == resumeConversationID {
				cmd = m.applyForkPoints(cmd().(forkPointsMsg))
			}
			results := make(chan tea.Msg, 1)
			go func() { results <- cmd() }()
			select {
			case <-b.started:
			case <-time.After(5 * time.Second):
				t.Fatal("history did not start")
			}
			m.cancelOperation()
			select {
			case result := <-results:
				switch result := result.(type) {
				case forkPointsMsg:
					m.applyForkPoints(result)
				case forkResultMsg:
					m.applyForkResult(result)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("history request was not canceled")
			}
			if m.op.busy() || m.state.ConversationID != forkSourceID {
				t.Fatal("cancellation did not preserve source")
			}
			// Canceling the source read creates nothing; canceling the copy's
			// load still reports the created copy.
			created := blocked == resumeConversationID
			if (b.calls == 1) != created {
				t.Fatalf("fork sent %d times", b.calls)
			}
			if created && !strings.Contains(m.notices[len(m.notices)-1].Notice.Text, resumeConversationID) {
				t.Fatalf("lost created ID: %+v", m.notices)
			}
		})
	}
}

func TestForkMarkerReconstructedFromHistory(t *testing.T) {
	b := newResumeBackend()
	response := history(assistant.AssistantMessage("copy", assistant.TextContent("COPIED")), assistant.AssistantMessage("later", assistant.TextContent("LATER")))
	response.Data.Attributes.ForkedFrom = &assistant.ForkedFrom{ConversationID: forkSourceID, ForkMessageID: "copy", SourceTitle: "Source title"}
	b.histories <- resumeHistoryReply{response: response}
	e := agent.New(b, agent.Config{})
	defer e.Close()
	conversation, err := e.LoadConversation(context.Background(), resumeConversationID)
	if err != nil {
		t.Fatal(err)
	}
	if err = e.InstallConversation(context.Background(), conversation); err != nil {
		t.Fatal(err)
	}
	m := New(Config{Engine: e})
	defer m.Detach()
	m.list.SetWidth(100)
	m.list.SetHeight(20)
	m.syncTranscript()
	m.syncTranscript()
	doc := m.list.Document()
	if strings.Count(doc, "Forked conversation") != 1 || !strings.Contains(doc, "Source title") || !strings.Contains(doc, resumeConversationID) {
		t.Fatalf("missing/duplicate marker: %s", doc)
	}
	if strings.Index(doc, "COPIED") >= strings.Index(doc, "Forked conversation") || strings.Index(doc, "Forked conversation") >= strings.Index(doc, "LATER") {
		t.Fatalf("wrong boundary: %s", doc)
	}
	if len(m.notices) != 0 {
		t.Fatal("persisted marker duplicated into local notices")
	}
}

func TestForkTimeoutDoesNotAdviseRetry(t *testing.T) {
	b := &tuiForkBackend{resumeBackend: newResumeBackend(), err: &assistant.APIError{StatusCode: 504}}
	e := agent.New(b, agent.Config{ConversationID: forkSourceID})
	defer e.Close()
	m := New(Config{Engine: e})
	defer m.Detach()
	_, cmd := m.dispatchCommand("fork", "")
	m.applyForkResult(forkResult(t, m, cmd))
	for _, n := range m.notices {
		if strings.Contains(strings.ToLower(n.Notice.Text), "please try again") {
			t.Fatal("fork timeout advises duplicate mutation")
		}
	}
}

func TestWatchUnparksAfterLoadOutcomes(t *testing.T) {
	prompt := func(id, text string) assistant.Message {
		return assistant.Message{Role: "user", MessageID: id, Content: assistant.TextContent(text)}
	}
	answer := func(id string) assistant.Message {
		m := assistant.AssistantMessage(id, assistant.TextContent("answer"))
		m.Forkable = true
		return m
	}
	two := []assistant.Message{prompt("p1", "first"), answer("a1"), prompt("p2", "second"), answer("a2")}
	copiedCall := assistant.AssistantMessage("pending", assistant.Content{
		Type: assistant.ContentClientToolCall,
		Tool: &assistant.ToolPayload{ToolCallID: "pending", IsClientSide: true, Metadata: &assistant.ToolMetadata{Name: "input", Input: "{}"}},
	})
	for _, tc := range []struct {
		name      string
		fork      bool
		source    []assistant.Message
		keys      []rune
		messageID string
	}{
		{name: "fork", fork: true, source: two[:2]},
		{name: "fork at chosen prompt", fork: true, source: two, keys: []rune{tea.KeyDown, tea.KeyEnter}, messageID: "a1"},
		{name: "esc at restore completion"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := &tuiForkBackend{resumeBackend: newResumeBackend(), source: tc.source, watched: make(chan string, 4)}
				resp, startID := history(assistant.AssistantMessage("saved", assistant.TextContent("saved history"))), resumeConversationID
				if tc.fork {
					startID, resp, b.replay = forkSourceID, history(copiedCall), []assistant.Message{copiedCall}
					resp.Data.Attributes.ForkedFrom = &assistant.ForkedFrom{ConversationID: forkSourceID, ForkMessageID: copiedCall.MessageID}
				}
				b.histories <- resumeHistoryReply{response: resp}
				toolSet, err := agent.NewToolSet(agent.Tool{Definition: assistant.ClientTool{Name: "input"}, Resumable: true, Handler: func(context.Context, agent.ToolCall) (agent.ToolResult, error) {
					t.Error("fork executed copied tool")
					return agent.ToolResult{}, nil
				}})
				if err != nil {
					t.Fatal(err)
				}
				e := agent.New(b, agent.Config{ConversationID: startID, Reconnect: true})
				t.Cleanup(e.Close)
				m := New(Config{Engine: e, Tools: toolSet})
				t.Cleanup(m.Detach)
				if tc.fork {
					_, cmd := m.dispatchCommand("fork", "")
					if tc.keys == nil {
						m.applyForkResult(forkResult(t, m, cmd))
					} else {
						m.applyForkPoints(cmd().(forkPointsMsg))
						for _, key := range tc.keys {
							cmd, _ = m.updateCommandPrompt(tea.KeyPressMsg(tea.Key{Code: key}))
						}
						m.applyForkResult(cmd().(forkResultMsg))
					}
				} else {
					m.setMode(ModeChat)
					events, unsub := e.Subscribe()
					t.Cleanup(unsub)
					ctx, cancel := context.WithCancel(t.Context())
					m.begin(opRestore, cancel)
					if m.op.run, err = e.Restore(ctx); err != nil {
						t.Fatal(err)
					}
					synctest.Wait()
					m.handleKey(tea.KeyPressMsg(tea.Key{Code: tea.KeyEscape}))
					for ev := range agent.Follow(events, m.op.run) {
						m.applyRunEvent(ev)
					}
				}
				synctest.Wait()
				st := e.State()
				if st.ConversationID != resumeConversationID || m.op.busy() || b.messageID != tc.messageID || len(b.watched) == 0 || <-b.watched != resumeConversationID {
					t.Fatalf("state=%q busy=%v messageID=%q watched=%d", st.ConversationID, m.op.busy(), b.messageID, len(b.watched))
				}
				if tc.fork && (st.Fork.SourceID != forkSourceID || len(st.Blocks) != 1 || st.Blocks[0].ID.Scope != agent.ScopeCopied || st.Fork.After != st.Blocks[0].ID || st.Blocks[0].Tool.Status != agent.ToolCancelled) {
					t.Fatalf("fork after replay: fork=%+v blocks=%+v", st.Fork, st.Blocks)
				}
			})
		})
	}
}
