package fake

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tools"
	exectool "github.com/datadog-labs/bits-cli/internal/tools/exec"
	toolspec "github.com/datadog-labs/bits-cli/internal/tools/spec"
	"github.com/datadog-labs/bits-cli/internal/tui/chat"
	"github.com/datadog-labs/bits-cli/internal/workspace"
)

// These tests prove the fake speaks the protocol the real engine and tools
// expect. Engine behavior itself is covered by the agent package.

// workspaceTools returns the real client tools over a temp workspace holding
// go.mod and a file containing TODO.
func workspaceTools(t *testing.T) *agent.ToolSet {
	t.Helper()
	set, err := agent.NewToolSet(workspaceToolList(t)...)
	if err != nil {
		t.Fatal(err)
	}
	return set
}

func workspaceToolList(t *testing.T) []agent.Tool {
	t.Helper()
	dir := t.TempDir()
	for name, content := range map[string]string{"go.mod": "module demo\n", "notes.txt": "TODO: ship\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ws, err := workspace.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ws.Close() })
	commands := exectool.NewExecService(ws.DefaultShellPath())
	t.Cleanup(commands.Close)
	return tools.NewClientTools(ws, commands)
}

// countedTools is workspaceTools with read_file counting its runs.
func countedTools(t *testing.T) (*agent.ToolSet, *atomic.Int32) {
	t.Helper()
	var runs atomic.Int32
	list := workspaceToolList(t)
	for i := range list {
		if handler := list[i].Handler; list[i].Definition.Name == "read_file" {
			list[i].Handler = func(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
				runs.Add(1)
				return handler(ctx, call)
			}
		}
	}
	set, err := agent.NewToolSet(list...)
	if err != nil {
		t.Fatal(err)
	}
	return set, &runs
}

// runTurn runs one turn that must complete, calling decide for each newly
// pending approval, and returns the final blocks and the last backend round.
func runTurn(t *testing.T, engine *agent.Engine, message string, set *agent.ToolSet, onDeny agent.DenyPolicy,
	decide func(agent.Block) agent.ApprovalDecision,
) ([]agent.Block, int) {
	t.Helper()
	last := runTurnEvents(t, engine, message, set, onDeny, decide)
	if last.Kind != agent.EventDone {
		t.Fatalf("last event = %+v, want a completed turn", last)
	}
	return engine.State().Blocks, last.Round
}

// runTurnEvents runs one turn as runTurn does and returns its last event.
func runTurnEvents(t *testing.T, engine *agent.Engine, message string, set *agent.ToolSet, onDeny agent.DenyPolicy,
	decide func(agent.Block) agent.ApprovalDecision,
) agent.Event {
	t.Helper()
	decided := map[string]bool{}
	var last agent.Event
	for ev := range follow(t, engine, func() (agent.RunID, error) {
		return engine.StartTurn(context.Background(), agent.TurnInput{Message: message, Tools: set, OnDeny: onDeny})
	}) {
		last = ev
		for _, block := range ev.State.PendingApprovals() {
			if id := block.ToolCallID(); !decided[id] {
				decided[id] = true
				// A stop can settle a pending call before its decision lands.
				if err := engine.Decide(id, decide(block)); err != nil && !errors.Is(err, agent.ErrStale) {
					t.Errorf("decide %s: %v", id, err)
				}
			}
		}
	}
	return last
}

// subscribeCounter counts the subscriptions an engine opens.
type subscribeCounter struct {
	*Fake
	n atomic.Int32
}

func (s *subscribeCounter) Subscribe(ctx context.Context, id string, opts assistant.SubscribeOptions, fn func(assistant.Message) error) error {
	s.n.Add(1)
	return s.Fake.Subscribe(ctx, id, opts, fn)
}

// A turn whose response breaks is followed to its end: every part shows
// once, and the outage is recorded where it began and ended.
func TestReconnectShowsADroppedTurnOnce(t *testing.T) {
	for _, test := range []struct {
		scenario    string
		want        []string
		lostAtLeast time.Duration
	}{
		{scenario: "drop_mid_answer", want: []string{"First part of the answer. ", "Second part, after the drop."}},
		{scenario: "long_outage", want: []string{"Before the outage. ", "Written while you were offline. ", "Done."}, lostAtLeast: 12 * time.Second},
	} {
		t.Run(test.scenario, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				engine := agent.New(&Fake{Delay: time.Second, BundledFixtures: true}, agent.Config{Reconnect: true})
				t.Cleanup(engine.Close)
				script := fmt.Sprintf("load(%q, %q); %s()", "connection.star", test.scenario, test.scenario)
				blocks, _ := runTurn(t, engine, script, workspaceTools(t), agent.DenyContinue, nil)
				if got := texts(blocks); !slices.Equal(got, test.want) {
					t.Fatalf("answer = %q, want %q", got, test.want)
				}
				c := engine.State().Connection()
				if c.Lost.IsZero() || c.Restored.Sub(c.Lost) < test.lostAtLeast {
					t.Fatalf("connection = %+v, want an outage of at least %s", c, test.lostAtLeast)
				}
				if c.After != blocks[1].ID {
					t.Fatalf("outage anchored at %s, want the answer %s", c.After, blocks[1].ID)
				}
			})
		})
	}
}

