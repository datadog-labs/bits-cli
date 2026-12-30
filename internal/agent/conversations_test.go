package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/auth"
)

const testConversationID = "12345678-1234-1234-1234-123456781234"

// historyBackend also lists conversations and serves history: resp, unless
// history is set.
type historyBackend struct {
	scriptBackend
	list    *assistant.UserConversationsResponse
	resp    *assistant.ConversationHistoryResponse
	history func(context.Context, assistant.ConversationHistoryInput) (*assistant.ConversationHistoryResponse, error)
}

func (b *historyBackend) UserConversations(context.Context, assistant.UserConversationsInput) (*assistant.UserConversationsResponse, error) {
	return b.list, nil
}

func (b *historyBackend) ConversationHistory(ctx context.Context, in assistant.ConversationHistoryInput) (*assistant.ConversationHistoryResponse, error) {
	if b.history != nil {
		return b.history(ctx, in)
	}
	return b.resp, nil
}

func engineWithConversation(backend Backend, id string, messages ...assistant.Message) *Engine {
	e := New(backend, Config{ConversationID: id, Model: "retained"})
	for _, message := range messages {
		e.transcript.AppendMessage(message)
	}
	e.transcript.FinalizeAll()
	return e
}

func TestListConversationsCopiesAndHandlesFailures(t *testing.T) {
	response := &assistant.UserConversationsResponse{}
	response.Data.Type = "user-conversations-response"
	response.Data.Attributes.Conversations = []assistant.ConversationSummary{{ID: testConversationID, ConversationID: testConversationID, Title: "One"}}
	e := New(&historyBackend{list: response}, Config{})
	result := e.ListConversations(context.Background(), 0)
	if result.Err != nil || len(result.Conversations) != 1 {
		t.Fatalf("result = %+v", result)
	}
	if e.OperationActive() {
		t.Fatal("list result published before releasing engine ownership")
	}
	response.Data.Attributes.Conversations[0].Title = "mutated"
	if result.Conversations[0].Title != "One" {
		t.Fatal("result aliases backend storage")
	}

	unsupportedEngine := New(&scriptBackend{}, Config{})
	unsupported := unsupportedEngine.ListConversations(context.Background(), 0)
	if !errors.Is(unsupported.Err, ErrConversationListUnsupported) {
		t.Fatalf("unsupported error = %v", unsupported.Err)
	}
	if unsupportedEngine.OperationActive() {
		t.Fatal("unsupported result retained engine ownership")
	}

	malformed := New(&historyBackend{}, Config{})
	if got := malformed.ListConversations(context.Background(), 0).Err; !errors.Is(got, ErrMalformedConversationList) {
		t.Fatalf("nil response error = %v", got)
	}
	if malformed.OperationActive() {
		t.Fatal("malformed envelope retained engine ownership")
	}
	badIDs := &assistant.UserConversationsResponse{}
	badIDs.Data.Type = "user-conversations-response"
	badIDs.Data.Attributes.Conversations = []assistant.ConversationSummary{
		{ID: "response-item", ConversationID: "different"},
		{ID: testConversationID, ConversationID: testConversationID, Title: "valid"},
	}
	malformed = New(&historyBackend{list: badIDs}, Config{})
	result = malformed.ListConversations(context.Background(), 0)
	if result.Err != nil || result.Omitted != 1 || len(result.Conversations) != 1 || result.Conversations[0].ConversationID != testConversationID {
		t.Fatalf("partially malformed result = %+v", result)
	}
	if malformed.OperationActive() {
		t.Fatal("partial list result retained engine ownership")
	}
}

