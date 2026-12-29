package agent

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/auth"
)

// Retries back off while nothing answers, honor the server's pause, and stop
// only when retrying cannot help.
func TestReconnectDelay(t *testing.T) {
	offline := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("network is unreachable")}
	status := func(code int, retryAfter time.Duration) error {
		return &assistant.APIError{StatusCode: code, RetryAfter: retryAfter}
	}
	for _, test := range []struct {
		name      string
		err       error
		failures  int
		replayed  bool
		refreshes bool // the client can replace rejected credentials
		wantDelay time.Duration
		wantRetry bool
	}{
		{name: "offline once", err: offline, failures: 1, wantDelay: time.Second, wantRetry: true},
		{name: "offline twice", err: offline, failures: 2, wantDelay: 2 * time.Second, wantRetry: true},
		{name: "offline thrice", err: offline, failures: 3, wantDelay: 4 * time.Second, wantRetry: true},
		{name: "offline 4", err: offline, failures: 4, wantDelay: 8 * time.Second, wantRetry: true},
		{name: "offline 5", err: offline, failures: 5, wantDelay: 16 * time.Second, wantRetry: true},
		{name: "offline 6", err: offline, failures: 6, wantDelay: 30 * time.Second, wantRetry: true},
		{name: "offline long", err: offline, failures: 40, wantDelay: 30 * time.Second, wantRetry: true},
		{name: "server error", err: status(http.StatusServiceUnavailable, 0), failures: 4, wantDelay: 8 * time.Second, wantRetry: true},
		{name: "server error long", err: status(http.StatusServiceUnavailable, 0), failures: 40, wantDelay: 30 * time.Second, wantRetry: true},
		{name: "server pause", err: status(http.StatusServiceUnavailable, 40*time.Second), failures: 1, wantDelay: 40 * time.Second, wantRetry: true},
		{name: "short server pause", err: status(http.StatusTooManyRequests, 2*time.Second), failures: 4, wantDelay: 8 * time.Second, wantRetry: true},
		{name: "rejected login", err: status(http.StatusUnauthorized, 0), failures: 1, refreshes: true, wantDelay: time.Second, wantRetry: true},
		{name: "rejected API keys", err: status(http.StatusUnauthorized, 0), failures: 1},
		{name: "forbidden", err: status(http.StatusForbidden, 0), failures: 1},
		{name: "bad request", err: status(http.StatusBadRequest, 0), failures: 1},
		{name: "not found yet", err: status(http.StatusNotFound, 0), failures: 1, wantDelay: time.Second, wantRetry: true},
		{name: "not found after a replay", err: status(http.StatusNotFound, 0), failures: 1, replayed: true},
		{name: "expired login", err: fmt.Errorf("refresh: %w", auth.ErrReauthRequired), failures: 1},
		{name: "replaced login", err: fmt.Errorf("%w; restart Bits to use the new login", auth.ErrSessionReplaced), failures: 1},
		{name: "rejected stream", err: fmt.Errorf("%w: missing required header %q", assistant.ErrStreamRejected, "X-Request-Accepted"), failures: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			delay, retry := reconnectDelay(test.err, test.failures, test.replayed, test.refreshes)
			if retry != test.wantRetry || retry && delay != test.wantDelay {
				t.Fatalf("reconnectDelay = %s, %v; want %s, %v", delay, retry, test.wantDelay, test.wantRetry)
			}
		})
	}
}