// A client call seen only after a drop never runs by itself: only an
// explicit approval runs it, and outside manual mode it is interrupted. An
// invalid server gate is denied without asking, as on a live stream.
func TestReconnectNeverRunsAnOfferedCall(t *testing.T) {
	const invalidGate = `say("Creating it. "); drop(); g = call("approval_request", {"tool_args": {}}); say("created" if g.ok else "not created")`
	for _, test := range []struct {
		name      string
		script    string // drop_at_tool_pause, which offers read_file, when empty
		mode      agent.PermissionsMode
		decide    agent.ApprovalDecision
		skipMode  bool // switch to skip-permissions while it is offered
		wantAsked bool
		wantRuns  int32
		want      agent.ToolStatus
	}{
		{name: "approved", mode: agent.ModeManual, decide: agent.ApprovalAllowOnce, wantAsked: true, wantRuns: 1, want: agent.ToolSuccess},
		{name: "denied after a mode switch", mode: agent.ModeManual, decide: agent.ApprovalDeny, skipMode: true, wantAsked: true, want: agent.ToolDenied},
		{name: "skip permissions", mode: agent.ModeSkipPermissions, want: agent.ToolCancelled},
		{name: "invalid server gate", script: invalidGate, mode: agent.ModeManual, decide: agent.ApprovalAllowOnce, want: agent.ToolDenied},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				engine := agent.New(&Fake{Delay: time.Second, BundledFixtures: true}, agent.Config{Reconnect: true, PermissionsMode: test.mode})
				t.Cleanup(engine.Close)
				set, runs := countedTools(t)
				asked := false
				script, tool := `load("connection.star", "drop_at_tool_pause"); drop_at_tool_pause()`, "read_file"
				if test.script != "" {
					script, tool = test.script, toolspec.ApprovalRequest
				}
				blocks, _ := runTurn(t, engine, script, set, agent.DenyContinue,
					func(agent.Block) agent.ApprovalDecision {
						asked = true
						if test.skipMode {
							if err := engine.SetPermissionsMode(agent.ModeSkipPermissions); err != nil {
								t.Error(err)
							}
							synctest.Wait()
						}
						if n := runs.Load(); n != 0 {
							t.Errorf("read_file ran %d times before it was approved", n)
						}
						return test.decide
					})
				if asked != test.wantAsked {
					t.Fatalf("asked for approval = %v, want %v", asked, test.wantAsked)
				}
				if block := toolBlock(t, blocks, tool); block.Status != test.want || runs.Load() != test.wantRuns {
					t.Fatalf("%s = %v after %d runs, want %v after %d", tool, block.Status, runs.Load(), test.want, test.wantRuns)
				}
				if test.wantRuns == 1 && !slices.Contains(texts(blocks), "module demo") {
					t.Fatalf("answer = %q, want the file's first line", texts(blocks))
				}
			})
		})
	}
}

