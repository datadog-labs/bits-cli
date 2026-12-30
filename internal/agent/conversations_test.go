package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"slices"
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
	user  assistant.CurrentUser
	err   error
	calls int
}

func (b *identityBackend) CurrentUser(ctx context.Context) (assistant.CurrentUser, error) {
	b.calls++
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

func TestRefreshConversation(t *testing.T) {
	otherID := "22222222-2222-2222-2222-222222222222"

	makeResponse := func(title string, messages ...assistant.Message) *assistant.ConversationHistoryResponse {
		r := &assistant.ConversationHistoryResponse{}
		r.Data.Type = "conversation-history-response"
		r.Data.Attributes.Title = title
		r.Data.Attributes.Messages = messages
		return r
	}

	t.Run("idle refresh updates transcript and preserves queue and grants", func(t *testing.T) {
		userMsg := assistant.Message{MessageID: "m1", Role: "user", Content: assistant.TextContent("watch rollout")}
		backend := &historyBackend{
			resp: makeResponse(
				"Updated title",
				userMsg,
				assistant.AssistantMessage("m2", assistant.TextContent("Scheduled.")),
				assistant.AssistantMessage("m3", assistant.TextContent("Rollout healthy.")),
			),
		}
		e := engineWithConversation(backend, testConversationID,
			userMsg,
			assistant.AssistantMessage("m2", assistant.TextContent("Scheduled.")),
		)
		defer e.Close()
		if err := e.SetInferenceMode(assistant.InferenceModeFast); err != nil {
			t.Fatal(err)
		}
		if _, err := e.Queue(TurnInput{Message: "queued prompt"}); err != nil {
			t.Fatal(err)
		}
		grantKey := ApprovalKey{Tool: "exec", Resource: "read"}
		e.gate.grants = map[ApprovalKey]struct{}{grantKey: {}}

		sub, unsub := e.Subscribe()
		defer unsub()

		loaded, err := e.LoadConversation(context.Background(), testConversationID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.RefreshConversation(context.Background(), loaded); err != nil {
			t.Fatalf("RefreshConversation error: %v", err)
		}

		ev := <-sub
		if ev.Run != 0 || ev.Kind != EventState {
			t.Fatalf("event = (run=%d, kind=%v), want (run=0, EventState)", ev.Run, ev.Kind)
		}
		state := e.State()
		if state.Title != "Updated title" || len(state.Blocks) != 3 || state.Blocks[2].Markdown.Content != "Rollout healthy." {
			t.Fatalf("unexpected state after refresh: title=%q blocks=%+v", state.Title, state.Blocks)
		}
		if len(state.Queued) != 1 || state.Queued[0].Message != "queued prompt" {
			t.Fatalf("queue not preserved: %+v", state.Queued)
		}
		if state.InferenceMode != assistant.InferenceModeFast {
			t.Fatalf("inference mode = %q, want %q", state.InferenceMode, assistant.InferenceModeFast)
		}
		if _, ok := e.gate.grants[grantKey]; !ok {
			t.Fatal("grants were cleared by refresh")
		}
	})

	t.Run("refresh preserves monotonic local user block IDs", func(t *testing.T) {
		backend := &historyBackend{
			scriptBackend: scriptBackend{
				rounds: [][]assistant.Message{
					{assistant.AssistantMessage("m2", assistant.TextContent("first reply"))},
					{assistant.AssistantMessage("m4", assistant.TextContent("second reply"))},
				},
			},
			resp: makeResponse(
				"Title",
				assistant.Message{MessageID: "m1", Role: "user", Content: assistant.TextContent("first prompt")},
				assistant.AssistantMessage("m2", assistant.TextContent("first reply")),
				assistant.AssistantMessage("m3", assistant.TextContent("scheduled check")),
			),
		}
		e := New(backend, Config{ConversationID: testConversationID})
		defer e.Close()

		collect(turnEvents(e, context.Background(), TurnInput{Message: "first prompt"}))
		firstLocalID := e.State().Blocks[0].ID

		loaded, err := e.LoadConversation(context.Background(), testConversationID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.RefreshConversation(context.Background(), loaded); err != nil {
			t.Fatalf("RefreshConversation error: %v", err)
		}

		collect(turnEvents(e, context.Background(), TurnInput{Message: "second prompt"}))
		var secondLocalID BlockID
		for _, b := range e.State().Blocks {
			if b.Role == assistant.RoleUser && b.ID.Scope == ScopeLocal {
				secondLocalID = b.ID
			}
		}
		if secondLocalID == (BlockID{}) || secondLocalID == firstLocalID {
			t.Fatalf("local user ID reused across refresh: first=%+v second=%+v", firstLocalID, secondLocalID)
		}
	})

	t.Run("refresh advances modified block revisions and preserves unchanged ones", func(t *testing.T) {
		unchanged := assistant.AssistantMessage("m0", assistant.TextContent("earlier answer"))
		backend := &historyBackend{
			resp: makeResponse(
				"Title",
				unchanged,
				assistant.AssistantMessage("m1", assistant.TextContent("full reply")),
			),
		}
		e := engineWithConversation(backend, testConversationID, unchanged, assistant.AssistantMessage("m1", assistant.TextContent("partial")))
		defer e.Close()
		before := e.State().Blocks
		unchangedRev, changedRev := before[0].Rev, before[1].Rev

		loaded, err := e.LoadConversation(context.Background(), testConversationID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.RefreshConversation(context.Background(), loaded); err != nil {
			t.Fatal(err)
		}
		after := e.State().Blocks
		if after[0].Rev != unchangedRev {
			t.Fatalf("unchanged block rev = %d, want preserved %d", after[0].Rev, unchangedRev)
		}
		if after[1].Markdown.Content != "full reply" || after[1].Rev <= changedRev {
			t.Fatalf("modified block after refresh = (content=%q, rev=%d), want full reply with rev > %d", after[1].Markdown.Content, after[1].Rev, changedRev)
		}

		// Omitting m1 in an intermediate refresh and reintroducing it later must
		// not reuse m1's earlier revision.
		prevM1Rev := after[1].Rev
		backend.resp = makeResponse("Title", unchanged)
		omitted, err := e.LoadConversation(context.Background(), testConversationID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.RefreshConversation(context.Background(), omitted); err != nil {
			t.Fatal(err)
		}
		backend.resp = makeResponse("Title", unchanged, assistant.AssistantMessage("m1", assistant.TextContent("reappeared reply")))
		reintroduced, err := e.LoadConversation(context.Background(), testConversationID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.RefreshConversation(context.Background(), reintroduced); err != nil {
			t.Fatal(err)
		}
		reappeared := e.State().Blocks[1]
		if reappeared.Rev <= prevM1Rev {
			t.Fatalf("reintroduced block rev = %d, want > previous %d", reappeared.Rev, prevM1Rev)
		}

		// An unsent prompt appended after a refresh must keep its revision
		// across a subsequent refresh instead of regressing to 0.
		backend.err = errors.New("offline")
		collect(turnEvents(e, context.Background(), TurnInput{Message: "unsent after refresh"}))
		blocksBefore := e.State().Blocks
		unsentRev := blocksBefore[len(blocksBefore)-1].Rev
		if unsentRev == 0 {
			t.Fatal("unsent prompt appended after refresh started at rev 0")
		}
		afterUnsent, err := e.LoadConversation(context.Background(), testConversationID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.RefreshConversation(context.Background(), afterUnsent); err != nil {
			t.Fatal(err)
		}
		blocksAfter := e.State().Blocks
		if got := blocksAfter[len(blocksAfter)-1].Rev; got < unsentRev {
			t.Fatalf("unsent prompt rev regressed from %d to %d across refresh", unsentRev, got)
		}

		// Dropping a streamed block via replaceTurn (empty reconnect replay)
		// must retain its revision floor so a later refresh restoring that
		// block ID never reuses its earlier revision.
		e.do(func() {
			e.transcript.AppendUser("q", nil)
			e.transcript.AppendMessage(assistant.AssistantMessage("dropped", assistant.TextContent("p1")))
			e.transcript.AppendMessage(assistant.AssistantMessage("dropped", assistant.TextContent("p2")))
			e.transcript.AppendMessage(assistant.AssistantMessage("dropped", assistant.TextContent("p3")))
		})
		droppedRev := e.State().Blocks[len(e.State().Blocks)-1].Rev
		e.do(func() {
			e.transcript.replaceTurn(func() {})
		})
		backend.resp = makeResponse(
			"Title",
			unchanged,
			assistant.AssistantMessage("dropped", assistant.TextContent("final answer")),
		)
		restored, err := e.LoadConversation(context.Background(), testConversationID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.RefreshConversation(context.Background(), restored); err != nil {
			t.Fatal(err)
		}
		var restoredRev int
		for _, b := range e.State().Blocks {
			if b.ID.Key == "dropped" {
				restoredRev = b.Rev
			}
		}
		if restoredRev <= droppedRev {
			t.Fatalf("restored block rev = %d, want > dropped rev %d", restoredRev, droppedRev)
		}
	})

	t.Run("refresh preserves read-only when identity lookup fails", func(t *testing.T) {
		resp := makeResponse("Shared", assistant.AssistantMessage("m1", assistant.TextContent("hi")))
		resp.Data.Attributes.OwnerUserUUID = "other-user"
		backend := &identityBackend{
			historyBackend: historyBackend{resp: resp},
			user:           assistant.CurrentUser{ID: "me"},
		}
		e := New(backend, Config{})
		defer e.Close()

		initial, err := e.LoadConversation(context.Background(), testConversationID)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.InstallConversation(context.Background(), initial); err != nil {
			t.Fatal(err)
		}
		if !e.State().ReadOnly {
			t.Fatal("setup: conversation not read-only")
		}

		// Simulate transient CurrentUser failure on an uncached refresh.
		e.do(func() { e.currentUserID = "" })
		backend.err = errors.New("profile unavailable")
		refreshed, err := e.LoadConversation(context.Background(), testConversationID)
		if err != nil {
			t.Fatal(err)
		}
		if refreshed.ownerChecked {
			t.Fatal("setup: refreshed conversation unexpectedly checked owner")
		}
		if _, err := e.RefreshConversation(context.Background(), refreshed); err != nil {
			t.Fatal(err)
		}
		if !e.State().ReadOnly {
			t.Fatal("refresh cleared read-only after identity lookup failure")
		}
	})

	t.Run("LoadConversation caches non-empty user ID while CurrentUser stays live", func(t *testing.T) {
		resp := makeResponse("Shared", assistant.AssistantMessage("m1", assistant.TextContent("hi")))
		resp.Data.Attributes.OwnerUserUUID = "other-user"
		backend := &identityBackend{
			historyBackend: historyBackend{resp: resp},
			err:            errors.New("transient error"),
		}
		e := New(backend, Config{})
		defer e.Close()

		// Transient error is not cached.
		first, err := e.LoadConversation(context.Background(), testConversationID)
		if err != nil {
			t.Fatal(err)
		}
		if first.ownerChecked || backend.calls != 1 {
			t.Fatalf("after error: ownerChecked=%v calls=%d, want false, 1", first.ownerChecked, backend.calls)
		}

		// Empty user ID is not cached and does not mark the conversation read-only.
		backend.err = nil
		backend.user = assistant.CurrentUser{ID: ""}
		second, err := e.LoadConversation(context.Background(), testConversationID)
		if err != nil {
			t.Fatal(err)
		}
		if second.ownerChecked || second.readOnly || backend.calls != 2 {
			t.Fatalf("after empty ID: ownerChecked=%v readOnly=%v calls=%d, want false, false, 2", second.ownerChecked, second.readOnly, backend.calls)
		}

		// Non-empty user ID is cached across subsequent LoadConversation calls.
		backend.user = assistant.CurrentUser{ID: "me"}
		third, err := e.LoadConversation(context.Background(), testConversationID)
		if err != nil {
			t.Fatal(err)
		}
		if !third.ownerChecked || !third.readOnly || backend.calls != 3 {
			t.Fatalf("after valid ID: ownerChecked=%v readOnly=%v calls=%d, want true, true, 3", third.ownerChecked, third.readOnly, backend.calls)
		}
		fourth, err := e.LoadConversation(context.Background(), testConversationID)
		if err != nil {
			t.Fatal(err)
		}
		if !fourth.ownerChecked || !fourth.readOnly || backend.calls != 3 {
			t.Fatalf("cached load: ownerChecked=%v readOnly=%v calls=%d, want true, true, 3", fourth.ownerChecked, fourth.readOnly, backend.calls)
		}

		// Explicit CurrentUser still hits the backend live and refreshes the cached ID.
		backend.user = assistant.CurrentUser{ID: "other-user"}
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		got, err := e.CurrentUser(ctx)
		if err != nil || got.ID != "other-user" || backend.calls != 4 {
			t.Fatalf("CurrentUser = (%+v, %v, calls=%d), want other-user, nil, 4", got, err, backend.calls)
		}
		fifth, err := e.LoadConversation(context.Background(), testConversationID)
		if err != nil {
			t.Fatal(err)
		}
		if !fifth.ownerChecked || fifth.readOnly || backend.calls != 4 {
			t.Fatalf("after live refresh: ownerChecked=%v readOnly=%v calls=%d, want true, false, 4", fifth.ownerChecked, fifth.readOnly, backend.calls)
		}
	})

	t.Run("refresh preserves unsent local prompts in original order", func(t *testing.T) {
		backend := &historyBackend{
			resp: makeResponse(
				"Title",
				assistant.AssistantMessage("m1", assistant.TextContent("initial")),
				assistant.Message{MessageID: "m2", Role: "user", Content: assistant.TextContent("later prompt")},
				assistant.AssistantMessage("m3", assistant.TextContent("later reply")),
			),
		}
		e := engineWithConversation(backend, testConversationID, assistant.AssistantMessage("m1", assistant.TextContent("initial")))
		defer e.Close()

		// Unknown skill fails before reaching backend; prompt stays right after m1.
		evs := collect(turnEvents(e, context.Background(), TurnInput{
			Message: "failed local prompt",
			Skill:   &SkillInvocation{Name: "missing"},
		}))
		if len(evs) == 0 || evs[len(evs)-1].Kind != EventError {
			t.Fatalf("expected pre-send error, got %+v", evs)
		}

		loaded, err := e.LoadConversation(context.Background(), testConversationID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.RefreshConversation(context.Background(), loaded); err != nil {
			t.Fatal(err)
		}
		blocks := e.State().Blocks
		if len(blocks) != 4 || blocks[1].Markdown.Content != "failed local prompt" || blocks[2].Markdown.Content != "later prompt" {
			t.Fatalf("unsent prompt out of order after refresh: %+v", blocks)
		}
	})

	t.Run("refresh advances background task block revisions", func(t *testing.T) {
		taskID := "task-1"
		taskMsg := func(id, text string) assistant.Message {
			m := assistant.AssistantMessage(id, assistant.TextContent(text))
			m.BackgroundTaskID = &taskID
			return m
		}
		endMsg := assistant.AssistantMessage("tm-end", assistant.Content{
			Type:     assistant.ContentBackgroundTaskUpdate,
			Progress: &assistant.ProgressPayload{TaskID: taskID, EventType: "final"},
		})
		endMsg.BackgroundTaskID = &taskID
		backend := &historyBackend{
			resp: makeResponse("Title", taskMsg("tm1", "full task output"), endMsg),
		}
		e := engineWithConversation(backend, testConversationID)
		defer e.Close()
		prevTask := newTask(taskID)
		prevTask.transcript.AppendMessage(taskMsg("tm1", "partial"))
		prevTask.transcript.FinalizeAll()
		e.do(func() { e.tasks = []*task{prevTask} })
		beforeRev := e.State().Tasks[0].Blocks[0].Rev

		loaded, err := e.LoadConversation(context.Background(), testConversationID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.RefreshConversation(context.Background(), loaded); err != nil {
			t.Fatal(err)
		}
		after := e.State().Tasks[0].Blocks[0]
		if after.Markdown.Content != "full task output" || after.Rev <= beforeRev {
			t.Fatalf("task block after refresh = (content=%q, rev=%d), want full output with rev > %d", after.Markdown.Content, after.Rev, beforeRev)
		}
	})

	t.Run("refresh preserves send-failed prompts unless server persisted them", func(t *testing.T) {
		backend := &historyBackend{
			scriptBackend: scriptBackend{err: errors.New("get OAuth access token: expired")},
			resp:          makeResponse("Title", assistant.AssistantMessage("m1", assistant.TextContent("initial"))),
		}
		e := engineWithConversation(backend, testConversationID, assistant.AssistantMessage("m1", assistant.TextContent("initial")))
		defer e.Close()

		collect(turnEvents(e, context.Background(), TurnInput{Message: "send failed prompt"}))

		// Server history does not have the prompt -> preserved.
		loaded, err := e.LoadConversation(context.Background(), testConversationID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.RefreshConversation(context.Background(), loaded); err != nil {
			t.Fatal(err)
		}
		if blocks := e.State().Blocks; len(blocks) != 2 || blocks[1].Markdown.Content != "send failed prompt" {
			t.Fatalf("send-failed prompt not preserved: %+v", blocks)
		}

		// Once server history includes the prompt -> not duplicated.
		backend.resp = makeResponse(
			"Title",
			assistant.AssistantMessage("m1", assistant.TextContent("initial")),
			assistant.Message{MessageID: "m2", Role: "user", Content: assistant.TextContent("send failed prompt")},
		)
		loaded2, err := e.LoadConversation(context.Background(), testConversationID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.RefreshConversation(context.Background(), loaded2); err != nil {
			t.Fatal(err)
		}
		if blocks := e.State().Blocks; len(blocks) != 2 || blocks[1].ID.Scope != ScopeMessage {
			t.Fatalf("persisted prompt duplicated: %+v", blocks)
		}
	})

	t.Run("refresh preserves local denied and cancelled tool outcomes", func(t *testing.T) {
		callMsg := clientCallMsg("c1", "write_file", `{"path":"a.go"}`)
		respMsg := assistant.Message{
			MessageID: "r1",
			Role:      "user",
			Content: assistant.Content{
				Type: assistant.ContentClientToolResponse,
				Tool: &assistant.ToolPayload{ToolCallID: "c1", Status: "error"},
			},
		}
		backend := &historyBackend{
			resp: makeResponse("Title", callMsg, respMsg),
		}
		e := engineWithConversation(backend, testConversationID, callMsg)
		defer e.Close()
		e.do(func() {
			e.transcript.MarkToolExecuted("c1", ToolResult{Output: "denied", IsError: true, Denied: true})
		})

		loaded, err := e.LoadConversation(context.Background(), testConversationID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.RefreshConversation(context.Background(), loaded); err != nil {
			t.Fatal(err)
		}
		if got := e.State().Blocks[0].Tool.Status; got != ToolDenied {
			t.Fatalf("tool status after refresh = %v, want ToolDenied", got)
		}
	})

	t.Run("refresh does not overwrite persisted ToolSuccess with stale ToolCancelled", func(t *testing.T) {
		callMsg := clientCallMsg("c1", "write_file", `{"path":"a.go"}`)
		respMsg := assistant.Message{
			MessageID: "r1",
			Role:      "user",
			Content: assistant.Content{
				Type: assistant.ContentClientToolResponse,
				Tool: &assistant.ToolPayload{ToolCallID: "c1", Status: "success"},
			},
		}
		backend := &historyBackend{resp: makeResponse("Title", callMsg, respMsg)}
		e := engineWithConversation(backend, testConversationID, callMsg)
		defer e.Close()
		e.do(func() {
			e.transcript.MarkToolExecuted("c1", ToolResult{Output: "interrupted", IsError: true, Cancelled: true})
		})

		loaded, err := e.LoadConversation(context.Background(), testConversationID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.RefreshConversation(context.Background(), loaded); err != nil {
			t.Fatal(err)
		}
		if got := e.State().Blocks[0].Tool.Status; got != ToolSuccess {
			t.Fatalf("tool status after refresh = %v, want ToolSuccess", got)
		}
	})

	t.Run("refresh preserves live IsError blocks without duplicating persisted copy", func(t *testing.T) {
		errMsg := assistant.AssistantMessage("e1", assistant.TextContent("Rate limit reached"))
		errMsg.IsError = true
		backend := &historyBackend{
			resp: makeResponse("Title", assistant.AssistantMessage("e1", assistant.TextContent("Rate limit reached"))),
		}
		e := engineWithConversation(backend, testConversationID, errMsg)
		defer e.Close()

		loaded, err := e.LoadConversation(context.Background(), testConversationID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.RefreshConversation(context.Background(), loaded); err != nil {
			t.Fatal(err)
		}
		blocks := e.State().Blocks
		if len(blocks) != 1 || !blocks[0].Error {
			t.Fatalf("blocks after refresh = %+v, want single Error block", blocks)
		}
	})

	t.Run("refresh does not roll back newer live task observer state", func(t *testing.T) {
		taskID := "task-live"
		taskMsg := func(id, text string) assistant.Message {
			m := assistant.AssistantMessage(id, assistant.TextContent(text))
			m.BackgroundTaskID = &taskID
			return m
		}
		// Snapshot only has 1 block and still looks running.
		backend := &historyBackend{
			resp: makeResponse("Title", taskMsg("tm1", "step 1")),
		}
		e := engineWithConversation(backend, testConversationID)
		defer e.Close()

		liveTask := newTask(taskID)
		liveTask.Status = TaskDone
		liveTask.transcript.AppendMessage(taskMsg("tm1", "step 1"))
		liveTask.transcript.AppendMessage(taskMsg("tm2", "final result"))
		liveTask.transcript.FinalizeAll()
		e.do(func() { e.tasks = []*task{liveTask} })

		loaded, err := e.LoadConversation(context.Background(), testConversationID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.RefreshConversation(context.Background(), loaded); err != nil {
			t.Fatal(err)
		}
		got := e.State().Tasks[0]
		if got.Status != TaskDone || len(got.Blocks) != 2 {
			t.Fatalf("live task rolled back: status=%v blocks=%d, want TaskDone/2", got.Status, len(got.Blocks))
		}
	})

	t.Run("refresh keeps send-failed prompt when later prompt has different context", func(t *testing.T) {
		backend := &historyBackend{
			scriptBackend: scriptBackend{err: errors.New("offline")},
			resp: makeResponse(
				"Title",
				assistant.AssistantMessage("m1", assistant.TextContent("initial")),
				assistant.Message{
					MessageID:       "m2",
					Role:            "user",
					Content:         assistant.TextContent("check this"),
					ContextEntities: json.RawMessage(`[{"type":"service","id":"checkout"}]`),
				},
			),
		}
		e := engineWithConversation(backend, testConversationID, assistant.AssistantMessage("m1", assistant.TextContent("initial")))
		defer e.Close()

		collect(turnEvents(e, context.Background(), TurnInput{
			Message: "check this",
			Context: &assistant.AssistantContext{Entities: []assistant.ContextEntity{{Type: "service", ID: "payments"}}},
		}))

		loaded, err := e.LoadConversation(context.Background(), testConversationID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.RefreshConversation(context.Background(), loaded); err != nil {
			t.Fatal(err)
		}
		if blocks := e.State().Blocks; len(blocks) != 3 {
			t.Fatalf("failed prompt with distinct context dropped: %+v", blocks)
		}
	})

	t.Run("refresh preserves locally completed tool result over unanswered server call", func(t *testing.T) {
		callMsg := clientCallMsg("c1", "write_file", `{"path":"a.go"}`)
		backend := &historyBackend{
			resp: makeResponse("Title", callMsg),
		}
		e := engineWithConversation(backend, testConversationID, callMsg)
		defer e.Close()
		e.do(func() {
			e.transcript.MarkToolExecuted("c1", ToolResult{Output: "wrote a.go"})
		})

		loaded, err := e.LoadConversation(context.Background(), testConversationID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.RefreshConversation(context.Background(), loaded); err != nil {
			t.Fatal(err)
		}
		e.SettleRestoredTools(nil)
		if got := e.State().Blocks[0].Tool.Status; got != ToolSuccess {
			t.Fatalf("tool status after refresh + settle = %v, want ToolSuccess", got)
		}
		if len(e.continuation) != 0 {
			t.Fatalf("resolved tool remained in continuation: %+v", e.continuation)
		}
	})

	t.Run("refresh preserves tool RenderState and rebases outages and live task places", func(t *testing.T) {
		callMsg := clientCallMsg("c1", "write_file", `{"path":"a.go"}`)
		respMsg := assistant.Message{
			MessageID: "r1",
			Role:      "user",
			Content: assistant.Content{
				Type: assistant.ContentClientToolResponse,
				Tool: &assistant.ToolPayload{ToolCallID: "c1", Status: "success"},
			},
		}
		taskID := "task-anchor"
		taskMsg := assistant.AssistantMessage("tm1", assistant.TextContent("running"))
		taskMsg.BackgroundTaskID = &taskID

		backend := &historyBackend{
			scriptBackend: scriptBackend{rounds: [][]assistant.Message{{callMsg, respMsg}}},
			resp: makeResponse(
				"Title",
				assistant.Message{MessageID: "srv-u1", Role: "user", Content: assistant.TextContent("edit file")},
				callMsg,
				respMsg,
				taskMsg,
			),
		}
		e := New(backend, Config{ConversationID: testConversationID})
		defer e.Close()

		collect(turnEvents(e, context.Background(), TurnInput{Message: "edit file"}))
		localUserID := e.State().Blocks[0].ID
		liveTask := newTask(taskID)
		liveTask.transcript.AppendMessage(taskMsg)
		liveTask.place(localUserID, nil)
		// Add a second live-only task update anchored to localUserID (not yet in history).
		liveMsg2 := assistant.AssistantMessage("tm2", assistant.TextContent("still running"))
		liveMsg2.BackgroundTaskID = &taskID
		liveTask.transcript.AppendMessage(liveMsg2)
		liveTask.place(localUserID, []*task{liveTask})
		e.do(func() {
			e.transcript.SetToolRenderState("c1", "crlf-annotation")
			e.outages = []Connection{{After: localUserID}}
			e.tasks = []*task{liveTask}
		})

		loaded, err := e.LoadConversation(context.Background(), testConversationID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.RefreshConversation(context.Background(), loaded); err != nil {
			t.Fatal(err)
		}
		wantUserID := BlockID{Scope: ScopeMessage, Key: "srv-u1", Kind: assistant.KindText}
		st := e.State()
		if st.Blocks[1].Tool.RenderState != "crlf-annotation" {
			t.Fatalf("RenderState = %v, want crlf-annotation", st.Blocks[1].Tool.RenderState)
		}
		if st.Outages[0].After != wantUserID {
			t.Fatalf("outage After = %+v, want %+v", st.Outages[0].After, wantUserID)
		}
		if st.Tasks[0].Places[1].After != wantUserID {
			t.Fatalf("live tail task Place.After = %+v, want %+v", st.Tasks[0].Places[1].After, wantUserID)
		}
	})

	t.Run("SettleRestoredTools marks active approval_request awaiting approval without PendingApprovals", func(t *testing.T) {
		approvalCall := clientCallMsg("a1", "approval_request", `{"tool_name":"delete_monitor"}`)
		stoppedApproval := clientCallMsg("a2", "approval_request", `{"tool_name":"delete_dashboard"}`)
		stopMsg := assistant.AssistantMessage("stop", assistant.Content{Type: assistant.ContentUserStop, Stop: &assistant.StopPayload{Content: "stopped"}})
		localCall := clientCallMsg("c2", "read_file", `{"path":"a.go"}`)
		backend := &historyBackend{resp: makeResponse("Title", stoppedApproval, stopMsg, approvalCall, localCall)}
		e := New(backend, Config{})
		defer e.Close()
		loaded, err := e.LoadConversation(context.Background(), testConversationID)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.InstallConversation(context.Background(), loaded); err != nil {
			t.Fatal(err)
		}

		e.SettleRestoredTools(nil)
		st := e.State()
		if st.Blocks[0].Tool.Status != ToolCancelled {
			t.Fatalf("stopped-turn approval_request = %v, want ToolCancelled", st.Blocks[0].Tool.Status)
		}
		if st.Blocks[1].Tool.Status != ToolAwaitingApproval || st.Blocks[1].Tool.Approval != nil {
			t.Fatalf("active approval_request = (status=%v, approval=%v), want ToolAwaitingApproval/nil", st.Blocks[1].Tool.Status, st.Blocks[1].Tool.Approval)
		}
		if len(st.PendingApprovals()) != 0 {
			t.Fatalf("browser-only approval leaked into PendingApprovals: %+v", st.PendingApprovals())
		}
		if st.Blocks[2].Tool.Status != ToolCancelled {
			t.Fatalf("abandoned local tool status = %v, want ToolCancelled", st.Blocks[2].Tool.Status)
		}
	})

	t.Run("a new turn supersedes a browser approval gate once the backend accepts it", func(t *testing.T) {
		broken := fmt.Errorf("%w: read stream: unexpected EOF", assistant.ErrStreamBroken)
		forbidden := &assistant.APIError{StatusCode: http.StatusForbidden}
		tests := []struct {
			name      string
			skill     *SkillInvocation
			err       error
			reconnect bool
			want      ToolStatus
			// accepted means the gate leaves the continuation and the prompt
			// is not unsent.
			accepted bool
		}{
			{name: "local preparation failure", skill: &SkillInvocation{Name: "missing"}, want: ToolAwaitingApproval},
			{name: "refused send", err: errors.New("connection refused"), want: ToolAwaitingApproval},
			{name: "stream broke and reconnecting ended before replay", err: broken, reconnect: true, want: ToolCancelled, accepted: true},
			{name: "stream broke without reconnecting", err: broken, want: ToolCancelled, accepted: true},
			{name: "answered turn", want: ToolCancelled, accepted: true},
		}
		for _, test := range tests {
			t.Run(test.name, func(t *testing.T) {
				backend := &taskBackend{
					historyBackend: historyBackend{
						scriptBackend: scriptBackend{err: test.err},
						resp:          makeResponse("Title", clientCallMsg("a1", "approval_request", `{"tool_name":"delete_monitor"}`)),
					},
					attachments: [][]assistant.Message{nil},
					errs:        []error{forbidden},
				}
				e := New(backend, Config{Reconnect: test.reconnect})
				defer e.Close()
				loaded, err := e.LoadConversation(context.Background(), testConversationID)
				if err != nil {
					t.Fatal(err)
				}
				if err := e.InstallConversation(context.Background(), loaded); err != nil {
					t.Fatal(err)
				}
				e.SettleRestoredTools(nil)

				evs := collect(turnEvents(e, context.Background(), TurnInput{Message: "next", Skill: test.skill}))
				var published State
				for _, ev := range evs {
					if ev.Kind == EventState {
						published = ev.State
					}
				}
				st := e.State()
				if got := st.Blocks[0].Tool.Status; got != test.want {
					t.Fatalf("approval_request = %v, want %v", got, test.want)
				}
				wantPending, wantUnsent := 1, []BlockID{st.Blocks[1].ID}
				if test.accepted {
					wantPending, wantUnsent = 0, nil
				}
				if pending := get(e, func() int { return len(e.continuation) }); pending != wantPending {
					t.Fatalf("continuation has %d calls, want %d", pending, wantPending)
				}
				if !slices.Equal(st.Unsent, wantUnsent) || !slices.Equal(published.Unsent, wantUnsent) {
					t.Fatalf("Unsent = state %v / published %v, want %v", st.Unsent, published.Unsent, wantUnsent)
				}
				if followed := len(backend.attached()) > 0; followed != test.reconnect {
					t.Fatalf("followed the broken stream = %v, want %v", followed, test.reconnect)
				}
			})
		}
	})

	t.Run("refresh does not mask persisted error with restore-only synthetic cancellation", func(t *testing.T) {
		serverCall := assistant.AssistantMessage("s1", assistant.ToolCallContent("c-srv", "search_logs", `{}`))
		errResp := assistant.AssistantMessage("s2", assistant.Content{
			Type: assistant.ContentToolResponse,
			Tool: &assistant.ToolPayload{ToolCallID: "c-srv", Status: "error"},
		})
		backend := &historyBackend{resp: makeResponse("Title", serverCall, errResp)}
		e := engineWithConversation(backend, testConversationID, serverCall)
		defer e.Close()
		e.SettleRestoredTools(nil)
		if e.State().Blocks[0].Tool.Status != ToolCancelled {
			t.Fatal("setup: expected synthetic interrupt")
		}

		loaded, err := e.LoadConversation(context.Background(), testConversationID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.RefreshConversation(context.Background(), loaded); err != nil {
			t.Fatal(err)
		}
		if got := e.State().Blocks[0].Tool.Status; got != ToolError {
			t.Fatalf("persisted error status = %v, want ToolError (not synthetic ToolCancelled)", got)
		}
	})

	t.Run("refresh anchors unpersisted turn error after remapped persisted prompt", func(t *testing.T) {
		errMsg := assistant.AssistantMessage("e-unpersisted", assistant.TextContent("Context limit"))
		errMsg.IsError = true
		backend := &historyBackend{
			scriptBackend: scriptBackend{rounds: [][]assistant.Message{{errMsg}}},
			resp: makeResponse(
				"Title",
				assistant.Message{MessageID: "srv-u1", Role: "user", Content: assistant.TextContent("prompt 1")},
				assistant.AssistantMessage("srv-check", assistant.TextContent("scheduled check reply")),
			),
		}
		e := New(backend, Config{ConversationID: testConversationID})
		defer e.Close()
		collect(turnEvents(e, context.Background(), TurnInput{Message: "prompt 1"}))

		loaded, err := e.LoadConversation(context.Background(), testConversationID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.RefreshConversation(context.Background(), loaded); err != nil {
			t.Fatal(err)
		}
		blocks := e.State().Blocks
		if len(blocks) != 3 || blocks[0].ID.Key != "srv-u1" || !blocks[1].Error || blocks[2].ID.Key != "srv-check" {
			t.Fatalf("unpersisted error moved past later reply: %+v", blocks)
		}
	})

	t.Run("matchLocalUserBlocks omits ambiguous duplicate prompts", func(t *testing.T) {
		prev := []Block{{ID: BlockID{Scope: ScopeLocal, Key: "1"}, Role: assistant.RoleUser, Markdown: &assistant.MarkdownPayload{Content: "ping"}}}
		next := []Block{
			{ID: BlockID{Scope: ScopeMessage, Key: "other-client", Kind: assistant.KindText}, Role: assistant.RoleUser, Markdown: &assistant.MarkdownPayload{Content: "ping"}},
			{ID: BlockID{Scope: ScopeMessage, Key: "cli-copy", Kind: assistant.KindText}, Role: assistant.RoleUser, Markdown: &assistant.MarkdownPayload{Content: "ping"}},
		}
		if remap := matchLocalUserBlocks(prev, next, nil); len(remap) != 0 {
			t.Fatalf("ambiguous duplicate prompt remapped: %+v", remap)
		}
	})

	t.Run("refresh deduplicates send-failed prompt past intervening prompt from another client", func(t *testing.T) {
		backend := &historyBackend{
			scriptBackend: scriptBackend{err: errors.New("stream dropped")},
			resp: makeResponse(
				"Title",
				assistant.AssistantMessage("m1", assistant.TextContent("initial")),
				assistant.Message{MessageID: "other-u", Role: "user", Content: assistant.TextContent("from web")},
				assistant.Message{MessageID: "cli-u", Role: "user", Content: assistant.TextContent("from cli")},
			),
		}
		e := engineWithConversation(backend, testConversationID, assistant.AssistantMessage("m1", assistant.TextContent("initial")))
		defer e.Close()
		collect(turnEvents(e, context.Background(), TurnInput{Message: "from cli"}))

		loaded, err := e.LoadConversation(context.Background(), testConversationID)
		if err != nil {
			t.Fatal(err)
		}
		remap, err := e.RefreshConversation(context.Background(), loaded)
		if err != nil {
			t.Fatal(err)
		}
		blocks := e.State().Blocks
		if len(blocks) != 3 || blocks[2].ID.Key != "cli-u" {
			t.Fatalf("send-failed prompt duplicated past intervening prompt: %+v", blocks)
		}
		if want := (BlockID{Scope: ScopeMessage, Key: "cli-u", Kind: assistant.KindText}); remap[BlockID{Scope: ScopeLocal, Key: "1"}] != want {
			t.Fatalf("remap = %+v, want local:1 -> %+v", remap, want)
		}
	})

	t.Run("refresh keeps monotonic task arrival numbers across retained and refreshed tasks", func(t *testing.T) {
		t1ID, t2ID := "task-1", "task-2"
		msgFor := func(tid, mid, text string) assistant.Message {
			m := assistant.AssistantMessage(mid, assistant.TextContent(text))
			m.BackgroundTaskID = &tid
			return m
		}
		backend := &historyBackend{
			resp: makeResponse(
				"Title",
				assistant.AssistantMessage("m1", assistant.TextContent("anchor")),
				msgFor(t1ID, "t1-m1", "t1 step 1"),
				msgFor(t2ID, "t2-m1", "t2 step 1"),
				msgFor(t2ID, "t2-end", "t2 done"),
			),
		}
		e := engineWithConversation(backend, testConversationID, assistant.AssistantMessage("m1", assistant.TextContent("anchor")))
		defer e.Close()
		live1 := newTask(t1ID)
		live1.transcript.AppendMessage(msgFor(t1ID, "t1-m1", "t1 step 1"))
		live1.place(e.State().Blocks[0].ID, []*task{live1})
		live1.transcript.AppendMessage(msgFor(t1ID, "t1-m2", "t1 live step 2"))
		live1.place(e.State().Blocks[0].ID, []*task{live1})
		e.do(func() { e.tasks = []*task{live1} })

		loaded, err := e.LoadConversation(context.Background(), testConversationID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.RefreshConversation(context.Background(), loaded); err != nil {
			t.Fatal(err)
		}
		seen := map[int]bool{}
		for _, task := range e.State().Tasks {
			for _, p := range task.Places {
				if seen[p.Arrival] {
					t.Fatalf("duplicate task Arrival %d across tasks: %+v", p.Arrival, e.State().Tasks)
				}
				seen[p.Arrival] = true
			}
		}
	})

	t.Run("refresh replaces TaskFailed local task when history still shows it running", func(t *testing.T) {
		taskID := "task-failed"
		taskMsg := func(id, text string) assistant.Message {
			m := assistant.AssistantMessage(id, assistant.TextContent(text))
			m.BackgroundTaskID = &taskID
			return m
		}
		backend := &historyBackend{
			resp: makeResponse("Title", taskMsg("tm1", "step 1"), taskMsg("tm2", "step 2")),
		}
		e := engineWithConversation(backend, testConversationID)
		defer e.Close()
		failedTask := newTask(taskID)
		failedTask.Status = TaskFailed
		failedTask.transcript.AppendMessage(taskMsg("tm1", "step 1"))
		e.do(func() { e.tasks = []*task{failedTask} })

		loaded, err := e.LoadConversation(context.Background(), testConversationID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.RefreshConversation(context.Background(), loaded); err != nil {
			t.Fatal(err)
		}
		got := e.State().Tasks[0]
		if got.Status != TaskRunning || len(got.Blocks) != 2 {
			t.Fatalf("failed task not replaced: status=%v blocks=%d, want TaskRunning/2", got.Status, len(got.Blocks))
		}
	})

	t.Run("refresh keeps known-unsent prompt chain anchored to retained local block", func(t *testing.T) {
		backend := &historyBackend{
			resp: makeResponse(
				"Title",
				assistant.Message{MessageID: "srv-retry", Role: "user", Content: assistant.TextContent("repeat")},
				assistant.AssistantMessage("srv-ans", assistant.TextContent("ok")),
			),
		}
		e := engineWithConversation(backend, testConversationID)
		defer e.Close()

		// Both prompts fail pre-exchange (definitely unsent), then a retry of "repeat" succeeds.
		collect(turnEvents(e, context.Background(), TurnInput{Message: "repeat", Skill: &SkillInvocation{Name: "missing"}}))
		collect(turnEvents(e, context.Background(), TurnInput{Message: "second failed", Skill: &SkillInvocation{Name: "missing"}}))
		collect(turnEvents(e, context.Background(), TurnInput{Message: "repeat"}))

		loaded, err := e.LoadConversation(context.Background(), testConversationID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.RefreshConversation(context.Background(), loaded); err != nil {
			t.Fatal(err)
		}
		blocks := e.State().Blocks
		if len(blocks) != 4 || blocks[0].Markdown.Content != "repeat" || blocks[1].Markdown.Content != "second failed" || blocks[2].ID.Key != "srv-retry" {
			t.Fatalf("unsent chain displaced past retry: %+v", blocks)
		}
	})

	t.Run("refresh remaps chained unsent prompt anchor without falsely dropping second prompt", func(t *testing.T) {
		backend := &historyBackend{
			scriptBackend: scriptBackend{err: errors.New("offline")},
			resp: makeResponse(
				"Title",
				assistant.Message{MessageID: "srv-old", Role: "user", Content: assistant.TextContent("repeat")},
				assistant.Message{MessageID: "srv-a", Role: "user", Content: assistant.TextContent("prompt A")},
			),
		}
		e := engineWithConversation(backend, testConversationID,
			assistant.Message{MessageID: "srv-old", Role: "user", Content: assistant.TextContent("repeat")},
		)
		defer e.Close()

		collect(turnEvents(e, context.Background(), TurnInput{Message: "prompt A"}))
		backend.failOn = 2
		collect(turnEvents(e, context.Background(), TurnInput{Message: "repeat"}))

		loaded, err := e.LoadConversation(context.Background(), testConversationID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.RefreshConversation(context.Background(), loaded); err != nil {
			t.Fatal(err)
		}
		blocks := e.State().Blocks
		if len(blocks) != 3 || blocks[2].Markdown.Content != "repeat" || blocks[2].ID.Scope != ScopeLocal {
			t.Fatalf("second unsent prompt falsely dropped or misordered: %+v", blocks)
		}
	})

	t.Run("rejects mismatched conversation", func(t *testing.T) {
		backend := &historyBackend{
			resp: makeResponse("Other", assistant.AssistantMessage("m9", assistant.TextContent("other"))),
		}
		e := engineWithConversation(backend, testConversationID, assistant.AssistantMessage("m1", assistant.TextContent("keep")))
		defer e.Close()

		loaded, err := e.LoadConversation(context.Background(), otherID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.RefreshConversation(context.Background(), loaded); !errors.Is(err, ErrConversationMismatch) {
			t.Fatalf("err = %v, want ErrConversationMismatch", err)
		}
		if got := e.State().Blocks; len(got) != 1 || got[0].Markdown.Content != "keep" {
			t.Fatalf("transcript modified on mismatch: %+v", got)
		}
	})

	t.Run("rejects while busy", func(t *testing.T) {
		started := make(chan struct{})
		hold := make(chan struct{})
		backend := &historyBackend{
			scriptBackend: scriptBackend{
				rounds:  [][]assistant.Message{{assistant.AssistantMessage("m-busy", assistant.TextContent("working"))}},
				started: started,
				hold:    hold,
			},
			resp: makeResponse("New", assistant.AssistantMessage("m2", assistant.TextContent("refreshed"))),
		}
		e := engineWithConversation(backend, testConversationID, assistant.AssistantMessage("m1", assistant.TextContent("keep")))
		defer e.Close()

		loaded, err := e.LoadConversation(context.Background(), testConversationID)
		if err != nil {
			t.Fatal(err)
		}
		events := turnEvents(e, context.Background(), TurnInput{Message: "busy"})
		<-started
		if _, err := e.RefreshConversation(context.Background(), loaded); !errors.Is(err, ErrOperationActive) {
			t.Fatalf("err = %v, want ErrOperationActive", err)
		}
		close(hold)
		collect(events)
	})

	t.Run("rejects nil conversation and canceled context", func(t *testing.T) {
		e := engineWithConversation(&historyBackend{}, testConversationID)
		defer e.Close()

		if _, err := e.RefreshConversation(context.Background(), nil); !errors.Is(err, ErrInvalidConversationID) {
			t.Fatalf("nil err = %v, want ErrInvalidConversationID", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := e.RefreshConversation(ctx, &Conversation{id: testConversationID}); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled err = %v, want context.Canceled", err)
		}
	})
}
