package agent

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tools/spec"
)

type watchBackend struct {
	scriptBackend
	forked       *assistant.ForkedFrom
	history      []assistant.Message
	replays      [][]assistant.Message
	errs         []error
	liveErrs     []error
	gate         <-chan struct{}
	liveCh       <-chan assistant.Message
	eofStep      int
	refreshes    bool
	rejectErr    error
	onSend       func(context.Context, any, assistant.SendOptions) (string, error)
	subs, active atomic.Int32
	mu           sync.Mutex
	watched      []string
	times        []time.Time
}

func (b *watchBackend) ConversationHistory(context.Context, assistant.ConversationHistoryInput) (*assistant.ConversationHistoryResponse, error) {
	var r assistant.ConversationHistoryResponse
	r.Data.Type, r.Data.Attributes.ForkedFrom, r.Data.Attributes.Messages = "conversation-history-response", b.forked, b.history
	return &r, nil
}

func (b *watchBackend) Subscribe(ctx context.Context, id string, _ assistant.SubscribeOptions, fn func(assistant.Message) error) error {
	b.active.Add(1)
	defer b.active.Add(-1)
	step := int(b.subs.Add(1))
	b.mu.Lock()
	b.watched, b.times = append(b.watched, id), append(b.times, time.Now())
	b.mu.Unlock()
	if step <= len(b.errs) && b.errs[step-1] != nil {
		return b.errs[step-1]
	}
	for _, m := range b.replays[min(step-1, len(b.replays)-1)] {
		if err := fn(m); err != nil {
			return err
		}
	}
	if step == 1 && b.gate != nil {
		select {
		case <-b.gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := fn(assistant.AssistantMessage(assistant.ContentReplayComplete, assistant.Content{Type: assistant.ContentReplayComplete})); err != nil || step == b.eofStep {
		return err
	}
	if step <= len(b.liveErrs) && b.liveErrs[step-1] != nil {
		return b.liveErrs[step-1]
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case m := <-b.liveCh:
			if err := fn(m); err != nil {
				return err
			}
		}
	}
}

func (b *watchBackend) Send(ctx context.Context, msg any, o assistant.SendOptions, fn func(assistant.AssistantResponse) error) (string, error) {
	if b.onSend != nil {
		return b.onSend(ctx, msg, o)
	}
	if b.rejectErr != nil {
		return o.ConversationID, b.rejectErr
	}
	return b.scriptBackend.Send(ctx, msg, o, fn)
}

func (b *watchBackend) RefreshesCredentials() bool { return b.refreshes }

type duplexWatchBackend struct{ *watchBackend }

func (*duplexWatchBackend) Stream(context.Context, string, assistant.SendOptions, func(assistant.AssistantResponse) error) error {
	return nil
}

func (*duplexWatchBackend) SubmitToolResults(context.Context, []assistant.ClientToolResponse) error {
	return nil
}

func syncRun(t *testing.T, name string, fn func(*testing.T)) {
	t.Helper()
	t.Run(name, func(t *testing.T) { synctest.Test(t, fn) })
}

func wUser(id, s string) assistant.Message {
	return assistant.Message{Role: "user", MessageID: id, Content: assistant.TextContent(s)}
}

func wStatus(id, s string) assistant.Message {
	return assistant.AssistantMessage(id, assistant.Content{Type: assistant.ContentTurnStatus, TurnStatus: &assistant.TurnStatusPayload{Status: s}})
}

func wResp(msgID, callID, name, out string) assistant.Message {
	c := assistant.ToolResultContent(callID, name, assistant.ToolStatusSuccess, out)
	c.Type, c.Tool.IsClientSide = assistant.ContentClientToolResponse, true
	return assistant.Message{Role: "user", MessageID: msgID, Content: c}
}

func wBlock(e *Engine, key string) Block {
	blocks := e.State().Blocks
	if i := slices.IndexFunc(blocks, func(b Block) bool { return b.ID.Key == key }); i >= 0 {
		return blocks[i]
	}
	return Block{}
}

func wEngine(t *testing.T, b Backend, cfg Config) *Engine {
	t.Helper()
	e := New(b, cfg)
	t.Cleanup(e.Close)
	return e
}

func mustTools(t *testing.T, tools ...Tool) *ToolSet {
	t.Helper()
	set, err := NewToolSet(tools...)
	if err != nil {
		t.Fatal(err)
	}
	return set
}

func mustInstall(t *testing.T, e *Engine, id string, readOnly, settle bool) {
	t.Helper()
	conv, err := e.LoadConversation(t.Context(), id)
	if err == nil {
		conv.readOnly = readOnly
		err = e.InstallConversation(t.Context(), conv)
	}
	if err != nil {
		t.Fatal(err)
	}
	if settle {
		e.SettleRestoredTools(nil)
	}
}

const watchConvA, watchConvB = "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"

func TestWatchFollowsRemoteTurn(t *testing.T) {
	for name, marker := range map[string]assistant.Message{
		"ended":     wStatus("ts-end", "ended"),
		"user_stop": assistant.AssistantMessage("stop-1", assistant.Content{Type: assistant.ContentUserStop}),
	} {
		syncRun(t, name, func(t *testing.T) {
			gate, liveCh, qCall := make(chan struct{}), make(chan assistant.Message, 8), clientCallMsg("q-1", spec.AskUserQuestion, `{}`)
			endReplay := []assistant.Message{wUser("u1", "hi"), textMsg("a1", "ok"), wUser("u2", "remote"), clientCallMsg("tc-1", "read_file", `{}`), wResp("tr-1", "tc-1", "read_file", "out"), textMsg("a3", "tail"), qCall}
			b := &watchBackend{gate: gate, liveCh: liveCh, replays: [][]assistant.Message{{wUser("u1", "hi"), textMsg("a1", "ok"), wStatus("s0", "started"), qCall}, endReplay}}
			var ran atomic.Bool
			tools := mustTools(t, Tool{Definition: assistant.ClientTool{Name: "read_file"}, Handler: func(context.Context, ToolCall) (ToolResult, error) {
				ran.Store(true)
				return ToolResult{Output: "local"}, nil
			}}, Tool{Definition: assistant.ClientTool{Name: spec.AskUserQuestion}, Resumable: true, Handler: func(context.Context, ToolCall) (ToolResult, error) { return ToolResult{Output: "yes"}, nil }})
			e := wEngine(t, b, Config{Reconnect: true, ConversationID: watchConvA})
			drain(t, e, TurnInput{Message: "hi", Tools: tools})
			events, unsub := e.Subscribe()
			t.Cleanup(unsub)
			synctest.Wait()
			if len(events) != 0 {
				t.Fatalf("published %d events before replay_complete", len(events))
			}
			close(gate)
			synctest.Wait()
			if len(get(e, func() []assistant.Content { return e.continuation })) != 0 {
				t.Fatal("continuation populated while running")
			}
			taskMsg := textMsg("tm-1", "task")
			taskMsg.BackgroundTaskID = new("task-9")
			for _, m := range []assistant.Message{wUser("u2", "remote"), wStatus("ts-start", "started"), clientCallMsg("tc-1", "read_file", `{}`), taskMsg, wResp("tr-1", "tc-1", "read_file", "out"), textMsg("a3", "tail")} {
				liveCh <- m
			}
			synctest.Wait()
			u2, tc, tm, a3 := wBlock(e, "u2"), wBlock(e, "tc-1"), wBlock(e, "tm-1"), wBlock(e, "a3")
			if ran.Load() || len(e.State().PendingApprovals()) != 0 || !u2.Complete || tc.Tool == nil || tc.Tool.Status != ToolSuccess || tm.ID != (BlockID{}) || a3.ID == (BlockID{}) || a3.Complete {
				t.Fatalf("live fold: ran=%v u2=%v tc=%v tm=%v a3=%v", ran.Load(), u2.Complete, tc.Tool, tm.ID, a3.Complete)
			}
			liveCh <- marker
			synctest.Wait()
			if a3 := wBlock(e, "a3"); !a3.Complete || b.subs.Load() != 2 || ran.Load() || len(b.sent) != 1 || !reflect.DeepEqual(get(e, func() []assistant.Content { return e.continuation }), continuationFromHistory(endReplay)) {
				t.Fatalf("after end replay: a3=%v subs=%d ran=%v sends=%d", a3.Complete, b.subs.Load(), ran.Load(), len(b.sent))
			}
		})
	}
}

func TestWatchWaitsForLoadResolution(t *testing.T) {
	q, base := clientCallMsg("q-1", spec.AskUserQuestion, `{}`), []assistant.Message{wUser("u0", "prev"), textMsg("a0", "hi")}
	for _, tc := range []struct {
		name                       string
		restore, sendOnly, wantRes bool
		wantRuns                   int32
		hist, rep                  []assistant.Message
		replayKey                  string
	}{
		{"pending call, then resumed", true, false, true, 1, []assistant.Message{wUser("u0", "prev"), q}, []assistant.Message{wUser("u0", "prev"), q, wResp("tr-1", "q-1", spec.AskUserQuestion, "yes"), textMsg("a1", "done")}, "a1"},
		{"nothing pending", false, false, false, 0, base, append(slices.Clone(base), wUser("u1", "remote"), q), "q-1"},
		{"first send consumes load", false, true, false, 0, base, append(slices.Clone(base), wUser("u1", "remote"), textMsg("a1", "live")), "a1"},
	} {
		syncRun(t, tc.name, func(t *testing.T) {
			var ran atomic.Int32
			tools := mustTools(t, Tool{Definition: assistant.ClientTool{Name: spec.AskUserQuestion}, Resumable: true, Handler: func(context.Context, ToolCall) (ToolResult, error) { ran.Add(1); return ToolResult{Output: "yes"}, nil }})
			b := &watchBackend{history: tc.hist, replays: [][]assistant.Message{tc.rep}}
			e := wEngine(t, b, Config{Reconnect: true, ConversationID: watchConvA})
			if !tc.restore {
				mustInstall(t, e, watchConvA, false, false)
			} else if _, err := e.Restore(t.Context()); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if b.subs.Load() != 0 || wBlock(e, tc.replayKey).ID != (BlockID{}) {
				t.Fatalf("before resolution: subs=%d", b.subs.Load())
			}
			if tc.sendOnly {
				drain(t, e, TurnInput{Message: "go"})
			} else if e.SettleRestoredTools(tools) != tc.wantRes {
				t.Fatalf("SettleRestoredTools() != %v", tc.wantRes)
			} else if tc.wantRes {
				synctest.Wait()
				if _, err := e.ResumePendingTools(t.Context(), TurnInput{Tools: tools}); b.subs.Load() != 0 || err != nil {
					t.Fatalf("resume: subs=%d err=%v", b.subs.Load(), err)
				}
			}
			synctest.Wait()
			if b.subs.Load() != 1 || wBlock(e, tc.replayKey).ID == (BlockID{}) || ran.Load() != tc.wantRuns {
				t.Fatalf("after resolution: subs=%d ran=%d, want 1/%d", b.subs.Load(), ran.Load(), tc.wantRuns)
			}
		})
	}
}

func TestWatchPreservesStateAcrossReplay(t *testing.T) {
	syncRun(t, "fork tool and settled", func(t *testing.T) {
		type rich struct{ note string }
		hist := []assistant.Message{wUser("u0", "src"), textMsg("a0", "ans"), wUser("u1", "old"), clientCallMsg("tc-old", "read_file", `{}`)}
		mid := append(slices.Clone(hist), wUser("u2", "read"), clientCallMsg("tc-1", "read_file", `{}`), wResp("tr-1", "tc-1", "read_file", "body"), textMsg("a1", "done"))
		b := &watchBackend{scriptBackend: scriptBackend{rounds: [][]assistant.Message{{clientCallMsg("tc-1", "read_file", `{}`)}, {textMsg("a1", "done")}}}, forked: &assistant.ForkedFrom{ConversationID: watchConvA, ForkMessageID: "a0", SourceTitle: "Src"}, history: hist, replays: [][]assistant.Message{hist, mid, append(slices.Clone(mid), wResp("tr-old", "tc-old", "read_file", "answered"))}, eofStep: 2}
		tools := mustTools(t, Tool{Definition: assistant.ClientTool{Name: "read_file"}, Handler: func(context.Context, ToolCall) (ToolResult, error) {
			return ToolResult{Output: "body", RenderState: &RenderStateUpdate{State: rich{"ok"}}}, nil
		}})
		e := wEngine(t, b, Config{Reconnect: true, PermissionsMode: ModeSkipPermissions})
		mustInstall(t, e, watchConvB, false, true)
		drain(t, e, TurnInput{Message: "read", Tools: tools})
		synctest.Wait()
		tc1, old := wBlock(e, "tc-1"), wBlock(e, "tc-old")
		if st := e.State(); st.Fork.SourceID != watchConvA || st.Fork.After.Scope != ScopeCopied || tc1.Tool == nil || tc1.Tool.RenderState != (rich{"ok"}) || old.Tool == nil || old.Tool.Status != ToolCancelled || len(b.sent) != 2 {
			t.Fatalf("mid replay: fork=%+v tc1=%+v old=%+v sends=%d", st.Fork, tc1, old, len(b.sent))
		}
		time.Sleep(reconnectBase)
		synctest.Wait()
		if blk := wBlock(e, "tc-old"); blk.Tool == nil || blk.Tool.Status != ToolSuccess {
			t.Fatalf("settled block not updated: %+v", blk)
		}
	})

	rejectHist := []assistant.Message{wUser("seed", "previous"), textMsg("one", "saved answer")}
	for name, prompts := range map[string][]string{"single": {"first rejected"}, "consecutive": {"first rejected", "second rejected"}} {
		syncRun(t, "rejected/"+name, func(t *testing.T) {
			n := int32(1 + len(prompts))
			b := &watchBackend{history: rejectHist, replays: [][]assistant.Message{rejectHist}, rejectErr: errors.New("rejected"), eofStep: int(n)}
			e := wEngine(t, b, Config{Reconnect: true})
			mustInstall(t, e, watchConvA, false, true)
			synctest.Wait()
			for _, p := range prompts {
				drain(t, e, TurnInput{Message: p})
				synctest.Wait()
			}
			for _, wantSubs := range []int32{n, n + 1} {
				var got []string
				for _, blk := range e.State().Blocks {
					if blk.Role == assistant.RoleUser && blk.Markdown != nil {
						got = append(got, blk.Markdown.Content)
					}
				}
				if want := append([]string{"previous"}, prompts...); b.subs.Load() != wantSubs || !slices.Equal(got, want) {
					t.Fatalf("subs=%d prompts=%q, want %d/%q", b.subs.Load(), got, wantSubs, want)
				}
				time.Sleep(reconnectBase)
				synctest.Wait()
			}
		})
	}

	for _, tc := range []struct {
		name    string
		history []assistant.Message
		prompts []string
		cancel  bool // cancel first prompt before any response byte
		replay  []assistant.Message
		want    []string
	}{
		{
			name:    "saved before cancel",
			history: rejectHist,
			prompts: []string{"interrupted"},
			cancel:  true,
			replay:  append(slices.Clone(rejectHist), wUser("u-saved", "interrupted"), textMsg("a-saved", "saved reply")),
			want:    []string{"previous", "interrupted"},
		},
		{
			name:    "same text as earlier saved",
			history: rejectHist,
			prompts: []string{"previous"},
			replay:  rejectHist,
			want:    []string{"previous", "previous"},
		},
		{
			name:    "two identical one saved",
			history: rejectHist,
			prompts: []string{"repeat", "repeat"},
			replay:  append(slices.Clone(rejectHist), wUser("u-saved", "repeat")),
			want:    []string{"previous", "repeat", "repeat"},
		},
		{
			name:    "two identical retired keep tail anchor",
			history: rejectHist,
			prompts: []string{"retry", "retry", "after both"},
			replay:  append(slices.Clone(rejectHist), wUser("u-s1", "retry"), wUser("u-s2", "retry")),
			want:    []string{"previous", "retry", "retry", "after both"},
		},
	} {
		syncRun(t, "rejected/"+tc.name, func(t *testing.T) {
			replays := [][]assistant.Message{tc.history}
			for range len(tc.prompts) - 1 {
				replays = append(replays, tc.history)
			}
			replays = append(replays, tc.replay, tc.replay)
			b := &watchBackend{history: tc.history, replays: replays, rejectErr: errors.New("rejected"), eofStep: len(tc.prompts) + 1}
			e := wEngine(t, b, Config{Reconnect: true})
			mustInstall(t, e, watchConvA, false, true)
			synctest.Wait()
			for i, p := range tc.prompts {
				if tc.cancel && i == 0 {
					sent := make(chan struct{})
					b.onSend = func(ctx context.Context, _ any, o assistant.SendOptions) (string, error) {
						close(sent)
						<-ctx.Done()
						return o.ConversationID, ctx.Err()
					}
					events, unsub := e.Subscribe()
					turnCtx, cancel := context.WithCancel(context.Background())
					run, err := e.StartTurn(turnCtx, TurnInput{Message: p})
					if err != nil {
						t.Fatalf("StartTurn: %v", err)
					}
					<-sent
					cancel()
					for ev := range events {
						if ev.Run == run && ev.Kind == EventCanceled {
							break
						}
					}
					unsub()
					b.onSend = nil
				} else {
					drain(t, e, TurnInput{Message: p})
				}
				synctest.Wait()
			}
			for pass := range 2 {
				if pass == 1 {
					time.Sleep(reconnectBase)
					synctest.Wait()
				}
				blocks := e.State().Blocks
				var got []string
				for _, blk := range blocks {
					if blk.Role == assistant.RoleUser && blk.Markdown != nil {
						got = append(got, blk.Markdown.Content)
					}
				}
				if !slices.Equal(got, tc.want) {
					t.Fatalf("pass %d: prompts=%q, want %q", pass, got, tc.want)
				}
				if tc.name == "same text as earlier saved" {
					if last := blocks[len(blocks)-1]; last.ID.Scope != ScopeLocal || last.Markdown == nil || last.Markdown.Content != "previous" {
						t.Fatalf("pass %d: unsaved same-text prompt lost position: last=%+v", pass, last)
					}
				}
			}
		})
	}

	syncRun(t, "rejected/after unreplayed acknowledged", func(t *testing.T) {
		replay := []assistant.Message{wUser("u1", "retry"), textMsg("a1", "first reply")}
		b := &watchBackend{
			scriptBackend: scriptBackend{rounds: [][]assistant.Message{{textMsg("a1", "first reply")}}},
			replays:       [][]assistant.Message{replay},
			gate:          make(chan struct{}),
			eofStep:       2,
		}
		e := wEngine(t, b, Config{Reconnect: true, ConversationID: watchConvA})
		drain(t, e, TurnInput{Message: "retry"})
		synctest.Wait()
		b.rejectErr = errors.New("rejected")
		drain(t, e, TurnInput{Message: "retry"})
		synctest.Wait()
		for pass := range 2 {
			if pass == 1 {
				time.Sleep(reconnectBase)
				synctest.Wait()
			}
			blocks := e.State().Blocks
			var got []string
			for _, blk := range blocks {
				if blk.Role == assistant.RoleUser && blk.Markdown != nil {
					got = append(got, blk.Markdown.Content)
				}
			}
			if !slices.Equal(got, []string{"retry", "retry"}) {
				t.Fatalf("pass %d: prompts=%q, want [retry retry]", pass, got)
			}
			if last := blocks[len(blocks)-1]; last.ID.Scope != ScopeLocal || last.Markdown == nil || last.Markdown.Content != "retry" {
				t.Fatalf("pass %d: failed retry lost local block: last=%+v", pass, last)
			}
		}
	})

	syncRun(t, "stopped turn shows saved follow-up on replay", func(t *testing.T) {
		replay := []assistant.Message{
			wUser("u1", "go"),
			clientCallMsg("tc-1", "read_file", "{}"),
			wResp("tr-1", "tc-1", "read_file", "cancelled"),
			textMsg("f1", "saved follow-up"),
		}
		b := &watchBackend{
			scriptBackend: scriptBackend{rounds: [][]assistant.Message{
				{clientCallMsg("tc-1", "read_file", "{}")},
				{textMsg("f1", "saved follow-up")},
			}},
			replays: [][]assistant.Message{replay},
		}
		tools := mustTools(t, Tool{
			Definition: assistant.ClientTool{Name: "read_file"},
			Approval: func(ToolCall) (ApprovalRequirement, bool) {
				return ApprovalRequirement{Key: ApprovalKey{Tool: "read_file"}}, true
			},
			Handler: func(context.Context, ToolCall) (ToolResult, error) { return ToolResult{Output: "ran"}, nil },
		})
		e := wEngine(t, b, Config{Reconnect: true, ConversationID: watchConvA, PermissionsMode: ModeManual})
		events, unsub := e.Subscribe()
		t.Cleanup(unsub)
		run, err := e.StartTurn(context.Background(), TurnInput{Message: "go", Tools: tools})
		if err != nil {
			t.Fatalf("StartTurn: %v", err)
		}
		synctest.Wait()
		if err := e.StopTools(); err != nil {
			t.Fatalf("StopTools: %v", err)
		}
		for ev := range events {
			if ev.Run == run && ev.Kind == EventDone {
				break
			}
		}
		synctest.Wait()
		if blk := wBlock(e, "f1"); blk.Markdown == nil || blk.Markdown.Content != "saved follow-up" {
			t.Fatalf("replay did not show saved follow-up: %+v", blk)
		}
	})

	syncRun(t, "usage updated on unchanged blocks", func(t *testing.T) {
		withUsage := func(used, in int) []assistant.Message {
			m := textMsg("a1", "done")
			inVal := in
			m.Results = &assistant.Results{Usage: &assistant.Usage{TokensUsed: used, MaxTokens: 1000, InputTokens: &inVal}}
			return []assistant.Message{wUser("u1", "hi"), m}
		}
		base := []assistant.Message{wUser("u1", "hi"), textMsg("a1", "done")}
		b := &watchBackend{
			history: base,
			replays: [][]assistant.Message{withUsage(500, 300), withUsage(500, 300)},
			eofStep: 1,
		}
		e := wEngine(t, b, Config{Reconnect: true})
		mustInstall(t, e, watchConvA, false, true)
		synctest.Wait()
		got := e.State().Usage
		if got == nil || got.TokensUsed != 500 || got.InputTokens == nil || *got.InputTokens != 300 {
			t.Fatalf("after usage-only replay: usage=%+v, want 500/300", got)
		}
		ver := e.State().Version
		time.Sleep(reconnectBase)
		synctest.Wait()
		if b.subs.Load() != 2 || e.State().Version != ver {
			t.Fatalf("identical usage replay published: subs=%d ver=%d->%d", b.subs.Load(), ver, e.State().Version)
		}
	})

	errMsg := func(id, s string) assistant.Message { m := textMsg(id, s); m.IsError = true; return m }
	for _, tc := range []struct {
		name, wantErr, wantText string
		live, replay            []assistant.Message
	}{
		{"stripped distinct id", "rate limited", "", []assistant.Message{errMsg("e1", "rate limited")}, []assistant.Message{wUser("u1", "hi"), textMsg("e1", "rate limited")}},
		{"stripped shared id", "limit", "part ", []assistant.Message{textMsg("m1", "part "), errMsg("m1", "limit")}, []assistant.Message{wUser("u1", "hi"), textMsg("m1", "part limit")}},
		{"unpersisted kept", "gone", "", []assistant.Message{errMsg("e1", "gone")}, []assistant.Message{wUser("u1", "hi")}},
		{"dropped after new turn", "", "ok", []assistant.Message{errMsg("e1", "gone")}, []assistant.Message{wUser("u1", "hi"), wUser("u2", "next"), textMsg("a2", "ok")}},
	} {
		syncRun(t, "error/"+tc.name, func(t *testing.T) {
			b := &watchBackend{scriptBackend: scriptBackend{rounds: [][]assistant.Message{tc.live}}, replays: [][]assistant.Message{tc.replay}}
			e := wEngine(t, b, Config{Reconnect: true, ConversationID: watchConvA})
			drain(t, e, TurnInput{Message: "hi"})
			synctest.Wait()
			var got [2]string
			for _, blk := range e.State().Blocks {
				if blk.Role == assistant.RoleAssistant && blk.Markdown != nil && blk.Error {
					got[0] = blk.Markdown.Content
				} else if blk.Role == assistant.RoleAssistant && blk.Markdown != nil {
					got[1] = blk.Markdown.Content
				}
			}
			if got != [2]string{tc.wantErr, tc.wantText} {
				t.Fatalf("got err/text=%q, want %q", got, [2]string{tc.wantErr, tc.wantText})
			}
		})
	}
}

func TestWatchLifecycleRetryAndGating(t *testing.T) {
	syncRun(t, "noop busy and lifecycle", func(t *testing.T) {
		hist := []assistant.Message{wUser("u1", "hi"), textMsg("a1", "world")}
		b := &watchBackend{history: hist, replays: [][]assistant.Message{hist}, eofStep: 1}
		e := wEngine(t, b, Config{Reconnect: true})
		mustInstall(t, e, watchConvA, false, true)
		ver := e.State().Version
		events, unsub := e.Subscribe()
		t.Cleanup(unsub)
		time.Sleep(reconnectBase)
		synctest.Wait()
		if b.subs.Load() != 2 || e.State().Version != ver || len(events) != 0 {
			t.Fatalf("no-op replay: subs=%d ver=%d->%d events=%d", b.subs.Load(), ver, e.State().Version, len(events))
		}
		var seq uint64
		e.do(func() { e.busy, seq = true, e.watchSeq })
		if e.applyWatchReplay(seq, []assistant.Message{wUser("u99", "stale")}) {
			t.Fatal("applyWatchReplay succeeded while busy")
		}
		e.do(func() { e.busy = false })
		drain(t, e, TurnInput{Message: "again"})
		mustInstall(t, e, watchConvB, false, true)
		synctest.Wait()
		if b.active.Load() != 1 || e.NewConversation() != nil {
			t.Fatalf("active=%d before NewConversation", b.active.Load())
		}
		synctest.Wait()
		if b.active.Load() != 0 || !slices.Equal(b.watched, []string{watchConvA, watchConvA, watchConvA, watchConvB}) {
			t.Fatalf("active=%d watched=%q", b.active.Load(), b.watched)
		}
	})

	for _, tc := range []struct {
		name                                        string
		noReconnect, duplex, refreshes, install, ro bool
		errs, liveErrs                              []error
		hist                                        []assistant.Message
		wantSubs                                    int32
		wantWait                                    time.Duration
		rejectErr                                   error
	}{
		{name: "headless", noReconnect: true},
		{name: "multi-agent", duplex: true},
		{name: "unconfirmed", rejectErr: errors.New("boom")},
		{name: "read-only", install: true, ro: true, hist: []assistant.Message{wUser("u1", "hi")}},
		{name: "empty", install: true},
		{name: "backoff and Retry-After", errs: []error{errors.New("net"), &assistant.APIError{StatusCode: http.StatusTooManyRequests, RetryAfter: 5 * time.Second}}, wantSubs: 3, wantWait: reconnectBase + 5*time.Second},
		{name: "post-replay error backs off", liveErrs: []error{errors.New("drop1"), errors.New("drop2"), errors.New("drop3")}, wantSubs: 4, wantWait: reconnectBase + 2*reconnectBase + 4*reconnectBase},
		{name: "401 with refresher", refreshes: true, errs: []error{&assistant.APIError{StatusCode: http.StatusUnauthorized}}, wantSubs: 2, wantWait: reconnectBase},
		{name: "403 refuses", errs: []error{&assistant.APIError{StatusCode: http.StatusForbidden}}, wantSubs: 1, wantWait: reconnectMax * 2},
	} {
		syncRun(t, tc.name, func(t *testing.T) {
			b := &watchBackend{rejectErr: tc.rejectErr, history: tc.hist, refreshes: tc.refreshes, errs: tc.errs, liveErrs: tc.liveErrs, replays: [][]assistant.Message{{wUser("u1", "hi")}}}
			var backend Backend = b
			if tc.duplex {
				backend = &duplexWatchBackend{b}
			}
			e := wEngine(t, backend, Config{Reconnect: !tc.noReconnect, ConversationID: watchConvA})
			if tc.install {
				mustInstall(t, e, watchConvA, tc.ro, true)
			} else {
				drain(t, e, TurnInput{Message: "hi"})
			}
			time.Sleep(tc.wantWait)
			synctest.Wait()
			if got := b.subs.Load(); got != tc.wantSubs || (tc.wantSubs > 1 && b.times[len(b.times)-1].Sub(b.times[0]) < tc.wantWait) {
				t.Fatalf("subs=%d times=%v, want subs=%d wait>=%s", got, b.times, tc.wantSubs, tc.wantWait)
			}
		})
	}
}