// A refusal stops reconnecting for good, and the turn fails with it. The
// fake streams instantly, so its dropped turn ends with the test.
func TestReconnectStopsWhenRefused(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend := &subscribeCounter{Fake: &Fake{}}
		engine := agent.New(backend, agent.Config{Reconnect: true})
		t.Cleanup(engine.Close)
		last := runTurnEvents(t, engine, `say("a "); drop(refuse = 403); say("b")`, workspaceTools(t), agent.DenyContinue, nil)
		if last.Kind != agent.EventError || !errors.Is(last.Err, assistant.ErrForbidden) {
			t.Fatalf("last event = %+v, want a forbidden error", last)
		}
		if c := engine.State().Connection(); c != (agent.Connection{}) || backend.n.Load() != 1 {
			t.Fatalf("connection = %+v after %d subscriptions, want none after one", c, backend.n.Load())
		}
	})
}

// An error the server ended the turn with fails it, whether it arrived
// before the drop or after, though history drops its flag: no replay turns
// it into an answer.
func TestReconnectKeepsAServerError(t *testing.T) {
	const failed = `raw({"type": "markdown_fragment", "content": "Rate limit exceeded."}, id="answer", is_error=True)`
	for _, test := range []struct {
		name, script string
		// delay lets a subscription attach before the error; a turn the
		// engine stops following must stream instantly to end with the test.
		delay time.Duration
	}{
		{name: "after the drop", script: `say("Working. "); drop(); ` + failed, delay: time.Second},
		{name: "before the drop", script: `say("Working. "); ` + failed + `; drop()`},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				engine := agent.New(&Fake{Delay: test.delay}, agent.Config{Reconnect: true})
				t.Cleanup(engine.Close)
				last := runTurnEvents(t, engine, test.script, workspaceTools(t), agent.DenyContinue, nil)
				if _, ok := errors.AsType[*assistant.TurnError](last.Err); last.Kind != agent.EventError || !ok {
					t.Fatalf("last event = %+v, want the turn's error", last)
				}
				var failures []string
				for _, b := range engine.State().Blocks {
					if b.Error {
						failures = append(failures, b.Markdown.Content)
					}
				}
				if want := []string{"Rate limit exceeded."}; !slices.Equal(failures, want) || !slices.Equal(texts(engine.State().Blocks), []string{"Working. ", want[0]}) {
					t.Fatalf("error blocks = %q in %q, want %q apart from the answer", failures, texts(engine.State().Blocks), want)
				}
			})
		})
	}
}

// A prompt queued while reconnecting waits for the recovered turn.
func TestReconnectKeepsQueuedPromptsWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		engine := agent.New(&Fake{Delay: time.Second, BundledFixtures: true}, agent.Config{Reconnect: true})
		t.Cleanup(engine.Close)
		set := workspaceTools(t)
		queued := false
		var last agent.Event
		for ev := range follow(t, engine, func() (agent.RunID, error) {
			return engine.StartTurn(context.Background(), agent.TurnInput{Message: `load("connection.star", "long_outage"); long_outage()`, Tools: set})
		}) {
			if !queued && ev.State.Connection().Reconnecting() {
				queued = true
				if _, err := engine.Queue(agent.TurnInput{Message: `say("Next.")`, Tools: set}); err != nil {
					t.Fatal(err)
				}
			}
			last = ev
		}
		want := []string{"Before the outage. ", "Written while you were offline. ", "Done.", "Next."}
		if got := texts(engine.State().Blocks); last.Kind != agent.EventDone || !queued || !slices.Equal(got, want) {
			t.Fatalf("answers = %q (%v, queued %v), want %q", got, last.Kind, queued, want)
		}
	})
}

// Without Reconnect, as for bits run, a broken response fails the turn.
func TestNoReconnectFailsTheTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend := &subscribeCounter{Fake: &Fake{}}
		engine := agent.New(backend, agent.Config{})
		t.Cleanup(engine.Close)
		last := runTurnEvents(t, engine, `say("a "); drop(); say("b")`, workspaceTools(t), agent.DenyContinue, nil)
		if last.Kind != agent.EventError || !errors.Is(last.Err, assistant.ErrStreamBroken) || backend.n.Load() != 0 {
			t.Fatalf("last event = %+v after %d subscriptions, want a broken stream and none", last, backend.n.Load())
		}
	})
}

