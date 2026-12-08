package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/datadog-labs/bits-cli/internal/agent/env"
	"github.com/datadog-labs/bits-cli/internal/assistant"
)

// scriptBackend is the test backend: Send i streams rounds[i], if any, and
// every request is recorded. It returns the request's conversation ID.
type scriptBackend struct {
	rounds [][]assistant.Message
	// title, when set, follows the final round as a title-only line.
	title string
	// After streaming the final round, Send closes started and, when hold is
	// set, waits for hold to close or the request to be cancelled.
	started chan struct{}
	hold    chan struct{}
	// err is returned by Send failOn (default the first), even if cancelled.
	err    error
	failOn int

	startOnce sync.Once
	opts      []assistant.SendOptions
	sent      []any
}

func (b *scriptBackend) Send(ctx context.Context, message any, opts assistant.SendOptions, emit func(assistant.AssistantResponse) error) (string, error) {
	b.opts = append(b.opts, opts)
	b.sent = append(b.sent, message)
	n := len(b.sent)
	id := opts.ConversationID
	if n <= len(b.rounds) {
		for _, m := range b.rounds[n-1] {
			var response assistant.AssistantResponse
			response.Data.Attributes.StructuredMessage = m
			if err := emit(response); err != nil {
				return id, err
			}
		}
	}
	if b.title != "" && n >= len(b.rounds) {
		var response assistant.AssistantResponse
		response.Data.Attributes.ConversationTitle = b.title
		if err := emit(response); err != nil {
			return id, err
		}
	}
	held := false
	if n >= len(b.rounds) {
		if b.started != nil {
			b.startOnce.Do(func() { close(b.started) })
		}
		if b.hold != nil {
			held = true
			select {
			case <-b.hold:
			case <-ctx.Done():
			}
		}
	}
	if b.err != nil && n == max(b.failOn, 1) {
		return id, b.err
	}
	if held {
		return id, ctx.Err()
	}
	return id, nil
}

// last returns the options of the latest request.
func (b *scriptBackend) last() assistant.SendOptions {
	if len(b.opts) == 0 {
		return assistant.SendOptions{}
	}
	return b.opts[len(b.opts)-1]
}

// userContexts returns the custom user context of every request.
func (b *scriptBackend) userContexts() []string {
	contexts := make([]string, len(b.opts))
	for i, opts := range b.opts {
		contexts[i] = opts.CustomUserContext
	}
	return contexts
}

// responses returns the client tool response batches sent as follow-ups.
func (b *scriptBackend) responses() [][]assistant.ClientToolResponse {
	var batches [][]assistant.ClientToolResponse
	for _, message := range b.sent {
		if batch, ok := message.([]assistant.ClientToolResponse); ok {
			batches = append(batches, batch)
		}
	}
	return batches
}

// userMessages returns the user messages sent to one conversation.
func (b *scriptBackend) userMessages(conversationID string) []string {
	var messages []string
	for i, message := range b.sent {
		if text, ok := message.(string); ok && b.opts[i].ConversationID == conversationID {
			messages = append(messages, text)
		}
	}
	return messages
}

func textMsg(id, text string) assistant.Message {
	return assistant.AssistantMessage(id, assistant.TextContent(text))
}

func serverCallMsg(callID, name, input string) assistant.Message {
	return assistant.AssistantMessage(callID, assistant.ToolCallContent(callID, name, input))
}

func clientCallMsg(callID, name, input string) assistant.Message {
	content := assistant.ToolCallContent(callID, name, input)
	content.Type = assistant.ContentClientToolCall
	return assistant.AssistantMessage(callID, content)
}

// toolRounds asks for a client call "call-<name>" to each tool in one round,
// then answers.
func toolRounds(names ...string) [][]assistant.Message {
	calls := make([]assistant.Message, len(names))
	for i, name := range names {
		calls[i] = clientCallMsg("call-"+name, name, `{}`)
	}
	return [][]assistant.Message{calls, {textMsg("answer", "done")}}
}

