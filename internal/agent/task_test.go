package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/auth"
	"github.com/datadog-labs/bits-cli/internal/tools/spec"
)

const testTaskID = "assistant-task.1"

// taskBackend serves conversations and task streams: attachment i replays
// attachments[i] then ends with errs[i], if set; past the last attachment,
// Subscribe streams live until cancelled.
type taskBackend struct {
	historyBackend
	attachments [][]assistant.Message
	errs        []error
	live        chan assistant.Message
	// liveByTask streams a task's live messages apart, when it lists the task.
	liveByTask map[string]chan assistant.Message
	refreshes  bool

	mu    sync.Mutex
	calls []string    // "conversation/task" per attachment
	at    []time.Time // when each attachment started
}

func (b *taskBackend) RefreshesCredentials() bool { return b.refreshes }

func (b *taskBackend) Subscribe(ctx context.Context, conversation string, opts assistant.SubscribeOptions, fn func(assistant.Message) error) error {
	b.mu.Lock()
	n := len(b.calls)
	b.calls = append(b.calls, conversation+"/"+opts.TaskID)
	b.at = append(b.at, time.Now())
	live := b.live
	if ch, ok := b.liveByTask[opts.TaskID]; ok {
		live = ch
	}
	b.mu.Unlock()
	for n >= len(b.attachments) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case msg := <-live:
			if err := fn(msg); err != nil {
				return err
			}
		}
	}
	for _, msg := range b.attachments[n] {
		if err := fn(msg); err != nil {
			return err
		}
	}
	if n < len(b.errs) {
		return b.errs[n]
	}
	return nil
}

func (b *taskBackend) attached() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.calls)
}

// newTaskEngine returns an engine whose first turn starts testTaskID, and a
// subscription to its events.
func newTaskEngine(t *testing.T, backend *taskBackend) (*Engine, <-chan Event) {
	backend.rounds = [][]assistant.Message{startTaskMsgs("call-1", testTaskID)}
	e := New(backend, Config{})
	t.Cleanup(e.Close)
	events, unsubscribe := e.Subscribe()
	t.Cleanup(unsubscribe)
	return e, events
}

func startTaskMsgs(callID, taskID string) []assistant.Message {
	return []assistant.Message{
		serverCallMsg(callID, spec.StartBackgroundTask, `{"task":{"agent_id":"investigation","task_name":"Why 500s"}}`),
		assistant.AssistantMessage(callID+"-result", assistant.ToolResultContent(callID, spec.StartBackgroundTask,
			assistant.ToolStatusSuccess, fmt.Sprintf(`{"task_id":%q,"start_result":{}}`, taskID))),
	}
}

// gatedStartTaskMsgs starts taskID as the server does after an approval: the
// approval_request gate and its answer share the start call's id.
func gatedStartTaskMsgs(callID, taskID string) []assistant.Message {
	start := startTaskMsgs(callID, taskID)
	gate := clientCallMsg(callID, spec.ApprovalRequest, `{"tool_name":"startBackgroundTask"}`)
	gate.MessageID = callID + "-gate"
	answer := assistant.AssistantMessage(callID+"-answer", assistant.Content{
		Type: assistant.ContentClientToolResponse,
		Tool: &assistant.ToolPayload{
			ToolCallID: callID,
			Status:     string(assistant.ToolStatusSuccess),
			Metadata:   &assistant.ToolMetadata{Name: spec.ApprovalRequest},
		},
	})
	result := start[1]
	result.Content.Tool.Metadata.Input = start[0].Content.Tool.Metadata.Input
	return []assistant.Message{start[0], gate, answer, result}
}

// taskUpdateMsg is an update of taskID, which updateMsg's are of testTaskID.
func taskUpdateMsg(taskID, messageID, kind, content string) assistant.Message {
	msg := updateMsg(messageID, kind, content)
	msg.Content.Progress.TaskID, msg.BackgroundTaskID = taskID, &taskID
	return msg
}

func updateMsg(messageID, kind, content string) assistant.Message {
	msg := assistant.AssistantMessage(messageID, assistant.Content{
		Type:     assistant.ContentBackgroundTaskUpdate,
		Progress: &assistant.ProgressPayload{TaskID: testTaskID, EventType: kind, Content: content},
	})
	id := testTaskID
	msg.BackgroundTaskID = &id
	return msg
}