// follow subscribes, starts an operation, and returns its run's events.
func follow(t *testing.T, engine *agent.Engine, start func() (agent.RunID, error)) iter.Seq[agent.Event] {
	t.Helper()
	events, unsubscribe := engine.Subscribe()
	t.Cleanup(unsubscribe)
	run, err := start()
	if err != nil {
		t.Fatal(err)
	}
	return agent.Follow(events, run)
}

func texts(blocks []agent.Block) []string {
	var out []string
	for _, b := range blocks {
		if b.Kind == assistant.KindText && b.Role == assistant.RoleAssistant {
			out = append(out, b.Markdown.Content)
		}
	}
	return out
}

func toolBlock(t *testing.T, blocks []agent.Block, name string) *agent.ToolBlock {
	t.Helper()
	for _, b := range blocks {
		if b.Tool != nil && b.Tool.Name == name {
			return b.Tool
		}
	}
	t.Fatalf("no %s block", name)
	return nil
}

func TestParallelClientCalls(t *testing.T) {
	engine := agent.New(&Fake{}, agent.Config{PermissionsMode: agent.ModeSkipPermissions})
	script := `rs = call([("list_files", {"path": "."}), ("read_file", {"path": "go.mod"}), ("grep_files", {"pattern": "TODO"})]); say(str(["go.mod" in rs[0].output, "module demo" in rs[1].output, "notes.txt" in rs[2].output]))`
	blocks, rounds := runTurn(t, engine, script, workspaceTools(t), agent.DenyContinue, nil)
	if rounds != 2 {
		t.Fatalf("backend rounds = %d, want 2", rounds)
	}
	if got := texts(blocks); !slices.Equal(got, []string{"[True, True, True]"}) {
		t.Fatalf("results reached the script out of order: %q", got)
	}
}

func TestServerGateWithClientCall(t *testing.T) {
	script := `g, f = call([("approval_request", {"tool_name": "create_monitor", "tool_args": {}}), ("read_file", {"path": "go.mod"})]); say("created" if g.ok else "not created")`
	decide := func(b agent.Block) agent.ApprovalDecision {
		if b.Tool.Name == toolspec.ApprovalRequest {
			return agent.ApprovalDeny
		}
		return agent.ApprovalAllowOnce
	}

	t.Run("deny continue", func(t *testing.T) {
		engine := agent.New(&Fake{}, agent.Config{})
		blocks, _ := runTurn(t, engine, script, workspaceTools(t), agent.DenyContinue, decide)
		if got := texts(blocks); !slices.Equal(got, []string{"not created"}) {
			t.Fatalf("answer = %q", got)
		}
		if read := toolBlock(t, blocks, "read_file"); read.Status != agent.ToolSuccess {
			t.Fatalf("read status = %v", read.Status)
		}
	})
	t.Run("deny stop", func(t *testing.T) {
		engine := agent.New(&Fake{}, agent.Config{})
		blocks, _ := runTurn(t, engine, script, workspaceTools(t), agent.DenyStop, decide)
		if gate := toolBlock(t, blocks, toolspec.ApprovalRequest); gate.Status != agent.ToolDenied || len(texts(blocks)) != 0 {
			t.Fatalf("gate status = %v, answers = %q", gate.Status, texts(blocks))
		}
		if read := toolBlock(t, blocks, "read_file"); read.Status != agent.ToolCancelled {
			t.Fatal("pending read was not cancelled by the denial")
		}
	})
}