func TestLoadAndInstallConversation(t *testing.T) {
	response := &assistant.ConversationHistoryResponse{}
	response.Data.Type = "conversation-history-response"
	response.Data.ID = "response-id-is-not-conversation-id"
	response.Data.Attributes.Title = "Saved title"
	sharedUntil := int64(1_900_000_000_000)
	response.Data.Attributes.SharedExpires = &sharedUntil
	response.Data.Attributes.Messages = []assistant.Message{
		assistant.AssistantMessage("m1", assistant.TextContent("Hello")),
		{Results: &assistant.Results{Usage: &assistant.Usage{TokensUsed: 42}}},
		assistant.AssistantMessage("m1", assistant.TextContent(" world")),
		assistant.AssistantMessage("turn", assistant.Content{Type: assistant.ContentTurnStatus, TurnStatus: &assistant.TurnStatusPayload{Status: "ended"}}),
		assistant.AssistantMessage("stop", assistant.Content{Type: assistant.ContentUserStop, Stop: &assistant.StopPayload{Content: "stopped"}}),
		assistant.AssistantMessage("internal", assistant.Content{Type: assistant.ContentProviderCompaction, Compaction: &assistant.CompactionPayload{Summary: "private"}}),
		assistant.AssistantMessage("future", assistant.Content{Type: "future_content"}),
	}
	var saved []assistant.Message
	if err := json.Unmarshal([]byte(`[
      {"role":"assistant","message_id":"chart","content":{"type":"widget_def","widget_def":{"type":"timeseries","title":"Saved chart"}}},
      {"role":"assistant","message_id":"code-app","content":{"type":"mcp_app_saved","tool_name":"execute_code","resource_uri":"ui://apps/dataviz"}},
      {"role":"assistant","message_id":"app","content":{"type":"mcp_app_saved","tool_name":"show_ui","resource_uri":"ui://apps/dataviz"}}
    ]`), &saved); err != nil {
		t.Fatal(err)
	}
	response.Data.Attributes.Messages = append(response.Data.Attributes.Messages, saved...)
	backend := &historyBackend{history: func(_ context.Context, in assistant.ConversationHistoryInput) (*assistant.ConversationHistoryResponse, error) {
		if in.ConversationID != testConversationID {
			t.Fatalf("history id = %q", in.ConversationID)
		}
		return response, nil
	}}
	e := engineWithConversation(backend, "old", assistant.AssistantMessage("old", assistant.TextContent("keep")))
	e.opts.MessageHistory = []json.RawMessage{json.RawMessage(`{"role":"user","content":"stale"}`)}
	before := e.State().Blocks
	conversation, err := e.LoadConversation(context.Background(), " "+testConversationID+" ")
	if err != nil {
		t.Fatal(err)
	}
	blocks := conversation.transcript.Blocks()
	if conversation.id != testConversationID || len(blocks) != 3 {
		t.Fatalf("loaded conversation = %+v", conversation)
	}
	if e.State().ConversationID != "old" || !reflect.DeepEqual(e.State().Blocks, before) {
		t.Fatal("load mutated engine before installation")
	}
	if blocks[0].Markdown.Content != "Hello world" ||
		blocks[1].Kind != assistant.KindWidget || blocks[1].Widget == nil || blocks[1].Widget.Title != "Saved chart" ||
		blocks[2].Kind != assistant.KindApp || blocks[2].App == nil || !blocks[2].App.Restorable {
		t.Fatalf("loaded blocks = %+v", blocks)
	}
	if e.OperationActive() {
		t.Fatal("loading claimed engine ownership")
	}
	events, unsubscribe := e.Subscribe()
	defer unsubscribe()
	if err := e.InstallConversation(context.Background(), conversation); err != nil {
		t.Fatal(err)
	}
	if e.OperationActive() {
		t.Fatal("install retained engine ownership")
	}
	if ev := <-events; ev.Kind != EventState || ev.Run != 0 || !reflect.DeepEqual(ev.State, e.State()) ||
		ev.State.ConversationID != testConversationID || ev.State.Title != "Saved title" || !reflect.DeepEqual(ev.State.Blocks, blocks) ||
		ev.State.SharedUntil == nil || ev.State.SharedUntil.UnixMilli() != sharedUntil {
		t.Fatalf("install published %+v, want the installed conversation outside any run", ev)
	}
	history := e.opts.MessageHistory
	if history != nil {
		t.Fatalf("install retained stale injected message history: %s", history)
	}
}

// shareBackend answers every share with summary, or fails with err.
type shareBackend struct {
	scriptBackend
	inputs  []assistant.ShareConversationInput
	summary *assistant.ConversationSummary
	err     error
}