var (
	replayComplete = assistant.AssistantMessage(assistant.ContentReplayComplete,
		assistant.Content{Type: assistant.ContentReplayComplete})
	taskEnded = assistant.AssistantMessage("marker", assistant.Content{
		Type: assistant.ContentTurnStatus, TurnStatus: &assistant.TurnStatusPayload{Status: "ended"},
	})
)

// waitTasks reads states until their tasks satisfy done, and returns them.
func waitTasks(t *testing.T, events <-chan Event, done func([]Task) bool) []Task {
	t.Helper()
	for ev := range events {
		if ev.Kind == EventState && done(ev.State.Tasks) {
			return ev.State.Tasks
		}
	}
	t.Fatal("subscription ended before the tasks settled")
	return nil
}

func taskEnds(tasks []Task) bool { return len(tasks) == 1 && tasks[0].Status != TaskRunning }

func progressTexts(blocks []Block) []string {
	var texts []string
	for _, b := range blocks {
		if b.Progress != nil {
			texts = append(texts, b.Progress.Content)
		}
	}
	return texts
}

func TestTurnStartedTaskIsObservedUntilItsFinalUpdateAndEnd(t *testing.T) {
	backend := &taskBackend{attachments: [][]assistant.Message{{
		updateMsg("u1", "progress", "looking"), replayComplete, updateMsg("u2", "final", "found it"), taskEnded,
	}}}
	e, events := newTaskEngine(t, backend)

	before := time.Now()
	collect(turnEvents(e, context.Background(), TurnInput{Message: "investigate"}))
	task := waitTasks(t, events, taskEnds)[0]

	if task.ID != testTaskID || task.Name != "Why 500s" || task.AgentID != "investigation" {
		t.Errorf("task identity = %+v", task)
	}
	// Live messages carry no time: the task started when its call was seen.
	if task.StartedAt.Before(before) || task.StartedAt.After(time.Now()) {
		t.Errorf("task started at %v, want when its call succeeded", task.StartedAt)
	}
	if task.Status != TaskDone || task.Err != nil {
		t.Errorf("task = %+v, want done", task)
	}
	if got := progressTexts(task.Blocks); !slices.Equal(got, []string{"looking", "found it"}) {
		t.Errorf("task updates = %q", got)
	}
	if got := backend.attached(); !slices.Equal(got, []string{e.State().ConversationID + "/" + testTaskID}) {
		t.Errorf("attachments = %q", got)
	}
	if blocks := e.State().Blocks; slices.ContainsFunc(blocks, func(b Block) bool { return b.Progress != nil }) {
		t.Error("task updates leaked into the conversation transcript")
	}
}

// An update follows the conversation block that was newest when it arrived,
// as the server appended it: after a later turn, before the next one.
func TestTaskUpdateFollowsTheConversationBlockItArrivedAfter(t *testing.T) {
	backend := &taskBackend{live: make(chan assistant.Message)}
	e, events := newTaskEngine(t, backend)
	backend.rounds = append(backend.rounds, []assistant.Message{textMsg("a2", "still running")}, []assistant.Message{textMsg("a3", "found it")})

	collect(turnEvents(e, context.Background(), TurnInput{Message: "investigate"}))
	backend.live <- replayComplete
	collect(turnEvents(e, context.Background(), TurnInput{Message: "are you there?"}))
	backend.live <- updateMsg("u1", "progress", "looking")
	waitTasks(t, events, func(tasks []Task) bool { return len(tasks) == 1 && len(tasks[0].Blocks) == 1 })
	collect(turnEvents(e, context.Background(), TurnInput{Message: "and now?"}))

	state := e.State()
	got := texts(BlocksWithTasks(state.Blocks, state.Tasks))
	if want := []string{"investigate", "call-1", "are you there?", "still running", "looking", "and now?", "found it"}; !slices.Equal(got, want) {
		t.Errorf("blocks = %q, want %q", got, want)
	}
}

// texts names blocks by their text, or a tool call by its id.
func texts(blocks []Block) []string {
	var out []string
	for _, b := range blocks {
		switch {
		case b.Markdown != nil:
			out = append(out, b.Markdown.Content)
		case b.Progress != nil:
			out = append(out, b.Progress.Content)
		case b.Tool != nil:
			out = append(out, b.ToolCallID())
		}
	}
	return out
}