// TestQAScripts runs the bundled QA scripts against the real tools, so schema
// drift fails here rather than during manual QA.
func TestQAScripts(t *testing.T) {
	t.Parallel()
	windows := "False"
	if runtime.GOOS == "windows" {
		windows = "True"
	}
	for _, tc := range []struct {
		script string
		calls  int
	}{
		{`load("disclosure.star", "all"); all(windows=` + windows + `)`, 14},
		{`load("grouping.star", "investigation"); investigation(delay="1ms", windows=` + windows + `)`, 6},
		{`load("exec_wrap.star", "background"); background(windows=` + windows + `)`, 5},
		{`load("code_exec.star", "all"); all(delay="1ms")`, 0},
	} {
		t.Run(tc.script, func(t *testing.T) {
			t.Parallel()
			engine := agent.New(&Fake{ScriptRoot: "testdata"}, agent.Config{PermissionsMode: agent.ModeSkipPermissions})
			blocks, _ := runTurn(t, engine, tc.script, workspaceTools(t), agent.DenyContinue, nil)
			var calls int
			for _, block := range blocks {
				if block.Kind == assistant.KindText && strings.Contains(block.Markdown.Content, "fake script error") {
					t.Fatalf("script failed:\n%s", block.Markdown.Content)
				}
				if block.Tool == nil || !block.Tool.IsClientSide {
					continue
				}
				calls++
				want := agent.ToolSuccess
				if strings.Contains(block.Tool.Input, "missing.txt") || strings.Contains(block.Tool.Input, "does-not-exist") {
					want = agent.ToolError
				}
				if block.Tool.Status != want {
					t.Errorf("%s %s status = %v, want %v: %s", block.Tool.Name, block.Tool.Input, block.Tool.Status, want, block.Tool.Output)
				}
			}
			if calls != tc.calls {
				t.Errorf("ran %d client calls, want %d", calls, tc.calls)
			}
		})
	}
}

func TestKitchen(t *testing.T) {
	engine := agent.New(&Fake{}, agent.Config{PermissionsMode: agent.ModeSkipPermissions})
	blocks, _ := runTurn(t, engine, "kitchen()", workspaceTools(t), agent.DenyContinue, nil)
	kinds := map[assistant.ContentKind]bool{}
	styles := chat.DefaultStyles(true)
	for _, block := range blocks {
		kinds[block.Kind] = true
		if strings.TrimSpace(chat.RenderBlock(block, 80, styles, 0)) == "" {
			t.Errorf("block %s rendered empty", block.ID)
		}
	}
	for _, kind := range []assistant.ContentKind{
		assistant.KindText, assistant.KindReasoning, assistant.KindToolCall, assistant.KindApp,
		assistant.KindDashboard, assistant.KindProgress, assistant.KindMemory,
	} {
		if !kinds[kind] {
			t.Errorf("kitchen produced no %s block", kind)
		}
	}
	if kinds[assistant.KindUnknown] {
		t.Error("kitchen showed its future content type")
	}
}

// TestTaskScript follows a scripted investigation to its final update, live
// and once restored from history.
func TestTaskScript(t *testing.T) {
	f := &Fake{ScriptRoot: "testdata"}
	engine := agent.New(f, agent.Config{})
	t.Cleanup(engine.Close)
	events, unsubscribe := engine.Subscribe()
	t.Cleanup(unsubscribe)
	allow := func(agent.Block) agent.ApprovalDecision { return agent.ApprovalAllowOnce }
	runTurn(t, engine, `load("tasks.star", "investigation"); investigation(every="0s")`, workspaceTools(t), agent.DenyContinue, allow)

	var live agent.Task
	for ev := range events {
		if tasks := ev.State.Tasks; len(tasks) == 1 && tasks[0].Status == agent.TaskDone {
			live = tasks[0]
			break
		}
	}
	if live.Name != "Investigate ad-server error rate on GET /ads" || live.AgentID != "investigation" || live.StartedAt.IsZero() {
		t.Errorf("task = %+v", live)
	}
	if n := len(live.Blocks); n != 7 {
		t.Errorf("task posted %d updates, want 7", n)
	}

	restored := agent.New(f, agent.Config{ConversationID: engine.State().ConversationID})
	t.Cleanup(restored.Close)
	for range follow(t, restored, func() (agent.RunID, error) { return restored.Restore(context.Background()) }) {
	}
	tasks := restored.State().Tasks
	// History times its messages, so the restored task knows when it started.
	if len(tasks) != 1 || tasks[0].Status != agent.TaskDone || len(tasks[0].Blocks) != len(live.Blocks) || tasks[0].StartedAt.IsZero() {
		t.Fatalf("restored tasks = %+v, want the finished task", tasks)
	}
}