func (b *shareBackend) ShareConversation(_ context.Context, in assistant.ShareConversationInput) (*assistant.ConversationSummary, error) {
	b.inputs = append(b.inputs, in)
	return b.summary, b.err
}

func TestShareConversation(t *testing.T) {
	expires := int64(1_900_000_000_000)
	const other = "87654321-4321-4321-4321-876543214321"
	offline := errors.New("offline")
	tests := []struct {
		name    string
		in      assistant.ShareConversationInput
		summary *assistant.ConversationSummary
		err     error
		wantErr bool
		// want is the state's share afterward, in Unix milliseconds.
		want *int64
	}{
		{name: "share", in: assistant.ShareConversationInput{ConversationID: testConversationID, Shared: true}, summary: &assistant.ConversationSummary{SharedExpires: &expires}, want: &expires},
		{name: "unshare", in: assistant.ShareConversationInput{ConversationID: testConversationID}, summary: &assistant.ConversationSummary{}},
		{name: "another conversation", in: assistant.ShareConversationInput{ConversationID: other}, summary: &assistant.ConversationSummary{}, want: &expires},
		{name: "backend error", in: assistant.ShareConversationInput{ConversationID: testConversationID}, err: offline, wantErr: true, want: &expires},
		{name: "invalid id", in: assistant.ShareConversationInput{ConversationID: "bad"}, wantErr: true, want: &expires},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := &shareBackend{summary: tt.summary, err: tt.err}
			e := New(b, Config{ConversationID: testConversationID})
			defer e.Close()
			initial := time.UnixMilli(expires)
			e.do(func() { e.sharedUntil = &initial })

			until, err := e.ShareConversation(context.Background(), tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, want error %v", err, tt.wantErr)
			}
			if tt.err != nil && !errors.Is(err, tt.err) {
				t.Fatalf("err = %v, want the backend error", err)
			}
			if !tt.wantErr && (until == nil) != (tt.summary.SharedExpires == nil) {
				t.Fatalf("returned expiry = %v, want %v", until, tt.summary.SharedExpires)
			}
			got := e.State().SharedUntil
			if (got == nil) != (tt.want == nil) || got != nil && got.UnixMilli() != *tt.want {
				t.Fatalf("state share = %v, want %v", got, tt.want)
			}
		})
	}

	plain := New(&scriptBackend{}, Config{})
	defer plain.Close()
	if _, err := plain.ShareConversation(context.Background(), assistant.ShareConversationInput{ConversationID: testConversationID}); err == nil {
		t.Fatal("a backend without sharing support accepted the call")
	}
}

// identityBackend serves history and the current user, or fails with err.
type identityBackend struct {
	historyBackend
	user assistant.CurrentUser
	err  error
}

func (b *identityBackend) CurrentUser(ctx context.Context) (assistant.CurrentUser, error) {
	if _, ok := ctx.Deadline(); !ok {
		return assistant.CurrentUser{}, errors.New("the owner lookup has no deadline of its own")
	}
	return b.user, b.err
}