// Each complete replay replaces what was shown, even when its message ids
// differ; an end marker without a final update is an idle close, and a failed
// attachment is retried. A finished task's stream ends before its replay
// completes, and that replay is shown too.
func TestTaskReconnectsAndShowsEachCompleteReplay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend := &taskBackend{attachments: [][]assistant.Message{
			{updateMsg("u1", "progress", "one"), replayComplete, updateMsg("u2", "progress", "two"), taskEnded},
			{updateMsg("u1", "progress", "one"), updateMsg("u2-part", "progress", "two")},
			{updateMsg("u1", "progress", "one"), updateMsg("u2-part", "progress", "two"), updateMsg("u3", "final", "three"), taskEnded},
		}, errs: []error{nil, errors.New("connection reset")}}
		e, events := newTaskEngine(t, backend)

		collect(turnEvents(e, context.Background(), TurnInput{Message: "investigate"}))
		retrying := waitTasks(t, events, func(tasks []Task) bool { return len(tasks) == 1 && tasks[0].Err != nil })[0]
		// The failed attachment never completed its replay: the first one stays shown.
		if got := progressTexts(retrying.Blocks); retrying.Status != TaskRunning || !slices.Equal(got, []string{"one", "two"}) {
			t.Errorf("retrying task = %v with updates %q", retrying.Status, got)
		}
		task := waitTasks(t, events, taskEnds)[0]
		if task.Status != TaskDone || task.Err != nil || len(backend.attached()) != 3 {
			t.Errorf("task = %+v after %d attachments, want done after 3", task, len(backend.attached()))
		}
		if got := progressTexts(task.Blocks); !slices.Equal(got, []string{"one", "two", "three"}) {
			t.Errorf("task updates = %q, want the last replay only", got)
		}
	})
}

// A replay's blocks are newer than those it replaces, even where a message
// keeps its id: a consumer caching blocks by id and revision must not keep
// showing what the replay completed.
func TestTaskReplayRevisesTheBlocksItReplaces(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		answer := func(text string) assistant.Message {
			msg := textMsg("m1", text)
			id := testTaskID
			msg.BackgroundTaskID = &id
			return msg
		}
		backend := &taskBackend{attachments: [][]assistant.Message{
			{replayComplete, answer("partial "), answer("more "), taskEnded},
			{answer("partial more answer"), updateMsg("u1", "final", "done"), taskEnded},
		}}
		e, events := newTaskEngine(t, backend)

		collect(turnEvents(e, context.Background(), TurnInput{Message: "investigate"}))
		rev := func(tasks []Task, text string) (int, bool) {
			for _, task := range tasks {
				for _, b := range task.Blocks {
					if b.Markdown != nil && b.Markdown.Content == text {
						return b.Rev, true
					}
				}
			}
			return 0, false
		}
		var partial int
		waitTasks(t, events, func(tasks []Task) bool {
			var ok bool
			partial, ok = rev(tasks, "partial more ")
			return ok
		})
		final, ok := rev(waitTasks(t, events, taskEnds), "partial more answer")
		if !ok || final <= partial {
			t.Fatalf("replayed answer revision = %d (found %v), want above the live one's %d", final, ok, partial)
		}
	})
}

// A stream that fails right after going live backs off like any failure.
func TestTaskBacksOffAStreamThatFailsOnceLive(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reset := errors.New("connection reset")
		backend := &taskBackend{
			attachments: [][]assistant.Message{{replayComplete}, {replayComplete}, {replayComplete}, {replayComplete}},
			errs:        []error{reset, reset, reset, reset},
		}
		e, _ := newTaskEngine(t, backend)

		collect(turnEvents(e, context.Background(), TurnInput{Message: "investigate"}))
		for len(backend.attached()) < 5 {
			time.Sleep(time.Second)
		}
		backend.mu.Lock()
		defer backend.mu.Unlock()
		var gaps []time.Duration
		for i := 1; i < len(backend.at); i++ {
			gaps = append(gaps, backend.at[i].Sub(backend.at[i-1]))
		}
		if want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second}; !slices.Equal(gaps, want) {
			t.Errorf("reconnection gaps = %v, want %v", gaps, want)
		}
	})
}