// A subscription rejected by the client's required-header check stops
// reconnecting immediately and ends the turn with the reason.
func TestReconnectStopsWhenStreamRejected(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Request-Accepted", "expected-value")
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	for _, test := range []struct {
		name       string
		redirect   bool
		wantReason string
	}{
		{name: "missing required header", wantReason: "X-Request-Accepted"},
		{name: "redirect rejected", redirect: true, wantReason: "redirect"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var subscriptions atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					subscriptions.Add(1)
					if test.redirect {
						http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
						return
					}
					w.WriteHeader(http.StatusOK)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("X-Request-Accepted", "expected-value")
				if _, err := fmt.Fprint(w, `{"data":{"type":"assistant-response","attributes":{"conversation_id":"0b6f1a52-2f2c-4c43-9a3e-1d2b3c4d5e6f","structured_message":{"role":"assistant","message_id":"m1","content":{"type":"markdown_fragment","content":"partial"}}}}}`+"\n\n"); err != nil {
					t.Errorf("write stream: %v", err)
					return
				}
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				conn, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Errorf("hijack: %v", err)
					return
				}
				if err := conn.Close(); err != nil {
					t.Errorf("close: %v", err)
				}
			}))
			defer server.Close()

			client := &assistant.Client{
				BaseURL:                   server.URL,
				HTTPClient:                server.Client(),
				RequiredStreamHeaderName:  "X-Request-Accepted",
				RequiredStreamHeaderValue: "expected-value",
			}
			e := New(client, Config{Reconnect: true})
			defer e.Close()

			events := drain(t, e, TurnInput{Message: "hi"})
			end := events[len(events)-1]
			if end.Kind != EventError || !end.BackendFailure || !errors.Is(end.Err, assistant.ErrStreamRejected) || !strings.Contains(end.Err.Error(), test.wantReason) {
				t.Fatalf("terminal event = %+v, want ErrStreamRejected mentioning %q", end, test.wantReason)
			}
			if c := e.State().Connection(); c != (Connection{}) || subscriptions.Load() != 1 {
				t.Fatalf("connection = %+v after %d subscriptions, want none after one", c, subscriptions.Load())
			}
		})
	}
}

// An interrupted replay that already delivered a current-turn is_error message
// before disconnecting must fail the turn rather than retrying into persisted
// history where is_error has been stripped.
func TestReconnectKeepsErrorFromInterruptedReplay(t *testing.T) {
	const convID = "0b6f1a52-2f2c-4c43-9a3e-1d2b3c4d5e6f"
	line := func(msg string) string {
		return `{"data":{"type":"assistant-response","attributes":{"conversation_id":"` + convID + `","structured_message":` + msg + `}}}` + "\n\n"
	}
	userMsg := `{"role":"user","message_id":"u1","content":{"type":"markdown_fragment","content":"hi"}}`
	startedMsg := `{"role":"assistant","message_id":"turn-0-started","content":{"type":"turn_status","status":"started"}}`
	partialMsg := `{"role":"assistant","message_id":"answer","content":{"type":"markdown_fragment","content":"Working. "}}`
	errorMsg := `{"role":"assistant","message_id":"answer","is_error":true,"content":{"type":"markdown_fragment","content":"Rate limit exceeded."}}`
	strippedMsg := `{"role":"assistant","message_id":"answer","content":{"type":"markdown_fragment","content":"Rate limit exceeded."}}`
	replayDone := `{"role":"assistant","message_id":"replay_complete","content":{"type":"replay_complete","replay_kind":"full"}}`

	hijackClose := func(w http.ResponseWriter) {
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		if err := conn.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	}

	var subscriptions atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if r.Method == http.MethodPost {
			if _, err := fmt.Fprint(w, line(partialMsg)); err != nil {
				t.Errorf("write send: %v", err)
				return
			}
			hijackClose(w)
			return
		}
		attempt := subscriptions.Add(1)
		if attempt == 1 {
			// Deliver the current turn's error during replay, then disconnect
			// before replay_complete.
			for _, m := range []string{userMsg, startedMsg, partialMsg, errorMsg} {
				if _, err := fmt.Fprint(w, line(m)); err != nil {
					t.Errorf("write interrupted replay: %v", err)
					return
				}
			}
			hijackClose(w)
			return
		}
		// A retry sees persisted history where is_error was stripped and the
		// turn is no longer running.
		for _, m := range []string{userMsg, partialMsg, strippedMsg, replayDone} {
			if _, err := fmt.Fprint(w, line(m)); err != nil {
				t.Errorf("write retry replay: %v", err)
				return
			}
		}
	}))
	defer server.Close()

	client := &assistant.Client{BaseURL: server.URL, HTTPClient: server.Client()}
	e := New(client, Config{Reconnect: true})
	defer e.Close()

	events := drain(t, e, TurnInput{Message: "hi"})
	end := events[len(events)-1]
	turnErr, ok := errors.AsType[*assistant.TurnError](end.Err)
	if end.Kind != EventError || end.BackendFailure || !ok || turnErr.Text != "Rate limit exceeded." {
		t.Fatalf("terminal event = %+v, want TurnError(%q)", end, "Rate limit exceeded.")
	}
	if subscriptions.Load() != 1 {
		t.Fatalf("subscriptions = %d, want 1", subscriptions.Load())
	}
	var answers, errBlocks []string
	for _, b := range e.State().Blocks {
		if b.Role != assistant.RoleAssistant || b.Markdown == nil {
			continue
		}
		if b.Error {
			errBlocks = append(errBlocks, b.Markdown.Content)
		} else {
			answers = append(answers, b.Markdown.Content)
		}
	}
	if wantAns, wantErr := []string{"Working. "}, []string{"Rate limit exceeded."}; fmt.Sprint(answers) != fmt.Sprint(wantAns) || fmt.Sprint(errBlocks) != fmt.Sprint(wantErr) {
		t.Fatalf("answers = %q, error blocks = %q; want %q and %q", answers, errBlocks, wantAns, wantErr)
	}
}