func TestLoadConversationOwnership(t *testing.T) {
	const me, coworker = "me-uuid", "coworker-uuid"
	tests := []struct {
		name         string
		owner        string
		noIdentity   bool
		identityErr  error
		wantReadOnly bool
	}{
		{name: "mine", owner: me},
		{name: "shared with me", owner: coworker, wantReadOnly: true},
		{name: "no owner named", owner: ""},
		{name: "backend without identity", owner: coworker, noIdentity: true},
		{name: "identity lookup fails", owner: coworker, identityErr: errors.New("forbidden")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response := &assistant.ConversationHistoryResponse{}
			response.Data.Type = "conversation-history-response"
			response.Data.Attributes.OwnerUserUUID = tt.owner
			var backend Backend = &identityBackend{historyBackend: historyBackend{resp: response}, user: assistant.CurrentUser{ID: me}, err: tt.identityErr}
			if tt.noIdentity {
				backend = &historyBackend{resp: response}
			}
			e := New(backend, Config{})
			defer e.Close()

			conversation, err := e.LoadConversation(context.Background(), testConversationID)
			if err != nil {
				t.Fatal(err)
			}
			if err := e.InstallConversation(context.Background(), conversation); err != nil {
				t.Fatal(err)
			}
			if got := e.State().ReadOnly; got != tt.wantReadOnly {
				t.Fatalf("read-only = %v, want %v", got, tt.wantReadOnly)
			}
			if !tt.wantReadOnly {
				return
			}
			if _, err := e.StartTurn(context.Background(), TurnInput{Message: "hi"}); !errors.Is(err, ErrReadOnlyConversation) {
				t.Fatalf("StartTurn err = %v, want ErrReadOnlyConversation", err)
			}
			if _, err := e.Queue(TurnInput{Message: "later"}); !errors.Is(err, ErrReadOnlyConversation) {
				t.Fatalf("Queue err = %v, want ErrReadOnlyConversation", err)
			}
			if e.OperationActive() || len(e.State().Queued) != 0 {
				t.Fatal("a refused turn claimed the engine or queued a prompt")
			}
			// A new conversation is the user's own.
			if err := e.NewConversation(); err != nil {
				t.Fatal(err)
			}
			if e.State().ReadOnly {
				t.Fatal("a new conversation stayed read-only")
			}
		})
	}
}

func TestLoadConversationFailureAndCancellationPreserveState(t *testing.T) {
	for _, cancelAfterLoad := range []bool{false, true} {
		want := errors.New("gone")
		response := &assistant.ConversationHistoryResponse{}
		response.Data.Type = "conversation-history-response"
		response.Data.Attributes.Messages = []assistant.Message{assistant.AssistantMessage("new", assistant.TextContent("new"))}
		e := engineWithConversation(&historyBackend{history: func(context.Context, assistant.ConversationHistoryInput) (*assistant.ConversationHistoryResponse, error) {
			if cancelAfterLoad {
				return response, nil
			}
			return nil, want
		}}, "old", assistant.AssistantMessage("old", assistant.TextContent("keep")))
		before := e.State().Blocks
		ctx, cancel := context.WithCancel(context.Background())
		conversation, err := e.LoadConversation(ctx, testConversationID)
		cancel()
		if cancelAfterLoad {
			if err != nil {
				t.Fatal(err)
			}
			want = context.Canceled
			err = e.InstallConversation(ctx, conversation)
		}
		if !errors.Is(err, want) || e.State().ConversationID != "old" || !reflect.DeepEqual(e.State().Blocks, before) || e.OperationActive() {
			t.Fatalf("cancelAfterLoad=%v: error=%v id=%q active=%v", cancelAfterLoad, err, e.State().ConversationID, e.OperationActive())
		}
	}
}

func TestConversationLoadingRejectsMalformedHistory(t *testing.T) {
	for name, response := range map[string]*assistant.ConversationHistoryResponse{
		"nil response":     nil,
		"missing envelope": {},
		"missing text payload": func() *assistant.ConversationHistoryResponse {
			r := &assistant.ConversationHistoryResponse{}
			r.Data.Type = "conversation-history-response"
			r.Data.Attributes.Messages = []assistant.Message{{
				MessageID: "bad",
				Role:      "assistant",
				Content:   assistant.Content{Type: assistant.ContentMarkdownFragment},
			}}
			return r
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			e := engineWithConversation(&historyBackend{resp: response}, "old")
			_, err := e.LoadConversation(context.Background(), testConversationID)
			if !errors.Is(err, ErrMalformedHistory) || e.State().ConversationID != "old" {
				t.Fatalf("error/id = %v/%q", err, e.State().ConversationID)
			}
			e.opts.ConversationID = testConversationID
			events := collect(restoreEvents(e, context.Background()))
			if len(events) != 1 || !errors.Is(events[0].Err, ErrMalformedHistory) {
				t.Fatalf("restore events = %+v", events)
			}
			if e.OperationActive() {
				t.Fatal("malformed result retained engine ownership")
			}
		})
	}
}