func TestContextIsSentOnlyWithTheUserMessage(t *testing.T) {
	backend := &scriptBackend{rounds: toolRounds("read")}
	tools, err := NewToolSet(Tool{
		Definition: assistant.ClientTool{Name: "read"},
		Handler: func(context.Context, ToolCall) (ToolResult, error) {
			return ToolResult{Output: "ok"}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	engine := New(backend, Config{PermissionsMode: ModeSkipPermissions})
	turnContext := &assistant.AssistantContext{Entities: []assistant.ContextEntity{{
		Type: "dashboard", ID: "dash-1", Label: "Checkout overview",
	}}}
	drain(t, engine, TurnInput{Message: "inspect", Tools: tools, Context: turnContext})
	drain(t, engine, TurnInput{Message: "next turn", Tools: tools})

	if len(backend.opts) != 3 {
		t.Fatalf("requests = %d, want 3", len(backend.opts))
	}
	if !reflect.DeepEqual(backend.opts[0].Context, turnContext) {
		t.Fatalf("user message context = %#v, want %#v", backend.opts[0].Context, turnContext)
	}
	if backend.opts[1].Context != nil || backend.opts[2].Context != nil {
		t.Fatalf("tool answers or the next turn carried context: %#v, %#v", backend.opts[1].Context, backend.opts[2].Context)
	}
}

func TestUserContextIsSentOnlyWhenTheConversationLacksIt(t *testing.T) {
	backend := &scriptBackend{rounds: toolRounds("read")}
	tools, err := NewToolSet(Tool{
		Definition: assistant.ClientTool{Name: "read"},
		Handler: func(context.Context, ToolCall) (ToolResult, error) {
			return ToolResult{Output: "ok"}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	localEnv := "env-a"
	userContext := func(context.Context, env.Capabilities) string { return localEnv }
	engine := New(backend, Config{PermissionsMode: ModeSkipPermissions, UserContext: userContext})
	turn := func() {
		drain(t, engine, TurnInput{Message: "hi", Tools: tools})
	}

	turn() // tool call, then continuation
	turn()
	localEnv = "env-b"
	turn()
	if err := engine.NewConversation(); err != nil {
		t.Fatal(err)
	}
	turn()

	if err := engine.InstallConversation(context.Background(), &Conversation{id: "restored", transcript: NewTranscript()}); err != nil {
		t.Fatal(err)
	}
	turn()

	want := []string{"env-a", "", "", "env-b", "env-b", "env-b"}
	if got := backend.userContexts(); !reflect.DeepEqual(got, want) {
		t.Fatalf("user contexts = %q, want %q", got, want)
	}
}

// drain runs one turn to its end and returns its events, passing each to
// observe first. The engine is idle once drain returns.
func drain(t *testing.T, e *Engine, in TurnInput, observe ...func(Event)) []Event {
	t.Helper()
	var evs []Event
	for ev := range turnEvents(e, t.Context(), in) {
		for _, fn := range observe {
			fn(ev)
		}
		evs = append(evs, ev)
	}
	return evs
}

// follow subscribes, starts an operation, and forwards its run's events until
// its terminal event, or a claim error alone, then closes the channel.
func follow(e *Engine, start func() (RunID, error)) <-chan Event {
	events, unsubscribe := e.Subscribe()
	run, err := start()
	out := make(chan Event)
	go func() {
		defer close(out)
		defer unsubscribe()
		if err != nil {
			out <- Event{Kind: EventError, Err: err}
			return
		}
		for ev := range Follow(events, run) {
			out <- ev
		}
	}()
	return out
}

func turnEvents(e *Engine, ctx context.Context, in TurnInput) <-chan Event {
	return follow(e, func() (RunID, error) { return e.StartTurn(ctx, in) })
}

func resumeEvents(e *Engine, ctx context.Context, in TurnInput) <-chan Event {
	return follow(e, func() (RunID, error) { return e.ResumePendingTools(ctx, in) })
}

func restoreEvents(e *Engine, ctx context.Context) <-chan Event {
	return follow(e, func() (RunID, error) { return e.Restore(ctx) })
}

// collect gathers the events of an operation already started until its
// channel closes.
func collect(ch <-chan Event) []Event {
	var evs []Event
	for ev := range ch {
		evs = append(evs, ev)
	}
	return evs
}

// superseded keeps the last of each run of events that supersede each other,
// as a slow consumer's subscription may deliver them.
func superseded(evs []Event) []Event {
	var kept []Event
	for _, ev := range evs {
		if n := len(kept); n > 0 && ev.supersedes(kept[n-1]) {
			kept[n-1] = ev
			continue
		}
		kept = append(kept, ev)
	}
	return kept
}

func TestEngineInfersMissingClientIdentityForRegisteredStreamedTool(t *testing.T) {
	for _, test := range []struct {
		name  string
		known bool
		want  bool
	}{
		{name: "omitted marker", want: true},
		{name: "explicit server marker", known: true, want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			backend := &scriptBackend{rounds: [][]assistant.Message{{assistant.AssistantMessage("started", assistant.Content{
				Type: assistant.ContentToolCallStarted,
				Tool: &assistant.ToolPayload{ToolCallID: "read-1", ToolName: "read_file", HasClientSide: test.known},
			})}}}
			tools, err := NewToolSet(Tool{
				Definition: assistant.ClientTool{Name: "read_file"},
				Handler:    func(context.Context, ToolCall) (ToolResult, error) { return ToolResult{}, nil },
			})
			if err != nil {
				t.Fatal(err)
			}
			events := drain(t, New(backend, Config{PermissionsMode: ModeSkipPermissions}), TurnInput{Message: "read", Tools: tools})
			var got *ToolBlock
			for _, event := range events {
				if event.Kind != EventState {
					continue
				}
				for _, block := range event.State.Blocks {
					if block.Tool != nil && block.ToolCallID() == "read-1" {
						value := *block.Tool
						got = &value
					}
				}
			}
			if got == nil || got.IsClientSide != test.want {
				t.Fatalf("streamed tool = %+v, want IsClientSide=%v", got, test.want)
			}
		})
	}
}

func stateBlock(event Event, id string) (Block, bool) {
	if event.Kind != EventState {
		return Block{}, false
	}
	for _, block := range event.State.Blocks {
		if block.ToolCallID() == id {
			return block, true
		}
	}
	return Block{}, false
}

func stateHasAssistant(event Event) bool {
	if event.Kind != EventState {
		return false
	}
	for _, block := range event.State.Blocks {
		if block.Role == assistant.RoleAssistant {
			return true
		}
	}
	return false
}

func TestSnapshotDerivesTranscriptViewState(t *testing.T) {
	e := New(&scriptBackend{}, Config{})
	e.transcript.AppendMessage(assistant.AssistantMessage("tool", assistant.ToolCallContent("call-1", "search", "{}")))
	if _, ok := e.transcript.MarkAwaitingApproval("call-1", ApprovalPrompt{}); !ok {
		t.Fatal("MarkAwaitingApproval did not update tool")
	}
	e.transcript.AppendMessage(assistant.AssistantMessage("text", assistant.TextContent("partial")))

	snapshot := e.state()
	if !snapshot.HasStreamingContent() {
		t.Fatal("HasStreamingContent() = false, want true for open assistant text")
	}
	pending := snapshot.PendingApprovals()
	if len(pending) != 1 || pending[0].ToolCallID() != "call-1" {
		t.Fatalf("PendingApprovals() = %+v, want call-1", pending)
	}
}

func TestSnapshotUserPrompts(t *testing.T) {
	user := func(text string) Block {
		return Block{Role: assistant.RoleUser, Kind: assistant.KindText, Markdown: &assistant.MarkdownPayload{Content: text}}
	}
	answer := Block{Role: assistant.RoleAssistant, Kind: assistant.KindText, Markdown: &assistant.MarkdownPayload{Content: "answer"}}
	withContext := user(" ")
	withContext.Context = []assistant.ContextEntity{{Type: assistant.EntityImageURL, ID: "data:image/png;base64,AAAA"}}
	for _, test := range []struct {
		name   string
		blocks []Block
		want   []UserPrompt
	}{
		{name: "empty transcript"},
		{
			name:   "user text in order, repeats kept",
			blocks: []Block{user("a"), answer, user("b\nc"), user("b\nc")},
			want:   []UserPrompt{{Text: "a"}, {Text: "b\nc"}, {Text: "b\nc"}},
		},
		{
			name:   "blank and body-less user blocks skipped",
			blocks: []Block{user(" "), {Role: assistant.RoleUser, Kind: assistant.KindText}, user("kept")},
			want:   []UserPrompt{{Text: "kept"}},
		},
		{
			name:   "an attachment-only prompt is kept with empty text",
			blocks: []Block{withContext},
			want:   []UserPrompt{{Context: withContext.Context}},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := (State{Blocks: test.blocks}).UserPrompts(); !reflect.DeepEqual(got, test.want) {
				t.Fatalf("UserPrompts() = %q, want %q", got, test.want)
			}
		})
	}
}

// coalesced returns evs as a consumer that read none of them yet receives
// them, so sequences do not depend on how fast the test reads.
func coalesced(evs []Event) []Event {
	var out []Event
	for _, ev := range evs {
		if n := len(out); n > 0 && ev.supersedes(out[n-1]) {
			out[n-1] = ev
		} else {
			out = append(out, ev)
		}
	}
	return out
}

func kinds(evs []Event) []EventKind {
	ks := make([]EventKind, len(evs))
	for i, e := range evs {
		ks[i] = e.Kind
	}
	return ks
}

type streamedInputState struct {
	phase string
	delta string
	final string
}

func TestEngineReducesClientToolInputBeforeEventAndHandler(t *testing.T) {
	backend := &scriptBackend{rounds: [][]assistant.Message{{
		assistant.AssistantMessage("tool-call", assistant.Content{Type: assistant.ContentToolCallStarted, Tool: &assistant.ToolPayload{
			ToolCallID: "call-1", ToolName: "preview", IsClientSide: true,
		}}),
		assistant.AssistantMessage("tool-call", assistant.Content{Type: assistant.ContentToolCallInputDelta, Tool: &assistant.ToolPayload{ToolCallID: "call-1", PartialJSON: `{"value":`}}),
		assistant.AssistantMessage("tool-call", assistant.Content{Type: assistant.ContentToolCallInputDelta, Tool: &assistant.ToolPayload{ToolCallID: "call-1", PartialJSON: `"delta"}`}}),
		clientCallMsg("call-1", "preview", `{"value":"final"}`),
	}, {textMsg("answer", "done")}}}
	reducerCalls := 0
	handlerSawReducer := false
	// The handler holds its result until the test saw the final reduced
	// state: the result's snapshot clears it and could supersede it.
	release := make(chan struct{})
	tools, err := NewToolSet(Tool{
		Definition: assistant.ClientTool{Name: "preview"},
		InputReducer: func(_ context.Context, update ToolInputUpdate, prior any) any {
			reducerCalls++
			state := &streamedInputState{phase: update.Name, delta: update.Delta, final: update.FinalInput}
			if previous, ok := prior.(*streamedInputState); ok {
				state.phase = previous.phase + "+" + state.phase
			}
			return state
		},
		Handler: func(ctx context.Context, _ ToolCall) (ToolResult, error) {
			handlerSawReducer = reducerCalls == 4
			select {
			case <-release:
			case <-ctx.Done():
			}
			return ToolResult{Output: "ok"}, nil
		},
	}, Tool{
		Definition: assistant.ClientTool{Name: "ordinary"},
		Handler:    func(context.Context, ToolCall) (ToolResult, error) { return ToolResult{}, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var final *streamedInputState
	for event := range turnEvents(New(backend, Config{PermissionsMode: ModeSkipPermissions}), ctx, TurnInput{Message: "go", Tools: tools}) {
		if block, ok := stateBlock(event, "call-1"); ok && final == nil {
			if state, ok := block.Tool.RenderState.(*streamedInputState); ok && state.final != "" {
				final = state
				close(release)
			}
		}
	}
	if len(backend.opts) != 2 {
		t.Fatalf("backend requests = %d, want initial and continuation", len(backend.opts))
	}
	for _, opts := range backend.opts {
		if len(opts.ClientTools) != 2 || !opts.ClientTools[0].StreamInput || opts.ClientTools[1].StreamInput {
			t.Fatalf("per-tool streaming flags = %+v", opts.ClientTools)
		}
	}
	if reducerCalls != 4 {
		t.Fatalf("reducer calls = %d, want 4", reducerCalls)
	}
	if !handlerSawReducer {
		t.Fatal("handler ran before all streamed input reductions")
	}
	if final == nil || final.final != `{"value":"final"}` {
		t.Fatalf("final reducer state = %#v, want final input", final)
	}
}

func TestEngineDoesNotReduceServerToolCall(t *testing.T) {
	backend := &scriptBackend{rounds: [][]assistant.Message{{serverCallMsg("call-1", "preview", `{"value":"server"}`)}}}
	reducerCalls := 0
	tools, err := NewToolSet(Tool{
		Definition: assistant.ClientTool{Name: "preview"},
		InputReducer: func(context.Context, ToolInputUpdate, any) any {
			reducerCalls++
			return struct{}{}
		},
		Handler: func(context.Context, ToolCall) (ToolResult, error) { return ToolResult{}, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	drain(t, New(backend, Config{PermissionsMode: ModeSkipPermissions}), TurnInput{Message: "go", Tools: tools})
	if reducerCalls != 0 {
		t.Fatalf("server-side tool triggered %d reductions", reducerCalls)
	}
	if len(backend.opts) == 0 || !backend.opts[0].ClientTools[0].StreamInput {
		t.Fatalf("per-tool streaming not requested for reducer-backed tool: %+v", backend.opts)
	}
}

func TestEnginePreservesPerToolInputStreaming(t *testing.T) {
	backend := &scriptBackend{}
	tools, err := NewToolSet(Tool{
		Definition: assistant.ClientTool{Name: "ordinary", StreamInput: true},
		Handler:    func(context.Context, ToolCall) (ToolResult, error) { return ToolResult{}, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	e := New(backend, Config{PermissionsMode: ModeSkipPermissions})
	_ = drain(t, e, TurnInput{Message: "go", Tools: tools})
	if len(backend.opts) == 0 || !backend.opts[0].ClientTools[0].StreamInput {
		t.Fatalf("caller-provided per-tool streaming was disabled: %+v", backend.opts)
	}
}

func TestConcurrentTurnReturnsOperationError(t *testing.T) {
	gate := make(chan struct{})
	e := New(&scriptBackend{hold: gate}, Config{})
	ch := turnEvents(e, context.Background(), TurnInput{Message: "one"})
	events := drain(t, e, TurnInput{Message: "two"})
	if len(events) != 1 || events[0].Kind != EventError || !errors.Is(events[0].Err, ErrOperationActive) {
		t.Fatalf("overlap events = %+v, want ErrOperationActive", events)
	}
	close(gate)
	_ = collect(ch)
}

func TestTurnEmitsEventSequence(t *testing.T) {
	usage := assistant.AssistantMessage("m1", assistant.TextContent(""))
	usage.Results = &assistant.Results{Usage: &assistant.Usage{TokensUsed: 5}}
	b := &scriptBackend{
		rounds: [][]assistant.Message{{textMsg("m1", "Hello"), textMsg("m1", " world"), usage}},
	}
	e := New(b, Config{})

	evs := coalesced(drain(t, e, TurnInput{Message: "hi"}))
	want := []EventKind{EventState, EventConversation, EventState, EventState, EventUsage, EventConversation, EventState, EventDone}
	if got := kinds(evs); !reflect.DeepEqual(got, want) {
		t.Fatalf("event kinds = %v, want %v", got, want)
	}
	// The local echo and the new conversation's id come outside any send, so
	// no surface takes them for the backend's answer.
	if evs[0].Round != 0 || evs[1].Round != 0 || evs[2].Round != 0 || evs[3].Round != 1 {
		t.Fatalf("rounds = %d, %d, %d, %d; want the local echo and id outside any send, then round 1", evs[0].Round, evs[1].Round, evs[2].Round, evs[3].Round)
	}
	blocks := evs[3].State.Blocks
	if len(blocks) == 0 || blocks[len(blocks)-1].Markdown == nil || blocks[len(blocks)-1].Markdown.Content != "Hello world" {
		t.Fatalf("final text blocks = %+v", blocks)
	}
	if blocks[len(blocks)-1].Complete {
		t.Fatal("streaming transcript snapshot unexpectedly marked the answer complete")
	}
	// A new conversation's id is known before the backend responds, and the
	// response confirms it.
	id := evs[1].ConvID
	if !ValidConversationID(id) || b.opts[0].ConversationID != id || evs[5].ConvID != id {
		t.Fatalf("conv ids = %q then %q, sent %q", id, evs[5].ConvID, b.opts[0].ConversationID)
	}
	final := evs[6].State
	if len(final.Blocks) == 0 || !final.Blocks[len(final.Blocks)-1].Complete {
		t.Fatalf("final transcript = %+v, want completed answer", final.Blocks)
	}
	if final.ConversationID != id || final.Usage == nil || final.Usage.TokensUsed != 5 {
		t.Fatalf("final state = conversation %q, usage %+v; want %s and the reported usage", final.ConversationID, final.Usage, id)
	}
}

func TestBlocksRecordTheRunThatLastChangedThem(t *testing.T) {
	backend := &scriptBackend{rounds: [][]assistant.Message{{textMsg("a", "first")}, {textMsg("b", "second")}}}
	e := New(backend, Config{})
	defer e.Close()
	first := collect(turnEvents(e, context.Background(), TurnInput{Message: "one"}))[0].Run
	second := collect(turnEvents(e, context.Background(), TurnInput{Message: "two"}))[0].Run

	var got []RunID
	for _, b := range e.State().Blocks {
		got = append(got, b.Run)
	}
	if want := []RunID{first, first, second, second}; first == second || !slices.Equal(got, want) {
		t.Errorf("block runs = %v, want %v", got, want)
	}
}

func TestTurnRetainsConversationIDAfterBackendError(t *testing.T) {
	backendErr := errors.New("stream failed")
	e := New(&scriptBackend{
		err:    backendErr,
		rounds: [][]assistant.Message{{textMsg("m1", "partial")}},
	}, Config{})

	events := coalesced(drain(t, e, TurnInput{Message: "question"}))
	wantKinds := []EventKind{EventState, EventConversation, EventState, EventState, EventConversation, EventState, EventError}
	if got := kinds(events); !reflect.DeepEqual(got, wantKinds) {
		t.Fatalf("event kinds = %v, want %v", got, wantKinds)
	}
	id := events[1].ConvID
	if !ValidConversationID(id) || events[4].ConvID != id || !errors.Is(events[6].Err, backendErr) || !events[6].BackendFailure {
		t.Fatalf("terminal events = %+v", events[1:])
	}
	final := events[5].State.Blocks
	if len(final) == 0 || !final[len(final)-1].Complete {
		t.Fatalf("final transcript snapshot = %+v, want completed answer", final)
	}
	if got := e.State().ConversationID; got != id {
		t.Fatalf("conversation ID = %q", got)
	}
	blocks := e.State().Blocks
	if len(blocks) != 2 || !blocks[1].Complete {
		t.Fatalf("final blocks = %+v", blocks)
	}
}

func TestNewConversationIsLazyAndRetainsClientConfiguration(t *testing.T) {
	backend := &scriptBackend{title: "Old prompt"}
	opts := Config{
		ConversationID: "old-conversation",
		Model:          "retained-model",
		DebugTag:       "retained-debug-tag",
		MessageHistory: []json.RawMessage{json.RawMessage(`{"role":"user","content":"old history"}`)},
	}
	e := New(backend, opts)

	_ = drain(t, e, TurnInput{Message: "old prompt"})
	if state := e.State(); state.Title != "Old prompt" || len(state.Blocks) != 1 {
		t.Fatalf("title = %q, blocks = %+v; want the streamed title outside the transcript", state.Title, state.Blocks)
	}
	callsBeforeReset := len(backend.opts)
	if err := e.NewConversation(); err != nil {
		t.Fatal(err)
	}
	if len(backend.opts) != callsBeforeReset {
		t.Fatal("NewConversation made a backend request")
	}
	if got := e.State(); got.ConversationID != "" || got.Title != "" {
		t.Fatalf("conversation after reset = %q titled %q, want neither", got.ConversationID, got.Title)
	}
	if got := e.PreviousConversationID(); got != "old-conversation" {
		t.Fatalf("previous conversation id = %q, want old-conversation", got)
	}
	if len(e.transcript.Blocks()) != 0 {
		t.Fatalf("transcript after reset has %d blocks", len(e.transcript.Blocks()))
	}

	_ = drain(t, e, TurnInput{Message: "new prompt"})
	newID := e.State().ConversationID
	if !ValidConversationID(newID) || newID == "old-conversation" {
		t.Fatalf("new conversation id = %q, want a fresh client id", newID)
	}
	if got := backend.opts[len(backend.opts)-1]; got.ConversationID != newID ||
		len(got.MessageHistory) != 0 || got.Model != opts.Model ||
		got.DebugTag != opts.DebugTag {
		t.Fatalf("first new request options = %+v; process-wide configuration was not retained", got)
	}
	if got := backend.userMessages("old-conversation"); !reflect.DeepEqual(got, []string{"old prompt"}) {
		t.Fatalf("prior conversation was mutated: %v", got)
	}
	if got := backend.userMessages(newID); !reflect.DeepEqual(got, []string{"new prompt"}) {
		t.Fatalf("new conversation messages = %v", got)
	}
}

// A cancelled turn's last state carries the conversation the backend assigned,
// and a new conversation publishes its empty state outside any run.
func TestNewConversationRetainsIDDiscoveredDuringCancellation(t *testing.T) {
	backend := &scriptBackend{started: make(chan struct{}), hold: make(chan struct{})}
	e := New(backend, Config{})
	events, unsubscribe := e.Subscribe()
	defer unsubscribe()
	ctx, cancel := context.WithCancel(context.Background())
	run, err := e.StartTurn(ctx, TurnInput{Message: "cancel me"})
	if err != nil {
		t.Fatal(err)
	}
	<-backend.started
	cancel()
	var last State
	for ev := range Follow(events, run) {
		if ev.Kind == EventState {
			if ev.State.Version <= last.Version {
				t.Fatalf("published version %d after %d", ev.State.Version, last.Version)
			}
			last = ev.State
		}
	}

	if !ValidConversationID(last.ConversationID) || last.ConversationID != backend.opts[0].ConversationID {
		t.Fatalf("conversation id after cancellation = %q, want the one sent", last.ConversationID)
	}
	if err := e.NewConversation(); err != nil {
		t.Fatal(err)
	}
	if got := e.PreviousConversationID(); got != last.ConversationID {
		t.Fatalf("previous conversation id after reset = %q", got)
	}
	if ev := <-events; ev.Kind != EventState || ev.Run != 0 || ev.State.ConversationID != "" || len(ev.State.Blocks) != 0 {
		t.Fatalf("reset published %+v, want an empty conversation outside any run", ev)
	} else if ev.State.Version <= last.Version || e.State().Version != ev.State.Version {
		t.Fatalf("reset version = %d, previous = %d, State() = %d", ev.State.Version, last.Version, e.State().Version)
	}
}

// Cancellation settles the turn's unfinished tools, leaves earlier turns'
// tools untouched, and delivers that settled snapshot, then EventCanceled,
// even when the consumer has not read any of the turn's events yet. Each
// turn's events carry its own run.
func TestTurnCancellationSettlesUnfinishedTools(t *testing.T) {
	second := []assistant.Message{
		assistant.AssistantMessage("preview", assistant.Content{
			Type: assistant.ContentToolCallStarted,
			Tool: &assistant.ToolPayload{ToolCallID: "preview", ToolName: "write_file", IsClientSide: true},
		}),
		assistant.AssistantMessage("preview", assistant.Content{
			Type: assistant.ContentToolCallInputDelta,
			Tool: &assistant.ToolPayload{ToolCallID: "preview", PartialJSON: `{"path":"half.txt"}`},
		}),
		serverCallMsg("server", "search_logs", `{}`),
	}
	backend := &scriptBackend{
		rounds:  [][]assistant.Message{{serverCallMsg("prior", "old_tool", `{}`)}, second},
		started: make(chan struct{}), hold: make(chan struct{}),
	}
	engine := New(backend, Config{})
	first := drain(t, engine, TurnInput{Message: "first"})

	ctx, cancel := context.WithCancel(context.Background())
	events := turnEvents(engine, ctx, TurnInput{Message: "second"})
	<-backend.started
	cancel()
	evs := collect(events)

	if end := evs[len(evs)-1]; end.Kind != EventCanceled || !errors.Is(end.Err, context.Canceled) {
		t.Fatalf("last event = %+v, want EventCanceled", end)
	}
	for _, run := range []struct {
		evs  []Event
		want RunID
	}{{first, 1}, {evs, 2}} {
		for _, ev := range run.evs {
			if ev.Run != run.want {
				t.Fatalf("event %+v, want run %d", ev, run.want)
			}
		}
	}
	status := map[string]ToolStatus{}
	for _, block := range evs[len(evs)-2].State.Blocks {
		if block.Tool != nil {
			status[block.ToolCallID()] = block.Tool.Status
		}
	}
	if status["prior"] == ToolCancelled || status["preview"] != ToolCancelled || status["server"] != ToolCancelled {
		t.Fatalf("tool statuses = %v, want only this turn's tools cancelled", status)
	}
}

type stopBackend struct {
	scriptBackend
	stopHold chan struct{}
	mu       sync.Mutex
	stops    []string
	sends    int
	sending  int
	// overtook is set when a stop went out while a prompt was being sent.
	overtook bool
}

func (b *stopBackend) Send(ctx context.Context, message any, opts assistant.SendOptions, emit func(assistant.AssistantResponse) error) (string, error) {
	b.mu.Lock()
	b.sends++
	b.sending++
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		b.sending--
		b.mu.Unlock()
	}()
	return b.scriptBackend.Send(ctx, message, opts, emit)
}

func (b *stopBackend) Stop(_ context.Context, conversationID string) error {
	if b.stopHold != nil {
		<-b.stopHold
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.stops = append(b.stops, conversationID)
	b.overtook = b.overtook || b.sending > 0
	return nil
}

func (b *stopBackend) sent() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sends
}

func (b *stopBackend) stopped() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.stops)
}

type duplexStopBackend struct{ *stopBackend }

func (b duplexStopBackend) Stream(ctx context.Context, message string, opts assistant.SendOptions, fn func(assistant.AssistantResponse) error) error {
	_, err := b.Send(ctx, message, opts, fn)
	return err
}

func (duplexStopBackend) SubmitToolResults(context.Context, []assistant.ClientToolResponse) error {
	return nil
}

// fallbackStopBackend sends every turn through the regular API.
type fallbackStopBackend struct{ duplexStopBackend }

func (fallbackStopBackend) CanStream(string, assistant.SendOptions) bool { return false }

func TestStopConversationStopsOnlyASentTurn(t *testing.T) {
	answer := [][]assistant.Message{{textMsg("answer", "partial")}}
	for _, tc := range []struct {
		name   string
		rounds [][]assistant.Message
		// wrap, if set, serves the turns through a multi-agent client.
		wrap  func(*stopBackend) Backend
		stop  func(e *Engine, run RunID) error
		stops int
	}{
		{name: "after the first answer", rounds: answer, stop: (*Engine).stopNow, stops: 1},
		{name: "before the first answer", stop: (*Engine).stopNow, stops: 1},
		{name: "cancelled only", rounds: answer, stop: func(*Engine, RunID) error { return nil }},
		{name: "an earlier run", rounds: answer, stop: func(e *Engine, run RunID) error { return e.stopNow(run - 1) }},
		{name: "multi-agent stream", rounds: answer, wrap: func(b *stopBackend) Backend { return duplexStopBackend{b} }, stop: (*Engine).stopNow},
		{
			name: "regular turn on the multi-agent client", rounds: answer, stop: (*Engine).stopNow, stops: 1,
			wrap: func(b *stopBackend) Backend { return fallbackStopBackend{duplexStopBackend{b}} },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				backend := &stopBackend{}
				backend.rounds = [][]assistant.Message{nil}
				var b Backend = backend
				if tc.wrap != nil {
					b = tc.wrap(backend)
				}
				e := New(b, Config{ConversationID: "conversation"})
				defer e.Close()
				drain(t, e, TurnInput{Message: "earlier"})
				backend.rounds = append(backend.rounds, tc.rounds...)
				backend.started, backend.hold = make(chan struct{}), make(chan struct{})
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				events, unsubscribe := e.Subscribe()
				defer unsubscribe()
				run, err := e.StartTurn(ctx, TurnInput{Message: "long answer"})
				if err != nil {
					t.Fatal(err)
				}
				<-backend.started
				stopped := make(chan error, 1)
				go func() { stopped <- tc.stop(e, run) }()
				synctest.Wait()
				cancel()
				if err := <-stopped; err != nil {
					t.Fatal(err)
				}
				for range Follow(events, run) {
				}

				var want []string
				for range tc.stops {
					want = append(want, e.State().ConversationID)
				}
				if got := backend.stopped(); !slices.Equal(got, want) || backend.overtook {
					t.Fatalf("stops = %q, overtaking the prompt: %t, want %q after it", got, backend.overtook, want)
				}
			})
		})
	}
}

// mixedStopBackend streams every prompt but "first" as a multi-agent stream.
type mixedStopBackend struct {
	mu        sync.Mutex
	stops     int
	sendStart chan struct{}
	release   chan struct{}
	streaming chan struct{}
}

func (b *mixedStopBackend) Send(ctx context.Context, _ any, opts assistant.SendOptions, emit func(assistant.AssistantResponse) error) (string, error) {
	var r assistant.AssistantResponse
	r.Data.Attributes.StructuredMessage = textMsg("a1", "first answer")
	if err := emit(r); err != nil {
		return opts.ConversationID, err
	}
	close(b.sendStart)
	select {
	case <-b.release:
	case <-ctx.Done():
		return opts.ConversationID, ctx.Err()
	}
	return opts.ConversationID, nil
}

func (b *mixedStopBackend) Stream(ctx context.Context, _ string, _ assistant.SendOptions, _ func(assistant.AssistantResponse) error) error {
	close(b.streaming)
	<-ctx.Done()
	return ctx.Err()
}

func (*mixedStopBackend) SubmitToolResults(context.Context, []assistant.ClientToolResponse) error {
	return nil
}

func (*mixedStopBackend) CanStream(message string, _ assistant.SendOptions) bool {
	return message != "first"
}

func (b *mixedStopBackend) Stop(context.Context, string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.stops++
	return nil
}

func TestStopConversationSkipsAStreamAfterARegularTurnInTheRun(t *testing.T) {
	b := &mixedStopBackend{sendStart: make(chan struct{}), release: make(chan struct{}), streaming: make(chan struct{})}
	e := New(b, Config{ConversationID: "conversation"})
	defer e.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events, unsubscribe := e.Subscribe()
	defer unsubscribe()
	run, err := e.StartTurn(ctx, TurnInput{Message: "first"})
	if err != nil {
		t.Fatal(err)
	}
	<-b.sendStart
	if _, err := e.Queue(TurnInput{Message: "second"}); err != nil {
		t.Fatal(err)
	}
	close(b.release)
	<-b.streaming
	stopped := make(chan error, 1)
	go func() { stopped <- e.stopNow(run) }()
	cancel()
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	for range Follow(events, run) {
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.stops != 0 {
		t.Fatalf("stops = %d during the run's multi-agent stream, want 0", b.stops)
	}
}

// A stop's retry could also stop the next prompt in the conversation.
func TestNextPromptWaitsForAStopInFlight(t *testing.T) {
	for _, tc := range []struct {
		name            string
		newConversation bool
		sendsWhileStop  int
	}{
		{name: "same conversation", sendsWhileStop: 1},
		{name: "another conversation", newConversation: true, sendsWhileStop: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				backend := &stopBackend{stopHold: make(chan struct{})}
				backend.started, backend.hold = make(chan struct{}), make(chan struct{})
				e := New(backend, Config{ConversationID: "conversation"})
				defer e.Close()
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				first, err := e.StartTurn(ctx, TurnInput{Message: "stopped"})
				if err != nil {
					t.Fatal(err)
				}
				<-backend.started
				stopped := make(chan error, 1)
				go func() { stopped <- e.stopNow(first) }()
				cancel()
				synctest.Wait()
				if tc.newConversation {
					if err := e.NewConversation(); err != nil {
						t.Fatal(err)
					}
				}

				next, cancelNext := context.WithCancel(context.Background())
				defer cancelNext()
				if _, err := e.StartTurn(next, TurnInput{Message: "next"}); err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if got := backend.sent(); got != tc.sendsWhileStop {
					t.Fatalf("sends while the stop is in flight = %d, want %d", got, tc.sendsWhileStop)
				}
				close(backend.stopHold)
				if err := <-stopped; err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if got := backend.sent(); got != 2 {
					t.Fatalf("sends after the stop = %d, want 2", got)
				}
				if got := backend.stopped(); !slices.Equal(got, []string{"conversation"}) {
					t.Fatalf("stops = %q, want only the first conversation's", got)
				}
				cancelNext()
				if tc.newConversation {
					synctest.Wait()
					later, cancelLater := context.WithCancel(context.Background())
					defer cancelLater()
					if _, err := e.StartTurn(later, TurnInput{Message: "later"}); err != nil {
						t.Fatal(err)
					}
					synctest.Wait()
					if got := backend.sent(); got != 3 {
						t.Fatalf("sends of a later prompt there = %d, want 3", got)
					}
					cancelLater()
				}
			})
		})
	}
}

func (e *Engine) stopNow(run RunID) error { return e.StopConversation(context.Background(), run) }

// Esc while the prompt is prepared keeps it from going out at all, and a
// stop for the earlier run must not stop it.
func TestStopConversationWhilePreparingHoldsThePrompt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend := &stopBackend{}
		backend.rounds = [][]assistant.Message{nil}
		preparing, prepared := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(prepared) })
		turns := 0
		e := New(backend, Config{
			ConversationID: "conversation",
			UserContext: func(context.Context, env.Capabilities) string {
				if turns++; turns == 2 {
					close(preparing)
					<-prepared
				}
				return ""
			},
		})
		defer e.Close()
		defer release()
		drain(t, e, TurnInput{Message: "earlier"})
		backend.started, backend.hold = make(chan struct{}), make(chan struct{})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		events, unsubscribe := e.Subscribe()
		defer unsubscribe()
		run, err := e.StartTurn(ctx, TurnInput{Message: "long answer"})
		if err != nil {
			t.Fatal(err)
		}
		<-preparing
		if err := e.stopNow(run - 1); err != nil || len(backend.stopped()) != 0 {
			t.Fatalf("stop of the earlier run = %v with stops %q, want none", err, backend.stopped())
		}
		expired, expire := context.WithCancel(context.Background())
		expire()
		if err := e.StopConversation(expired, run); !errors.Is(err, context.Canceled) || len(backend.stopped()) != 0 {
			t.Fatalf("stop while the run runs = %v with stops %q, want it to wait", err, backend.stopped())
		}
		stopped := make(chan error, 1)
		go func() { stopped <- e.stopNow(run) }()
		synctest.Wait()
		release()
		synctest.Wait()
		if got := backend.sent(); got != 1 {
			t.Fatalf("sends = %d, want only the earlier prompt", got)
		}
		cancel()
		if err := <-stopped; err != nil {
			t.Fatal(err)
		}
		for range Follow(events, run) {
		}
		if got := backend.stopped(); backend.sent() != 1 || len(got) != 0 {
			t.Fatalf("sends = %d, stops = %q, want neither for this prompt", backend.sent(), got)
		}
	})
}