// With Reconnect enabled on a multi-agent backend, regular-API fallback turns
// follow a broken stream through /subscribe while duplex turns still fail
// without reconnecting.
func TestMultiAgentReconnectAppliesOnlyToFallbackTurns(t *testing.T) {
	const convID = "0b6f1a52-2f2c-4c43-9a3e-1d2b3c4d5e6f"
	line := func(msg string) string {
		return `{"data":{"type":"assistant-response","attributes":{"conversation_id":"` + convID + `","structured_message":` + msg + `}}}` + "\n\n"
	}
	userMsg := `{"role":"user","message_id":"u1","content":{"type":"markdown_fragment","content":"hi"}}`
	partialMsg := `{"role":"assistant","message_id":"m1","content":{"type":"markdown_fragment","content":"First part. "}}`
	finalMsg := `{"role":"assistant","message_id":"m2","content":{"type":"markdown_fragment","content":"First part. Second part."}}`
	replayDone := `{"role":"assistant","message_id":"replay_complete","content":{"type":"replay_complete","replay_kind":"full"}}`

	hijackClose := func(w http.ResponseWriter) {
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("hijack: %v", err)
			return
		}
		if err := conn.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	}

	for _, test := range []struct {
		name      string
		config    Config
		wantKind  EventKind
		wantSubs  int32
		wantReply string
	}{
		{
			name:      "regular API fallback reconnects",
			config:    Config{Reconnect: true, InferenceMode: "deep"},
			wantKind:  EventDone,
			wantSubs:  1,
			wantReply: "First part. Second part.",
		},
		{
			name:     "duplex stream does not reconnect",
			config:   Config{Reconnect: true},
			wantKind: EventError,
			wantSubs: 0,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var subscriptions atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/subscribe"):
					subscriptions.Add(1)
					w.Header().Set("Content-Type", "text/event-stream")
					for _, m := range []string{userMsg, finalMsg, replayDone} {
						if _, err := fmt.Fprint(w, line(m)); err != nil {
							t.Errorf("write subscribe: %v", err)
							return
						}
					}
				case strings.HasSuffix(r.URL.Path, "/cancel"):
					w.WriteHeader(http.StatusOK)
				case strings.Contains(r.URL.Path, "/multi-agent/"):
					w.Header().Set("Content-Type", "text/event-stream")
					w.Header().Set("X-Assistant-Conversation-ID", convID)
					w.Header().Set("X-Assistant-Multi-Agent-Run-ID", "run-1")
					w.Header().Set("X-Assistant-Multi-Agent-Root-Agent-ID", "root-1")
					if _, err := fmt.Fprint(w, `data: {"conversation_id":"`+convID+`","run_id":"run-1","agent_id":"root-1","sequence":1,"type":"text_delta","event":{"delta":"First part. "}}`+"\n\n"); err != nil {
						t.Errorf("write duplex: %v", err)
						return
					}
					hijackClose(w)
				default:
					w.Header().Set("Content-Type", "text/event-stream")
					if _, err := fmt.Fprint(w, line(partialMsg)); err != nil {
						t.Errorf("write send: %v", err)
						return
					}
					hijackClose(w)
				}
			}))
			defer server.Close()

			client := assistant.NewMultiAgentClient(&assistant.Client{BaseURL: server.URL, HTTPClient: server.Client()})
			e := New(client, test.config)
			defer e.Close()

			events := drain(t, e, TurnInput{Message: "hi"})
			end := events[len(events)-1]
			if end.Kind != test.wantKind || subscriptions.Load() != test.wantSubs {
				t.Fatalf("terminal event = %+v after %d subscriptions, want %v after %d", end, subscriptions.Load(), test.wantKind, test.wantSubs)
			}
			if test.wantKind == EventDone {
				var answers []string
				for _, b := range e.State().Blocks {
					if b.Role == assistant.RoleAssistant && b.Markdown != nil {
						answers = append(answers, b.Markdown.Content)
					}
				}
				if want := []string{test.wantReply}; fmt.Sprint(answers) != fmt.Sprint(want) {
					t.Fatalf("answers = %q, want %q", answers, want)
				}
				if c := e.State().Connection(); c.Lost.IsZero() || c.Restored.IsZero() {
					t.Fatalf("connection = %+v, want Lost and Restored recorded", c)
				}
			} else if c := e.State().Connection(); c != (Connection{}) {
				t.Fatalf("connection = %+v, want zero on non-reconnecting duplex stream", c)
			}
		})
	}
}