// A startup read must not contend with turns: the gate belongs to operations
// that mutate engine state, and listing mutates none.
// hold claims e as an operation does, until the test ends.
func hold(t *testing.T, e *Engine) {
	t.Helper()
	if err := e.idle(func() error { e.busy = true; return nil }); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.do(func() { e.busy = false }) })
}

func TestListConversationsIgnoresTheOperationGate(t *testing.T) {
	response := &assistant.UserConversationsResponse{}
	response.Data.Type = "user-conversations-response"
	response.Data.Attributes.Conversations = []assistant.ConversationSummary{
		{ID: testConversationID, ConversationID: testConversationID, Title: "One"},
	}
	e := New(&historyBackend{list: response}, Config{})

	hold(t, e)

	result := e.ListConversations(context.Background(), 0)
	if result.Err != nil {
		t.Fatalf("read failed while the gate was held: %v", result.Err)
	}
	if len(result.Conversations) != 1 {
		t.Fatalf("conversations = %+v", result.Conversations)
	}
	if !e.OperationActive() {
		t.Fatal("the ungated read released an operation it never took")
	}
}

func TestConversationLoadIgnoresActiveTurnButInstallRejectsIt(t *testing.T) {
	response := &assistant.ConversationHistoryResponse{}
	response.Data.Type = "conversation-history-response"
	e := New(&historyBackend{resp: response}, Config{ConversationID: "old"})
	hold(t, e)
	conversation, err := e.LoadConversation(context.Background(), testConversationID)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.InstallConversation(context.Background(), conversation); !errors.Is(err, ErrOperationActive) {
		t.Fatalf("install overlap = %v", err)
	}
	if events := collect(restoreEvents(e, context.Background())); len(events) != 1 || !errors.Is(events[0].Err, ErrOperationActive) {
		t.Fatalf("restore overlap = %+v", events)
	}
	if !e.OperationActive() || e.State().ConversationID != "old" {
		t.Fatal("load or rejected install changed the active operation")
	}
}

func TestConversationChangeClearsSessionGrantsAndKeepsPermissionsMode(t *testing.T) {
	tests := []struct {
		name         string
		change       func(*Engine) error
		wantPrevious string
	}{
		{
			name:         "new conversation",
			change:       func(e *Engine) error { return e.NewConversation() },
			wantPrevious: "first",
		},
		{
			name: "install conversation",
			change: func(e *Engine) error {
				return e.InstallConversation(context.Background(), &Conversation{
					id:         testConversationID,
					transcript: NewTranscript(),
				})
			},
			wantPrevious: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backend := &scriptBackend{
				rounds: [][]assistant.Message{
					{clientCallMsg("write-1", "write", `{}`)},
					{textMsg("a1", "first done")},
					{clientCallMsg("write-2", "write", `{}`)},
					{textMsg("a2", "second done")},
				},
			}
			e := New(backend, Config{ConversationID: "first"})
			defer e.Close()
			tools := writeTools(t, true, written)

			granted := false
			events := drain(t, e, TurnInput{Message: "first", Tools: tools}, func(ev Event) {
				if granted {
					return
				}
				for _, b := range ev.State.PendingApprovals() {
					if b.ToolCallID() == "write-1" {
						granted = true
						if err := e.GrantSessionFor("write-1"); err != nil {
							t.Errorf("GrantSessionFor: %v", err)
						}
					}
				}
			})
			if !granted || events[len(events)-1].Kind != EventDone {
				t.Fatalf("first turn granted=%v events=%v", granted, kinds(events))
			}

			if err := tt.change(e); err != nil {
				t.Fatal(err)
			}
			if got := e.PreviousConversationID(); got != tt.wantPrevious {
				t.Fatalf("PreviousConversationID() = %q, want %q", got, tt.wantPrevious)
			}

			askedAgain := false
			events = drain(t, e, TurnInput{Message: "second", Tools: tools}, func(ev Event) {
				if askedAgain {
					return
				}
				for _, b := range ev.State.PendingApprovals() {
					if b.ToolCallID() == "write-2" {
						askedAgain = true
						if err := e.Decide("write-2", ApprovalAllowOnce); err != nil {
							t.Errorf("Decide: %v", err)
						}
					}
				}
			})
			if !askedAgain || events[len(events)-1].Kind != EventDone {
				t.Fatalf("second turn askedAgain=%v events=%v, want session grant cleared", askedAgain, kinds(events))
			}

			// PermissionsMode is session-scoped and survives conversation changes.
			if err := e.SetPermissionsMode(ModeSkipPermissions); err != nil {
				t.Fatal(err)
			}
			if err := tt.change(e); err != nil {
				t.Fatal(err)
			}
			if got := e.PermissionsMode(); got != ModeSkipPermissions {
				t.Fatalf("PermissionsMode() = %q, want %q", got, ModeSkipPermissions)
			}
		})
	}
}