func TestTaskObservationRetryPolicy(t *testing.T) {
	doneAttachment := []assistant.Message{updateMsg("u1", "final", "done"), taskEnded}
	for _, tt := range []struct {
		name        string
		err         error
		refreshes   bool
		wantStatus  TaskStatus
		wantRetries int
		wantGap     time.Duration
	}{
		{name: "not found", err: &assistant.APIError{StatusCode: http.StatusNotFound}, wantStatus: TaskFailed},
		{name: "bad request", err: &assistant.APIError{StatusCode: http.StatusBadRequest}, wantStatus: TaskFailed},
		{name: "forbidden", err: &assistant.APIError{StatusCode: http.StatusForbidden}, wantStatus: TaskFailed},
		{name: "rejected API keys", err: &assistant.APIError{StatusCode: http.StatusUnauthorized}, wantStatus: TaskFailed},
		{name: "reauth required", err: fmt.Errorf("refresh: %w", auth.ErrReauthRequired), refreshes: true, wantStatus: TaskFailed},
		{name: "session replaced", err: fmt.Errorf("refresh: %w", auth.ErrSessionReplaced), refreshes: true, wantStatus: TaskFailed},
		{name: "stream rejected", err: fmt.Errorf("%w: missing header", assistant.ErrStreamRejected), wantStatus: TaskFailed},
		{
			name:        "refreshable unauthorized retries",
			err:         &assistant.APIError{StatusCode: http.StatusUnauthorized},
			refreshes:   true,
			wantStatus:  TaskDone,
			wantRetries: 1,
			wantGap:     time.Second,
		},
		{
			name:        "honors Retry-After",
			err:         &assistant.APIError{StatusCode: http.StatusTooManyRequests, RetryAfter: 15 * time.Second},
			wantStatus:  TaskDone,
			wantRetries: 1,
			wantGap:     15 * time.Second,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				backend := &taskBackend{
					attachments: [][]assistant.Message{{}, doneAttachment},
					errs:        []error{tt.err},
					refreshes:   tt.refreshes,
				}
				e, events := newTaskEngine(t, backend)

				collect(turnEvents(e, context.Background(), TurnInput{Message: "investigate"}))
				task := waitTasks(t, events, taskEnds)[0]
				if task.Status != tt.wantStatus {
					t.Fatalf("status = %v, want %v (err = %v)", task.Status, tt.wantStatus, task.Err)
				}
				if tt.wantStatus == TaskFailed && !errors.Is(task.Err, tt.err) {
					t.Fatalf("err = %v, want %v", task.Err, tt.err)
				}
				if got := len(backend.attached()); got != tt.wantRetries+1 {
					t.Fatalf("attachments = %d, want %d", got, tt.wantRetries+1)
				}
				if tt.wantGap > 0 {
					backend.mu.Lock()
					gap := backend.at[1].Sub(backend.at[0])
					backend.mu.Unlock()
					if gap != tt.wantGap {
						t.Fatalf("retry gap = %s, want %s", gap, tt.wantGap)
					}
				}
			})
		})
	}
}

func TestNewConversationStopsTaskObservers(t *testing.T) {
	backend := &taskBackend{} // attachments never end on their own
	e, events := newTaskEngine(t, backend)

	collect(turnEvents(e, context.Background(), TurnInput{Message: "investigate"}))
	waitTasks(t, events, func(tasks []Task) bool { return len(tasks) == 1 })
	if err := e.NewConversation(); err != nil {
		t.Fatal(err)
	}
	waitTasks(t, events, func(tasks []Task) bool { return len(tasks) == 0 })
	// Close waits for every worker: a stray observer would hang it.
	e.Close()
}