// A turn cancelled while preparing its request never reaches the backend: its
// final snapshot is outside any send, so consumers see no backend round.
func TestTurnCancelledBeforeSendPublishesOutsideAnyRound(t *testing.T) {
	backend := &scriptBackend{}
	engine := New(backend, Config{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	evs := collect(turnEvents(engine, ctx, TurnInput{Message: "never sent"}))

	if end := evs[len(evs)-1]; end.Kind != EventCanceled {
		t.Fatalf("last event = %+v, want EventCanceled", end)
	}
	for _, ev := range evs {
		if ev.Round != 0 {
			t.Fatalf("event %+v, want round 0 before any backend send", ev)
		}
	}
	if len(backend.opts) != 0 {
		t.Fatalf("backend received %d sends, want none", len(backend.opts))
	}
}

// A subscription sees every run's events, as following each run does. Ending
// a subscription closes it even if its consumer stopped reading.
func TestSubscribeSpansRuns(t *testing.T) {
	e := New(&scriptBackend{rounds: [][]assistant.Message{
		{assistant.AssistantMessage("one", assistant.TextContent("first"))},
		{assistant.AssistantMessage("two", assistant.TextContent("second"))},
	}}, Config{})
	defer e.Close()
	sub, unsubscribe := e.Subscribe()
	defer unsubscribe()
	unread, drop := e.Subscribe()
	runs := append(drain(t, e, TurnInput{Message: "one"}), drain(t, e, TurnInput{Message: "two"})...)
	var got []Event
	for ev := range sub {
		if got = append(got, ev); ev.Run == 2 && ev.Terminal() {
			break
		}
	}
	if got, want := coalesced(got), coalesced(runs); !reflect.DeepEqual(got, want) {
		t.Fatalf("subscription = %v, want the runs' events %v", kinds(got), kinds(want))
	}
	drop()
	_ = collect(unread) // returns once the channel closes
}

func TestNewConversationRejectsActiveTurnWithoutMutation(t *testing.T) {
	gate := make(chan struct{})
	e := New(&scriptBackend{hold: gate}, Config{ConversationID: "old"})
	turn := turnEvents(e, context.Background(), TurnInput{Message: "busy"})
	if err := e.NewConversation(); !errors.Is(err, ErrOperationActive) {
		t.Fatalf("NewConversation error = %v, want ErrOperationActive", err)
	}
	if got := e.State().ConversationID; got != "old" {
		t.Fatalf("active reset changed conversation id to %q", got)
	}
	close(gate)
	_ = collect(turn)
}

func TestRestoreEmitsSingleSnapshot(t *testing.T) {
	resp := &assistant.ConversationHistoryResponse{}
	resp.Data.Type = "conversation-history-response"
	resp.Data.Attributes.Messages = []assistant.Message{
		assistant.AssistantMessage("m1", assistant.TextContent("Hello")),
		assistant.AssistantMessage("turn", assistant.Content{Type: assistant.ContentTurnStatus, TurnStatus: &assistant.TurnStatusPayload{Status: "ended"}}),
		assistant.AssistantMessage("stop", assistant.Content{Type: assistant.ContentUserStop, Stop: &assistant.StopPayload{Content: "stopped"}}),
		assistant.AssistantMessage("internal", assistant.Content{Type: assistant.ContentProviderCompaction, Compaction: &assistant.CompactionPayload{Summary: "private"}}),
		assistant.AssistantMessage("m2", assistant.TextContent("World")),
		assistant.AssistantMessage("future", assistant.Content{Type: "future_content"}),
	}
	e := New(&historyBackend{resp: resp}, Config{ConversationID: testConversationID})

	evs := collect(restoreEvents(e, context.Background()))
	if !slices.Equal(kinds(evs), []EventKind{EventState, EventDone}) {
		t.Fatalf("events = %v, want one EventState, then EventDone", kinds(evs))
	}
	blocks := evs[0].State.Blocks
	if len(blocks) != 2 || blocks[0].Kind != assistant.KindText || blocks[1].Kind != assistant.KindText {
		t.Fatalf("restored blocks = %+v, want text/text without markers or unknown content", blocks)
	}
}

func TestRestoreUnsupportedBackendErrors(t *testing.T) {
	e := New(&scriptBackend{}, Config{ConversationID: testConversationID})

	evs := collect(restoreEvents(e, context.Background()))
	if len(evs) != 1 || evs[0].Kind != EventError || !errors.Is(evs[0].Err, ErrHistoryUnsupported) {
		t.Fatalf("events = %+v, want ErrHistoryUnsupported", evs)
	}
}

// An empty history folds to no blocks, but the restore still publishes the
// conversation it installed.
func TestRestoreEmptyPublishesItsConversation(t *testing.T) {
	resp := &assistant.ConversationHistoryResponse{}
	resp.Data.Type = "conversation-history-response"
	e := New(&historyBackend{resp: resp}, Config{ConversationID: testConversationID})

	evs := collect(restoreEvents(e, context.Background()))
	if !slices.Equal(kinds(evs), []EventKind{EventState, EventDone}) || evs[0].State.ConversationID != testConversationID || len(evs[0].State.Blocks) != 0 {
		t.Fatalf("events = %+v, want the empty conversation's state, then EventDone", evs)
	}
}

type statusBackend struct {
	scriptBackend
	calls int
}

func (b *statusBackend) BackendStatus() assistant.BackendStatus {
	b.calls++
	return assistant.BackendStatus{
		Site:                "https://api.us5.datadoghq.com",
		AuthenticationMode:  "oauth",
		AuthenticationState: "authenticated",
		HasCredentials:      true,
	}
}

func TestEngineStatusReportsEffectiveNonSecretRuntimeConfiguration(t *testing.T) {
	backend := &statusBackend{}
	engine := New(backend, Config{
		ConversationID: "conversation-1",
		Model:          "model-x",
	})
	got := engine.Status()
	if got.Profile != assistant.DefaultProfile || got.Model != "model-x" {
		t.Fatalf("engine status = %+v", got)
	}
	if got.Backend != (assistant.BackendStatus{
		Site:                "https://api.us5.datadoghq.com",
		AuthenticationMode:  "oauth",
		AuthenticationState: "authenticated",
		HasCredentials:      true,
	}) {
		t.Fatalf("backend status = %+v", got.Backend)
	}
	_ = engine.Status()
	if backend.calls != 1 {
		t.Fatalf("backend status collections = %d, want one immutable snapshot", backend.calls)
	}
}

type currentUserBackend struct {
	scriptBackend
	user  assistant.CurrentUser
	err   error
	calls int
}

func (b *currentUserBackend) CurrentUser(context.Context) (assistant.CurrentUser, error) {
	b.calls++
	return b.user, b.err
}

// A prompt queued behind a turn starts a turn of its own, with the mode set
// by then.
func TestSetInferenceModeReachesAQueuedPrompt(t *testing.T) {
	backend := &scriptBackend{started: make(chan struct{}), hold: make(chan struct{})}
	engine := New(backend, Config{})
	t.Cleanup(engine.Close)
	events, stop := engine.Subscribe()
	defer stop()
	run, err := engine.StartTurn(t.Context(), TurnInput{Message: "one"})
	if err != nil {
		t.Fatal(err)
	}
	<-backend.started
	if _, err := engine.Queue(TurnInput{Message: "two"}); err != nil {
		t.Fatal(err)
	}
	if err := engine.SetInferenceMode("deep"); err != nil {
		t.Fatal(err)
	}
	close(backend.hold)
	for range Follow(events, run) {
	}
	var modes []string
	for _, opts := range backend.opts {
		modes = append(modes, opts.InferenceMode)
	}
	if want := []string{"", "deep"}; !slices.Equal(modes, want) {
		t.Fatalf("inference modes sent = %q, want %q", modes, want)
	}
}

func TestSetInferenceModeAppliesToLaterTurns(t *testing.T) {
	backend := &scriptBackend{rounds: gateRounds(deleteGate)}
	engine := New(backend, Config{Model: "model-a"})
	t.Cleanup(engine.Close)
	// Set while the turn waits between its rounds, the mode reaches the next
	// turn, and Status reads it back.
	drain(t, engine, TurnInput{Message: "delete", Tools: writeTools(t, true, written)},
		decideGates(t, func(id string) bool {
			return engine.SetInferenceMode("deep") == nil && engine.Decide(id, ApprovalAllowOnce) == nil
		}))
	drain(t, engine, TurnInput{Message: "next"})
	var modes []string
	for _, opts := range backend.opts {
		modes = append(modes, opts.InferenceMode)
		if opts.Model != "model-a" {
			t.Fatalf("model = %q", opts.Model)
		}
	}
	if want := []string{"", "", "deep"}; !slices.Equal(modes, want) {
		t.Fatalf("inference modes sent = %q, want %q", modes, want)
	}
	if got := engine.State().InferenceMode; got != "deep" {
		t.Fatalf("state inference mode = %q, want deep", got)
	}
}

// A change publishes the state, so a subscriber shows the mode without asking.
// Setting the current mode again publishes nothing: the next change is the
// very next version.
func TestSetInferenceModePublishesAChange(t *testing.T) {
	engine := New(&scriptBackend{}, Config{})
	t.Cleanup(engine.Close)
	events, stop := engine.Subscribe()
	defer stop()
	var version uint64
	for _, step := range []struct {
		set  []string
		want string
	}{
		{set: []string{"fast"}, want: "fast"},
		{set: []string{"fast", ""}, want: ""},
	} {
		for _, mode := range step.set {
			if err := engine.SetInferenceMode(mode); err != nil {
				t.Fatal(err)
			}
		}
		ev := <-events
		if ev.Kind != EventState || ev.State.InferenceMode != step.want || ev.State.Version != version+1 {
			t.Fatalf("after setting %q: event = %+v, want mode %q at version %d", step.set, ev, step.want, version+1)
		}
		version = ev.State.Version
	}
}

func TestEngineCurrentUserUsesOptionalBackendCapability(t *testing.T) {
	want := assistant.CurrentUser{Name: "Bits User", Organization: "Bits Staging"}
	backend := &currentUserBackend{user: want}
	engine := New(backend, Config{})

	got, err := engine.CurrentUser(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got != want || backend.calls != 1 {
		t.Fatalf("current user = %+v calls=%d, want %+v calls=1", got, backend.calls, want)
	}
}

func TestEngineCurrentUserRejectsUnsupportedBackend(t *testing.T) {
	engine := New(&scriptBackend{}, Config{})

	_, err := engine.CurrentUser(context.Background())
	if !errors.Is(err, ErrCurrentUserUnsupported) {
		t.Fatalf("current user error = %v, want ErrCurrentUserUnsupported", err)
	}
}

// An is_error message on a successful stream fails the turn with its text,
// keeps the answer streamed before it, and stops the turn's client calls. A
// tool error or the word "error" in an answer is still a completed turn.
func TestTurnFailsOnServerErrorMessage(t *testing.T) {
	const (
		answer    = `{"role":"assistant","message_id":"m1","content":{"type":"markdown_fragment","content":"partial"}}`
		flagged   = `{"role":"assistant","message_id":"m1","is_error":true,"content":{"type":"markdown_fragment","content":"Token rate limit exceeded."}}`
		usage     = `{"role":"assistant","message_id":"m1","content":{"type":"markdown_fragment","content":""},"results":{"usage":{"tokens_used":7}}}`
		unflagged = `{"role":"assistant","message_id":"m1","is_error":false,"content":{"type":"markdown_fragment","content":"The error rate is 2%."}}`
		toolCall  = `{"role":"assistant","message_id":"t1","content":{"type":"tool_call","tool_call_id":"t1","metadata":{"name":"search","input":"{}"}}}`
		toolError = `{"role":"assistant","message_id":"t2","content":{"type":"tool_response","tool_call_id":"t1","status":"error","metadata":{"name":"search","output":"boom"}}}`
		call      = `{"role":"assistant","message_id":"c1","content":{"type":"client_tool_call","tool_call_id":"c1","metadata":{"name":"clock","input":"{}"}}}`
	)
	for _, test := range []struct {
		name     string
		messages []string
		wantErr  string // empty for a completed turn
		want     []string
	}{
		{name: "error after partial answer", messages: []string{answer, flagged, usage}, wantErr: "Token rate limit exceeded.", want: []string{"partial", "error:Token rate limit exceeded."}},
		{name: "error without text", messages: []string{strings.Replace(flagged, "Token rate limit exceeded.", "", 1)}, wantErr: "the assistant ended the turn with an error", want: []string{"error:the assistant ended the turn with an error"}},
		{name: "error with a client call", messages: []string{call, flagged}, wantErr: "Token rate limit exceeded.", want: []string{"clock", "error:Token rate limit exceeded."}},
		{name: "answer mentioning an error", messages: []string{unflagged}, want: []string{"The error rate is 2%."}},
		{name: "tool error", messages: []string{toolCall, toolError, answer}, want: []string{"search", "partial"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			requests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				w.Header().Set("Content-Type", "text/event-stream")
				for _, m := range test.messages {
					if _, err := fmt.Fprintf(w, `{"data":{"type":"assistant-response","attributes":{"conversation_id":"conv","structured_message":%s}}}`+"\n\n", m); err != nil {
						t.Error(err)
					}
				}
			}))
			defer server.Close()
			ran := false
			tools, err := NewToolSet(Tool{
				Definition: assistant.ClientTool{Name: "clock"},
				Handler: func(context.Context, ToolCall) (ToolResult, error) {
					ran = true
					return ToolResult{Output: "noon"}, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			e := New(&assistant.Client{BaseURL: server.URL, HTTPClient: server.Client()}, Config{PermissionsMode: ModeSkipPermissions})
			defer e.Close()

			events := drain(t, e, TurnInput{Message: "hi", Tools: tools})
			end := events[len(events)-1]
			if test.wantErr == "" {
				if end.Kind != EventDone {
					t.Fatalf("terminal event = %v (%v), want done", end.Kind, end.Err)
				}
			} else if end.Kind != EventError || end.Err == nil || end.Err.Error() != test.wantErr || end.BackendFailure {
				t.Fatalf("terminal event = %+v, want a turn error %q", end, test.wantErr)
			}
			if slices.ContainsFunc(events[:len(events)-1], Event.Terminal) {
				t.Fatalf("events = %v, want one terminal event", kinds(events))
			}
			if ran || requests != 1 {
				t.Fatalf("tool ran = %v after %d requests, want one request and no local call", ran, requests)
			}
			state := e.State()
			var got []string
			for _, b := range state.Blocks[1:] {
				switch {
				case b.Error:
					got = append(got, "error:"+b.Markdown.Content)
				case b.Markdown != nil:
					got = append(got, b.Markdown.Content)
				case b.Tool != nil:
					got = append(got, b.Tool.Name)
				}
				if !b.Complete {
					t.Errorf("block %s is still streaming", b.ID)
				}
			}
			if !slices.Equal(got, test.want) {
				t.Fatalf("transcript = %q, want %q", got, test.want)
			}
			if state.ConversationID != "conv" {
				t.Fatalf("conversation = %q, want conv", state.ConversationID)
			}
			if slices.Contains(test.messages, usage) && (state.Usage == nil || state.Usage.TokensUsed != 7) {
				t.Fatalf("usage = %+v, want the usage that followed the error", state.Usage)
			}
		})
	}
}