// This opt-in test proves the engine reset contract against the real Assistant
// API: no explicit create call is needed, the next turn gets a distinct ID, and
// both persisted conversations remain independently loadable. Both disposable
// conversations are deleted during cleanup.
func TestE2E_NewConversationResetLifecycle(t *testing.T) {
	if os.Getenv("BITS_ASSISTANT_E2E") == "" {
		t.Skip("set BITS_ASSISTANT_E2E=1 (DD_API_KEY/DD_APP_KEY and BITS_E2E_SITE) to run assistant e2e tests")
	}
	e2eSite := strings.TrimSpace(os.Getenv("BITS_E2E_SITE"))
	if e2eSite == "" {
		t.Fatal("BITS_ASSISTANT_E2E=1 requires BITS_E2E_SITE naming the API site to use")
	}
	// Route e2e credentials through the same canonicalization as the CLI so a
	// configured staging login origin also targets its API host.
	normalizedSite, err := auth.NormalizeAPISite(e2eSite)
	if err != nil {
		t.Fatal(err)
	}
	client, err := assistant.NewAPIKeyClient(
		normalizedSite,
		os.Getenv("DD_API_KEY"),
		os.Getenv("DD_APP_KEY"),
	)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	e := New(client, Config{})

	turnCtx, cancelTurn := context.WithCancel(ctx)
	firstTurn := turnEvents(e, turnCtx, TurnInput{Message: "Count from 1 to 200, with one number per line."})
	cancelledActiveTurn := false
	for event := range firstTurn {
		if !cancelledActiveTurn && stateHasAssistant(event) {
			cancelledActiveTurn = true
			cancelTurn()
		}
	}
	cancelTurn()
	if !cancelledActiveTurn {
		t.Fatal("first turn produced no assistant event to cancel")
	}
	firstID := e.State().ConversationID
	if firstID == "" {
		t.Fatal("first turn returned an empty conversation id")
	}
	var secondID string
	defer func() {
		for _, id := range []string{firstID, secondID} {
			if id != "" {
				_ = client.DeleteConversation(context.Background(), assistant.DeleteConversationInput{ConversationID: id})
			}
		}
	}()

	if err := e.NewConversation(); err != nil {
		t.Fatal(err)
	}
	if e.State().ConversationID != "" {
		t.Fatalf("conversation id after reset = %q", e.State().ConversationID)
	}
	if e.PreviousConversationID() != firstID {
		t.Fatalf("previous conversation id = %q, want %q", e.PreviousConversationID(), firstID)
	}
	_ = collect(turnEvents(e, ctx, TurnInput{Message: "Reply with exactly: second conversation"}))
	secondID = e.State().ConversationID
	if secondID == "" || secondID == firstID {
		t.Fatalf("conversation ids before/after reset = %q/%q, want distinct non-empty ids", firstID, secondID)
	}
	for label, id := range map[string]string{"first": firstID, "second": secondID} {
		history, err := client.ConversationHistory(ctx, assistant.ConversationHistoryInput{ConversationID: id})
		if err != nil {
			t.Fatalf("load %s conversation %q: %v", label, id, err)
		}
		if len(history.Data.Attributes.Messages) == 0 {
			t.Fatalf("%s conversation %q has empty history", label, id)
		}
	}
	listed, err := client.UserConversations(ctx, assistant.UserConversationsInput{})
	if err != nil {
		t.Fatalf("list conversations: %v", err)
	}
	found := map[string]bool{firstID: false, secondID: false}
	for _, conversation := range listed.Data.Attributes.Conversations {
		if _, tracked := found[conversation.ConversationID]; tracked {
			found[conversation.ConversationID] = true
		}
	}
	for id, present := range found {
		if !present {
			t.Errorf("conversation %q was not resumable through the user conversation list", id)
		}
	}
	for label, id := range map[string]string{"first": firstID, "second": secondID} {
		if err := client.DeleteConversation(ctx, assistant.DeleteConversationInput{ConversationID: id}); err != nil {
			t.Errorf("delete %s disposable conversation %q: %v", label, id, err)
		}
	}
}