func TestRestoreFoldsTaskMessagesApartAndObservesUnfinishedTasks(t *testing.T) {
	const doneID = "assistant-task.0"
	doneUpdate := updateMsg("d1", "final", "old result")
	doneUpdate.Content.Progress.TaskID, doneUpdate.BackgroundTaskID = doneID, nil
	started := time.UnixMilli(1_794_821_702_250)
	approved := gatedStartTaskMsgs("call-1", testTaskID)
	approved[0].CreatedAt = started.UnixMilli()
	history := slices.Concat(
		startTaskMsgs("call-0", doneID), []assistant.Message{doneUpdate},
		approved, []assistant.Message{textMsg("a1", "meanwhile"), updateMsg("u1", "progress", "persisted")},
	)
	backend := &taskBackend{attachments: [][]assistant.Message{{
		updateMsg("u1", "progress", "persisted"), replayComplete, updateMsg("u2", "final", "new result"), taskEnded,
	}}}
	backend.resp = &assistant.ConversationHistoryResponse{}
	backend.resp.Data.Type = "conversation-history-response"
	backend.resp.Data.Attributes.Messages = history
	e := New(backend, Config{ConversationID: testConversationID})
	defer e.Close()
	events, unsubscribe := e.Subscribe()
	defer unsubscribe()

	collect(restoreEvents(e, context.Background()))
	if n := len(e.State().Tasks); n != 2 {
		t.Fatalf("restored %d tasks, want 2", n)
	}
	tasks := waitTasks(t, events, func(tasks []Task) bool { return len(tasks) == 2 && tasks[1].Status == TaskDone })

	if tasks[0].ID != doneID || tasks[0].Status != TaskDone {
		t.Errorf("finished task = %+v, want done", tasks[0])
	}
	if got := progressTexts(tasks[0].Blocks); !slices.Equal(got, []string{"old result"}) {
		t.Errorf("finished task updates = %q", got)
	}
	if tasks[1].Name != "Why 500s" || tasks[1].AgentID != "investigation" ||
		!tasks[1].StartedAt.Equal(started) {
		t.Errorf("approved task = %+v, want started by call-1", tasks[1])
	}
	// History places persisted updates; the live one follows the newest block.
	got := texts(BlocksWithTasks(e.State().Blocks, tasks))
	if want := []string{"call-0", "old result", "call-1", "meanwhile", "persisted", "new result"}; !slices.Equal(got, want) {
		t.Errorf("blocks = %q, want %q", got, want)
	}
	if got := backend.attached(); !slices.Equal(got, []string{e.State().ConversationID + "/" + testTaskID}) {
		t.Errorf("attachments = %q, want only the unfinished task", got)
	}
	if blocks := e.State().Blocks; slices.ContainsFunc(blocks, func(b Block) bool { return b.Progress != nil }) {
		t.Errorf("conversation transcript = %+v, want no task update", blocks)
	}
}

// Tasks that run at once show their updates as they arrived, even where they
// follow the same conversation block: the later-started task can finish
// first.
func TestTaskUpdatesFollowingOneBlockShowInArrivalOrder(t *testing.T) {
	history := slices.Concat(
		startTaskMsgs("call-a", "task-a"), startTaskMsgs("call-b", "task-b"),
		[]assistant.Message{
			textMsg("t1", "both running"),
			taskUpdateMsg("task-a", "a1", "progress", "A looking"),
			taskUpdateMsg("task-b", "b1", "final", "B done"),
			taskUpdateMsg("task-a", "a2", "final", "A done"),
		},
	)
	backend := &historyBackend{resp: &assistant.ConversationHistoryResponse{}}
	backend.resp.Data.Type = "conversation-history-response"
	backend.resp.Data.Attributes.Messages = history
	e := New(backend, Config{ConversationID: testConversationID})
	defer e.Close()
	collect(restoreEvents(e, context.Background()))

	state := e.State()
	got := texts(BlocksWithTasks(state.Blocks, state.Tasks))
	if want := []string{"call-a", "call-b", "both running", "A looking", "B done", "A done"}; !slices.Equal(got, want) {
		t.Errorf("blocks = %q, want %q", got, want)
	}
}

// Live updates follow the same order: the later-started task's final update
// arrives first and shows first.
func TestLiveTaskUpdatesFollowingOneBlockShowInArrivalOrder(t *testing.T) {
	a, b := make(chan assistant.Message), make(chan assistant.Message)
	backend := &taskBackend{liveByTask: map[string]chan assistant.Message{"task-a": a, "task-b": b}}
	backend.rounds = [][]assistant.Message{startTaskMsgs("call-a", "task-a"), startTaskMsgs("call-b", "task-b")}
	e := New(backend, Config{})
	defer e.Close()
	events, unsubscribe := e.Subscribe()
	defer unsubscribe()

	collect(turnEvents(e, context.Background(), TurnInput{Message: "start A"}))
	collect(turnEvents(e, context.Background(), TurnInput{Message: "start B"}))
	a <- replayComplete
	b <- replayComplete
	b <- taskUpdateMsg("task-b", "b1", "final", "B done")
	waitTasks(t, events, func(tasks []Task) bool { return len(tasks) == 2 && len(tasks[1].Blocks) == 1 })
	a <- taskUpdateMsg("task-a", "a1", "final", "A done")
	waitTasks(t, events, func(tasks []Task) bool { return len(tasks) == 2 && len(tasks[0].Blocks) == 1 })

	state := e.State()
	got := texts(BlocksWithTasks(state.Blocks, state.Tasks))
	if want := []string{"start A", "call-a", "start B", "call-b", "B done", "A done"}; !slices.Equal(got, want) {
		t.Errorf("blocks = %q, want %q", got, want)
	}
}