// A replay that renames the turn's blocks keeps a background task's update
// after the block it followed, not after every later turn.
func TestReplayKeepsTaskPlaces(t *testing.T) {
	text := func(id, s string) assistant.Message { return assistant.AssistantMessage(id, assistant.TextContent(s)) }
	e := New(nil, Config{})
	t.Cleanup(e.Close)
	e.do(func() {
		e.transcript.AppendUser("prompt", nil)
		e.transcript.AppendMessage(text("live-1", "First part. "))
		update := newTask("t1")
		update.transcript.AppendMessage(text("u1", "Task update."))
		e.tasks = []*task{update}
		update.place(lastBlockID(e.transcript), e.tasks)
		(&turn{e: e}).replay([]assistant.Message{text("saved-1", "First part. Second part.")})
		e.transcript.AppendUser("next", nil)
	})
	state := e.State()
	var got []string
	for _, b := range BlocksWithTasks(state.Blocks, state.Tasks) {
		got = append(got, blockText(b))
	}
	if want := []string{"prompt", "First part. Second part.", "Task update.", "next"}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("blocks = %q, want %q", got, want)
	}
}

// A later replay in the same turn remaps every earlier outage's anchor too,
// and an unrecovered later outage leaves earlier recoveries intact.
func TestReplayKeepsEarlierOutageAnchors(t *testing.T) {
	text := func(id, s string) assistant.Message { return assistant.AssistantMessage(id, assistant.TextContent(s)) }
	e := New(nil, Config{})
	t.Cleanup(e.Close)
	t1 := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	t2 := t1.Add(time.Minute)
	t3 := t2.Add(time.Minute)
	e.do(func() {
		e.transcript.AppendUser("prompt", nil)
		e.transcript.AppendMessage(text("live-1", "First part."))
		e.outages = append(e.outages, Connection{Lost: t1, After: lastBlockID(e.transcript)})
		(&turn{e: e}).replay([]assistant.Message{text("replay1-1", "First part.")})

		e.transcript.AppendMessage(text("live-2", "Second part."))
		e.outages = append(e.outages, Connection{Lost: t2, After: lastBlockID(e.transcript)})
		(&turn{e: e}).replay([]assistant.Message{
			text("replay2-1", "First part."),
			text("replay2-2", "Second part."),
			text("replay2-3", "Third part."),
		})

		// An unrecovered third outage ends with the turn without dropping the two recoveries.
		e.outages = append(e.outages, Connection{Lost: t3, After: lastBlockID(e.transcript)})
		(&turn{e: e, parent: context.Background()}).conclude(errors.New("drop"))
	})
	state := e.State()
	if len(state.Outages) != 2 {
		t.Fatalf("outages = %+v, want 2 recovered outages", state.Outages)
	}
	wantFirst := BlockID{Scope: ScopeMessage, Key: "replay2-1", Kind: assistant.KindText}
	wantSecond := BlockID{Scope: ScopeMessage, Key: "replay2-2", Kind: assistant.KindText}
	if state.Outages[0].After != wantFirst || state.Outages[0].Restored.IsZero() {
		t.Errorf("first outage = %+v, want restored after %s", state.Outages[0], wantFirst)
	}
	if state.Outages[1].After != wantSecond || state.Outages[1].Restored.IsZero() {
		t.Errorf("second outage = %+v, want restored after %s", state.Outages[1], wantSecond)
	}
}

