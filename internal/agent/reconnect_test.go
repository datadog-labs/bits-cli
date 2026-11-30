package agent

import (
	"errors"
	"fmt"
	"net"
	"net/http"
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
	} {
		t.Run(test.name, func(t *testing.T) {
			delay, retry := reconnectDelay(test.err, test.failures, test.replayed, test.refreshes)
			if retry != test.wantRetry || retry && delay != test.wantDelay {
				t.Fatalf("reconnectDelay = %s, %v; want %s, %v", delay, retry, test.wantDelay, test.wantRetry)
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