// Close cancels an operation wherever it blocks: off the actor, or in work
// the actor runs. It returns once the operation has ended as cancelled, its
// channel and every subscription closed.
func TestCloseCancelsAndAwaitsTheOperation(t *testing.T) {
	for _, tc := range []struct {
		name string
		// setup returns an engine, a start for its operation, and a channel
		// closed once the operation blocks.
		setup func(t *testing.T) (*Engine, func() <-chan Event, <-chan struct{})
	}{
		{
			name: "loading history off the actor",
			setup: func(t *testing.T) (*Engine, func() <-chan Event, <-chan struct{}) {
				loading := make(chan struct{})
				e := New(&historyBackend{history: func(ctx context.Context, _ assistant.ConversationHistoryInput) (*assistant.ConversationHistoryResponse, error) {
					close(loading)
					<-ctx.Done()
					return nil, ctx.Err()
				}}, Config{ConversationID: testConversationID})
				return e, func() <-chan Event { return restoreEvents(e, context.Background()) }, loading
			},
		},
		{
			name: "reducing tool input on the actor",
			setup: func(t *testing.T) (*Engine, func() <-chan Event, <-chan struct{}) {
				reducing := make(chan struct{})
				var once sync.Once
				tools, err := NewToolSet(Tool{
					Definition: assistant.ClientTool{Name: "preview"},
					InputReducer: func(ctx context.Context, _ ToolInputUpdate, _ any) any {
						once.Do(func() { close(reducing) })
						<-ctx.Done() // a slow file read
						return nil
					},
					Handler: func(context.Context, ToolCall) (ToolResult, error) { return ToolResult{}, nil },
				})
				if err != nil {
					t.Fatal(err)
				}
				backend := &scriptBackend{rounds: [][]assistant.Message{{clientCallMsg("call-1", "preview", `{}`)}}}
				e := New(backend, Config{PermissionsMode: ModeSkipPermissions})
				return e, func() <-chan Event {
					return turnEvents(e, context.Background(), TurnInput{Message: "go", Tools: tools})
				}, reducing
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, start, blocked := tc.setup(t)
			sub, _ := e.Subscribe()
			events := start()
			<-blocked
			closed := make(chan struct{})
			go func() {
				e.Close()
				close(closed)
			}()
			select {
			case <-closed:
			case <-time.After(5 * time.Second):
				t.Fatal("Close did not cancel the blocked operation")
			}
			evs := collect(events)
			if len(evs) == 0 || evs[len(evs)-1].Kind != EventCanceled || !errors.Is(evs[len(evs)-1].Err, context.Canceled) {
				t.Fatalf("closed operation events = %+v, want EventCanceled last", evs)
			}
			if got := collect(sub); !reflect.DeepEqual(superseded(got), superseded(evs)) {
				t.Fatalf("subscription after Close = %+v, want the operation's events %+v", got, evs)
			}
			if late, _ := e.Subscribe(); len(collect(late)) != 0 {
				t.Fatal("a subscription after Close delivered events")
			}
			if evs := collect(turnEvents(e, context.Background(), TurnInput{Message: "late"})); len(evs) != 1 || !errors.Is(evs[0].Err, ErrClosed) {
				t.Fatalf("turn after Close = %+v, want ErrClosed", evs)
			}
		})
	}
}