// blockText is what a text or tool block shows.
func blockText(b Block) string {
	switch {
	case b.Tool != nil:
		return b.Tool.Name + ":" + b.Tool.Output
	case b.Markdown != nil:
		return b.Markdown.Content
	}
	return ""
}

// A replay replaces the turn's blocks after its prompt, however its ids
// differ from the live ones, and leaves earlier turns alone.
func TestReplaceTurn(t *testing.T) {
	text := func(id, s string) assistant.Message { return assistant.AssistantMessage(id, assistant.TextContent(s)) }
	call := func(status string) []assistant.Message {
		c := assistant.ToolCallContent("c1", "read_file", "{}")
		c.Type = assistant.ContentClientToolCall
		r := assistant.Content{Type: assistant.ContentClientToolResponse, Tool: &assistant.ToolPayload{
			ToolCallID: "c1", Status: status, Metadata: &assistant.ToolMetadata{Name: "read_file", Output: "from the server"},
		}}
		return []assistant.Message{assistant.AssistantMessage("c1", c), {Role: "user", MessageID: "r1", Content: r}}
	}
	for _, test := range []struct {
		name   string
		live   []assistant.Message
		local  bool // this run resolved c1 locally
		replay []assistant.Message
		want   []string
		anchor string // the block the turn's last live block maps to
	}{
		{
			name:   "renamed answer",
			live:   []assistant.Message{text("live-1", "First part. ")},
			replay: []assistant.Message{text("saved-1", "First part. Second part.")},
			want:   []string{"earlier", "earlier answer", "prompt", "First part. Second part."},
			anchor: "First part. Second part.",
		},
		{
			name:   "nothing replayed yet",
			live:   []assistant.Message{text("live-1", "First part. ")},
			want:   []string{"earlier", "earlier answer", "prompt"},
			anchor: "prompt",
		},
		{
			name:   "locally resolved call",
			live:   call("running")[:1],
			local:  true,
			replay: append(call("success"), text("m2", "done")),
			want:   []string{"earlier", "earlier answer", "prompt", "read_file:from this run", "done"},
			anchor: "read_file:from this run",
		},
		{
			name:   "server result under a local call's id",
			live:   call("running")[:1],
			local:  true,
			replay: []assistant.Message{assistant.AssistantMessage("s1", assistant.ToolResultContent("c1", "startBackgroundTask", assistant.ToolStatusSuccess, "started"))},
			want:   []string{"earlier", "earlier answer", "prompt", "startBackgroundTask:started"},
			anchor: "startBackgroundTask:started",
		},
		{
			name:   "lagging replay without response preserves local result",
			live:   call("running")[:1],
			local:  true,
			replay: call("running")[:1],
			want:   []string{"earlier", "earlier answer", "prompt", "read_file:from this run"},
			anchor: "read_file:from this run",
		},
		{
			name:   "reissued pending client call under a local call's id",
			live:   call("running")[:1],
			local:  true,
			replay: append(call("success"), clientCallMsg("c1", "mcp_tool_error", `{}`)),
			want:   []string{"earlier", "earlier answer", "prompt", "mcp_tool_error:"},
			anchor: "mcp_tool_error:",
		},
		{
			name:   "reissued client call answered locally before lagging replay",
			live:   append(call("success"), clientCallMsg("c1", "mcp_tool_error", `{}`)),
			local:  true,
			replay: append(call("success"), clientCallMsg("c1", "mcp_tool_error", `{}`)),
			want:   []string{"earlier", "earlier answer", "prompt", "mcp_tool_error:from this run"},
			anchor: "mcp_tool_error:from this run",
		},
		{
			name: "interrupted streamed tool input clears preview",
			live: []assistant.Message{
				assistant.AssistantMessage("start-1", assistant.Content{
					Type: assistant.ContentToolCallStarted,
					Tool: &assistant.ToolPayload{ToolCallID: "c1", ToolName: "write_file", IsClientSide: true, HasClientSide: true},
				}),
				assistant.AssistantMessage("delta-1", assistant.Content{
					Type: assistant.ContentToolCallInputDelta,
					Tool: &assistant.ToolPayload{ToolCallID: "c1", PartialJSON: `{"path":"a.go"`},
				}),
			},
			replay: []assistant.Message{text("saved-1", "recovered")},
			want:   []string{"earlier", "earlier answer", "prompt", "recovered"},
			anchor: "recovered",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			tr := NewTranscript()
			tr.AppendUser("earlier", nil)
			tr.AppendMessage(text("e1", "earlier answer"))
			tr.run = 7
			tr.AppendUser("prompt", nil)
			for _, msg := range test.live {
				tr.AppendMessage(msg)
			}
			if test.local {
				tr.MarkToolExecuted("c1", ToolResult{Output: "from this run"})
			}
			before := map[BlockID]int{}
			for _, b := range tr.Blocks() {
				before[b.ID] = b.Rev
			}
			anchor := tr.Blocks()[len(tr.Blocks())-1].ID
			moved := tr.replaceTurn(func() {
				for _, msg := range test.replay {
					tr.AppendMessage(msg)
				}
			})
			if len(tr.inputPreviews) != 0 {
				t.Fatalf("inputPreviews = %v, want empty after replaceTurn", tr.inputPreviews)
			}
			var got []string
			for i, b := range tr.Blocks() {
				got = append(got, blockText(b))
				if rev, ok := before[b.ID]; ok && i > 2 && b.Rev <= rev && b.Tool == nil {
					t.Errorf("block %s kept revision %d, want a newer one", b.ID, b.Rev)
				}
			}
			if fmt.Sprint(got) != fmt.Sprint(test.want) {
				t.Fatalf("blocks = %q, want %q", got, test.want)
			}
			after := anchor
			if id, ok := moved[anchor]; ok {
				after = id
			}
			if i, ok := tr.index[after]; !ok || blockText(tr.Blocks()[i]) != test.anchor {
				t.Fatalf("anchor = %s, want the block %q", after, test.anchor)
			}
			for id, i := range tr.index {
				if tr.Blocks()[i].ID != id {
					t.Fatalf("index maps %s to %s", id, tr.Blocks()[i].ID)
				}
			}
		})
	}
}
