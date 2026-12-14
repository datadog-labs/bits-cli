package chat

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/browser"
	"github.com/datadog-labs/bits-cli/internal/filediff"
	"github.com/datadog-labs/bits-cli/internal/tools/spec"
	"github.com/datadog-labs/bits-cli/internal/tui/cards"
	"github.com/datadog-labs/bits-cli/internal/tui/components"
	"github.com/datadog-labs/bits-cli/internal/tui/graphics"
	"github.com/datadog-labs/bits-cli/internal/tui/styles"
)

func TestResetInvalidatesCacheAcrossConversationIdentityDomains(t *testing.T) {
	list := NewList()
	list.SetStyles(DefaultStyles(true))
	list.SetWidth(80)
	list.SetHeight(4)
	id := agent.BlockID{Scope: agent.ScopeLocal, Key: "1"}
	list.SetItems([]agent.Block{{ID: id, Rev: 0, Role: assistant.RoleUser, Kind: assistant.KindText, Markdown: &assistant.MarkdownPayload{Content: "OLD-CONTENT"}}})
	if got := list.Render(); !strings.Contains(got, "OLD-CONTENT") {
		t.Fatalf("old render missing content: %q", got)
	}

	list.Reset()
	list.SetItems([]agent.Block{{ID: id, Rev: 0, Role: assistant.RoleUser, Kind: assistant.KindText, Markdown: &assistant.MarkdownPayload{Content: "NEW-CONTENT"}}})
	got := list.Render()
	if !strings.Contains(got, "NEW-CONTENT") || strings.Contains(got, "OLD-CONTENT") {
		t.Fatalf("reset reused stale cached render: %q", got)
	}
}

const disclosableOutput = "row 1\nrow 2\nrow 3\nrow 4\nrow 5"

func disclosableToolBlock(key string) agent.Block {
	block := toolBlockOf(agent.ToolSuccess)
	block.ID = agent.BlockID{Scope: agent.ScopeTool, Key: key}
	block.Tool.Output = disclosableOutput
	// Generic client tools isolate disclosure tests from server grouping.
	block.Tool.IsClientSide = true
	return block
}

// openGroups opens every closed tool group, as a click on its header does, for
// tests about the calls inside it.
func openGroups(l *List) {
	for _, it := range buildPresentationWithNotices(l.header, l.items, l.presentation, l.notices) {
		if it.kind == itemToolGroup && it.group.closed && !l.expanded(it.id) {
			l.ToggleDisclosure(it.id)
		}
	}
}

// listWithTool returns a sized list holding one tool block with output.
func listWithTool(status agent.ToolStatus) *List {
	list := NewList()
	list.SetRunning(true)
	list.SetStyles(DefaultStyles(true))
	list.SetWidth(80)
	list.SetHeight(8)
	block := toolBlockOf(status)
	block.ID = agent.BlockID{Scope: agent.ScopeTool, Key: "call-1"}
	block.Tool.Output = disclosableOutput
	list.SetItems([]agent.Block{block})
	return list
}

// TestSetFrameAnimatesInFlightBlocks is the whole point of the frame counter:
// advancing it must change what an in-flight tool block renders, even though
// the block's revision and the list width are unchanged.
func TestSetFrameAnimatesInFlightBlocks(t *testing.T) {
	list := listWithTool(agent.ToolRunning)
	seen := map[string]bool{}
	for frame := range DefaultStyles(true).StatusSpinner.Len() {
		list.SetFrame(frame)
		seen[list.Render()] = true
	}
	if len(seen) < 2 {
		t.Errorf("rendered %d distinct views across a sweep, want at least 2", len(seen))
	}
}

func TestAwaitingApprovalDoesNotAnimate(t *testing.T) {
	list := listWithTool(agent.ToolAwaitingApproval)
	want := list.Render()
	if list.HasAnimated() {
		t.Fatal("approval wait should not arm animation")
	}
	list.SetFrame(17)
	if got := list.Render(); got != want {
		t.Fatalf("approval wait changed with frame:\n%s\nwant:\n%s", got, want)
	}
}

func TestRunningToolWithoutMotionDoesNotAnimate(t *testing.T) {
	list := listWithTool(agent.ToolRunning)
	list.SetStyles(StylesFor(styles.Default(true).WithoutMotion()))
	want := list.Render()

	if list.HasAnimated() {
		t.Fatal("motion-disabled running tool should not arm animation")
	}
	list.SetFrame(17)
	if got := list.Render(); got != want {
		t.Fatalf("motion-disabled running tool changed with frame:\n%s\nwant:\n%s", got, want)
	}
}

// TestSetFrameLeavesSettledBlocksCached keeps the per-frame cost proportional
// to the number of in-flight tools rather than the length of the transcript.
func TestSetFrameLeavesSettledBlocksCached(t *testing.T) {
	list := listWithTool(agent.ToolSuccess)
	want := list.Render()
	for _, frame := range []int{1, 9, 40} {
		list.SetFrame(frame)
		if got := list.Render(); got != want {
			t.Fatalf("frame %d changed a settled block", frame)
		}
	}
}

// TestSettledBlocksStayCachedAcrossFrames asserts the cache is actually doing
// the work: a settled block rendered once must not be re-rendered when the
// frame advances, so its cached lines stay the same slice.
func TestSettledBlocksStayCachedAcrossFrames(t *testing.T) {
	list := listWithTool(agent.ToolSuccess)
	first := list.renderItem(0)
	list.SetFrame(5)
	if &list.renderItem(0)[0] != &first[0] {
		t.Error("settled block was re-rendered when the frame advanced; it should have been served from cache")
	}
}

func TestInFlightBlocksReuseCacheWithinFrame(t *testing.T) {
	list := listWithTool(agent.ToolRunning)
	first := list.renderItem(0)
	second := list.renderItem(0)
	if &first[0] != &second[0] {
		t.Fatal("running block was re-rendered without an animation frame change")
	}

	header := first[0]
	list.SetFrame(5)
	if got := list.renderItem(0)[0]; got == header {
		t.Fatal("running block kept the previous frame's spinner")
	}
}

// A cached row moved to a later frame reads as one rendered at that frame. A
// call or group moves its spinner alone; reasoning, whose label animates, and
// a row without a spinner in front render again.
func TestRespunFramesMatchAFreshRender(t *testing.T) {
	server := toolBlockOf(agent.ToolRunning)
	server.ID = agent.BlockID{Scope: agent.ScopeTool, Key: "server"}
	for _, test := range []struct {
		name   string
		blocks []agent.Block
		expand bool
		// respun: the frame only moved the spinner of every animated item.
		respun bool
	}{
		{name: "call", blocks: []agent.Block{inspectBlock("a", "search_logs", `{}`, agent.ToolRunning, "")}, respun: true},
		{name: "expanded command", blocks: []agent.Block{inspectBlock("a", spec.ExecCommand, `{"cmd":"make\nmake test"}`, agent.ToolRunning, "")}, expand: true, respun: true},
		{name: "expanded edit", blocks: []agent.Block{inspectBlock("a", spec.WriteFile, `{"path":"a.go","content":"package a\n"}`, agent.ToolRunning, "")}, expand: true, respun: true},
		{name: "expanded script", blocks: []agent.Block{{
			ID: agent.BlockID{Scope: agent.ScopeTool, Key: "code"}, Kind: assistant.KindToolResult,
			Tool: &agent.ToolBlock{Name: "execute_code", Input: `{"code":"return 1"}`, HasFinalInput: true, Status: agent.ToolRunning},
		}}, expand: true, respun: true},
		{name: "expanded server call", blocks: []agent.Block{server}, expand: true, respun: true},
		{name: "wait", blocks: []agent.Block{inspectBlock("a", spec.WaitCommand, `{"command_id":"cmd_9"}`, agent.ToolRunning, "")}, respun: true},
		{name: "group", blocks: []agent.Block{
			inspectBlock("a", spec.ReadFile, `{"path":"a.go"}`, agent.ToolSuccess, "a"),
			inspectBlock("b", spec.ReadFile, `{"path":"b.go"}`, agent.ToolRunning, ""),
		}, respun: true},
		{name: "reasoning", blocks: []agent.Block{{
			ID: agent.BlockID{Scope: agent.ScopeMessage, Key: "thinking"}, Kind: assistant.KindReasoning, Thinking: &assistant.ThinkingPayload{},
		}}},
		{name: "awaiting an answer", blocks: []agent.Block{{
			ID: agent.BlockID{Scope: agent.ScopeTool, Key: "ask"}, Kind: assistant.KindToolResult,
			Tool: &agent.ToolBlock{Name: spec.AskUserQuestion, Input: `{}`, HasFinalInput: true, Status: agent.ToolRunning, IsClientSide: true},
		}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			newList := func(frame int) *List {
				list := NewList()
				list.SetRunning(true)
				list.SetStyles(DefaultStyles(true))
				list.SetWidth(80)
				list.SetHeight(30)
				list.SetFrame(frame)
				list.SetItems(test.blocks)
				if test.expand {
					list.ToggleAllDisclosure()
				}
				return list
			}
			list := newList(0)
			list.Render()
			entries := make(map[agent.BlockID]*listLineEntry)
			for _, it := range list.view {
				if list.itemAnimated(it) {
					entries[it.id] = list.cache[it.id]
				}
			}
			if len(entries) == 0 {
				t.Fatal("nothing animates")
			}
			// The spinner and the reasoning label both change by frame 8.
			list.SetFrame(8)
			got := list.Render()
			for id, entry := range entries {
				if respun := list.cache[id] == entry; respun != test.respun {
					t.Errorf("%v respun = %v, want %v", id, respun, test.respun)
				}
			}
			if want := newList(8).Render(); got != want {
				t.Fatalf("frame 8:\n%s\nwant:\n%s", got, want)
			}
		})
	}
}

// The list keeps each call's presentation while the transcript keeps its
// ToolBlock, so a row still follows the call as it settles.
func TestRowFollowsTheTranscript(t *testing.T) {
	transcript := agent.NewTranscript()
	transcript.AppendMessage(assistant.AssistantMessage("call", assistant.ToolCallContent("tc1", "search_logs", `{}`)))
	transcript.MarkToolRunning("tc1")
	list := NewList()
	list.SetRunning(true)
	list.SetStyles(DefaultStyles(true))
	list.SetWidth(80)
	list.SetHeight(8)
	list.SetItems(slices.Clone(transcript.Blocks()))
	if !list.HasAnimated() {
		t.Fatal("running call does not animate")
	}
	transcript.MarkToolExecuted("tc1", agent.ToolResult{Output: "4 results"})
	list.SetItems(slices.Clone(transcript.Blocks()))
	if got := ansi.Strip(list.Render()); list.HasAnimated() || !strings.Contains(got, "✓") {
		t.Fatalf("settled call:\n%s", got)
	}
}

func TestAnimationStateTransitionInvalidatesCache(t *testing.T) {
	list := listWithTool(agent.ToolRunning)
	list.Render()

	// A transition out of the animated state must not reuse the running frame's
	// cache entry, even at the same revision.
	block := list.items[0]
	tool := *block.Tool
	tool.Status = agent.ToolSuccess
	block.Tool = &tool
	list.SetItems([]agent.Block{block})
	if got := ansi.Strip(list.Render()); !strings.Contains(got, "✓") {
		t.Error("settled block was served from its running animation cache entry")
	}
}

func TestInspectionGroupingKeepsChildrenAndStopsAtText(t *testing.T) {
	blocks := []agent.Block{
		inspectBlock("1", "list_files", `{"path":""}`, agent.ToolSuccess, "listing"),
		inspectBlock("2", "read_file", `{"path":"a.go"}`, agent.ToolSuccess, "contents-a"),
		inspectBlock("3", "read_file", `{"path":"b.go"}`, agent.ToolRunning, "contents-b"),
		{ID: agent.BlockID{Scope: agent.ScopeMessage, Key: "text"}, Kind: assistant.KindText, Markdown: &assistant.MarkdownPayload{Content: "between"}},
		inspectBlock("4", "grep_files", `{"pattern":"ToolBlock","path":"internal"}`, agent.ToolSuccess, "matches"),
	}
	list := NewList()
	sty := DefaultStyles(true)
	list.SetStyles(sty)
	list.SetWidth(100)
	list.SetHeight(20)
	list.SetItems(blocks)
	openGroups(list)
	if got := len(list.view); got != 6 {
		t.Fatalf("presentation item count = %d, want 6", got)
	}
	plain := ansi.Strip(list.Render())
	for _, want := range []string{sty.StatusSpinner.Frame(0) + "  " + sty.Accordion.Expanded + " Files · 3 calls · 1 running", "Read a.go", "Reading b.go", "between", sty.Accordion.Collapsed + " Search ToolBlock in internal"} {
		if !strings.Contains(plain, want) {
			t.Errorf("group rendering missing %q:\n%s", want, plain)
		}
	}
	for _, hidden := range []string{"Listing", "contents-a", "contents-b", "matches"} {
		if strings.Contains(plain, hidden) {
			t.Errorf("group rendering exposed inspection output %q:\n%s", hidden, plain)
		}
	}
}

func TestSingletonInspectionRendersAsTool(t *testing.T) {
	for _, test := range []struct {
		name   string
		status agent.ToolStatus
		want   string
		hidden string
	}{
		{name: "running", status: agent.ToolRunning, want: "Listing .", hidden: "inspecting"},
		{name: "settled", status: agent.ToolSuccess, want: "List .", hidden: "inspected"},
	} {
		t.Run(test.name, func(t *testing.T) {
			list := NewList()
			list.SetStyles(DefaultStyles(true))
			list.SetWidth(80)
			list.SetHeight(8)
			list.SetItems([]agent.Block{inspectBlock("1", "list_files", `{"path":""}`, test.status, "listing")})

			plain := ansi.Strip(list.Render())
			want := test.want
			if test.status == agent.ToolSuccess {
				want = list.sty.Accordion.Collapsed + " " + want
			}
			if !strings.Contains(plain, want) {
				t.Fatalf("singleton inspection rendering = %q, want %q", plain, want)
			}
			if strings.Contains(plain, test.hidden) || strings.Contains(plain, "└") {
				t.Fatalf("singleton inspection retained grouped rendering: %q", plain)
			}
		})
	}
}

func TestReasoningStacksWithToolPresentation(t *testing.T) {
	list := NewList()
	list.SetItems([]agent.Block{
		{ID: agent.BlockID{Scope: agent.ScopeMessage, Key: "thinking", Kind: assistant.KindReasoning}, Kind: assistant.KindReasoning, Complete: true, Thinking: &assistant.ThinkingPayload{Content: "plan"}},
		// An ungrouped call: a groupable one would put the reasoning in its group.
		disclosableToolBlock("run"),
		{ID: agent.BlockID{Scope: agent.ScopeMessage, Key: "answer", Kind: assistant.KindText}, Kind: assistant.KindText, Markdown: &assistant.MarkdownPayload{Content: "answer"}},
	})

	if got := list.gapAfter(0); got != 0 {
		t.Fatalf("reasoning-to-tool gap = %d, want 0", got)
	}
	if got := list.gapAfter(1); got != 1 {
		t.Fatalf("tool-to-answer gap = %d, want 1", got)
	}
}

func TestAdjacentReasoningBlocksRenderAsOneActivity(t *testing.T) {
	list := NewList()
	list.SetStyles(DefaultStyles(true))
	list.SetWidth(80)
	list.SetHeight(8)
	list.SetItems([]agent.Block{
		{ID: agent.BlockID{Scope: agent.ScopeMessage, Key: "thinking-1", Kind: assistant.KindReasoning}, Kind: assistant.KindReasoning, Complete: true, Thinking: &assistant.ThinkingPayload{Content: "first"}},
		{ID: agent.BlockID{Scope: agent.ScopeMessage, Key: "thinking-2", Kind: assistant.KindReasoning}, Kind: assistant.KindReasoning, Complete: true, Thinking: &assistant.ThinkingPayload{Content: "second"}},
		{ID: agent.BlockID{Scope: agent.ScopeMessage, Key: "answer", Kind: assistant.KindText}, Kind: assistant.KindText, Markdown: &assistant.MarkdownPayload{Content: "answer"}},
	})

	if got := len(list.view); got != 2 {
		t.Fatalf("presentation item count = %d, want 2", got)
	}
	plain := ansi.Strip(list.Render())
	if got := strings.Count(plain, "Reasoning"); got != 1 {
		t.Fatalf("settled reasoning rows = %d, want 1:\n%s", got, plain)
	}
}

func TestReasoningExpandsToItsThinkingText(t *testing.T) {
	list := NewList()
	list.SetStyles(DefaultStyles(true))
	list.SetWidth(80)
	list.SetHeight(8)
	list.SetItems([]agent.Block{
		{ID: agent.BlockID{Scope: agent.ScopeMessage, Key: "thinking-1", Kind: assistant.KindReasoning}, Kind: assistant.KindReasoning, Complete: true, Thinking: &assistant.ThinkingPayload{Content: "first idea"}},
		{ID: agent.BlockID{Scope: agent.ScopeMessage, Key: "thinking-2", Kind: assistant.KindReasoning}, Kind: assistant.KindReasoning, Complete: true, Thinking: &assistant.ThinkingPayload{Content: "second idea"}},
	})

	compact := ansi.Strip(strings.Join(list.renderItem(0), "\n"))
	if !strings.Contains(compact, list.sty.Accordion.Collapsed+" Reasoning") || strings.Contains(compact, "idea") {
		t.Fatalf("reasoning did not start collapsed on its header:\n%s", compact)
	}
	if _, ok := list.AccordionAt(0); !ok {
		t.Fatal("reasoning header is not clickable")
	}

	list.ToggleDisclosure(list.view[0].id)
	expanded := ansi.Strip(strings.Join(list.renderItem(0), "\n"))
	for _, want := range []string{list.sty.Accordion.Expanded + " Reasoning", "first idea", "second idea"} {
		if !strings.Contains(expanded, want) {
			t.Fatalf("expanded reasoning missing %q:\n%s", want, expanded)
		}
	}
}

func TestMemoriesOpenToStepsAndEachStepToItsText(t *testing.T) {
	list := NewList()
	list.SetStyles(DefaultStyles(true))
	list.SetWidth(80)
	list.SetHeight(12)
	list.SetLinks(browser.Links{Origin: "https://acme.datadoghq.eu"})
	list.SetItems([]agent.Block{{
		ID:   agent.BlockID{Scope: agent.ScopeMessage, Key: "memory-1", Kind: assistant.KindMemory},
		Kind: assistant.KindMemory, Role: assistant.RoleAssistant, Complete: true,
		Memory: &assistant.MemoryContextPayload{Memories: []assistant.RetrievedMemory{
			{MemoryID: "m1", Title: "Checkout runbook", Preview: "Use the **primary** DB pool, see [runbook](/notebook/1)."},
			{MemoryID: "m2", Title: "Oncall", Preview: "Page the payments team."},
		}},
	}})
	view := func() string {
		rows := make([]string, len(list.view))
		for i := range list.view {
			rows[i] = strings.Join(list.renderItem(i), "\n")
		}
		return ansi.Strip(strings.Join(rows, "\n"))
	}

	if got := view(); !strings.Contains(got, list.sty.Accordion.Collapsed+" 2 memories found") || strings.Contains(got, "runbook") {
		t.Fatalf("memories did not start collapsed on their count:\n%s", got)
	}

	list.ToggleDisclosure(list.view[0].id)
	steps := view()
	for _, want := range []string{list.sty.Accordion.Collapsed + " Checkout runbook", list.sty.Accordion.Collapsed + " Oncall"} {
		if !strings.Contains(steps, want) {
			t.Fatalf("opened memories missing step %q:\n%s", want, steps)
		}
	}
	if strings.Contains(steps, "pool") {
		t.Fatalf("steps opened with their text:\n%s", steps)
	}

	list.ToggleDisclosure(list.view[1].id)
	opened := view()
	if !strings.Contains(opened, "Use the primary DB pool, see runbook.") || strings.Contains(opened, "**") || strings.Contains(opened, "payments") {
		t.Fatalf("first step did not open alone to its markdown:\n%s", opened)
	}
	if raw := strings.Join(list.renderItem(1), "\n"); !strings.Contains(raw, "https://acme.datadoghq.eu/notebook/1") {
		t.Fatalf("step link did not follow the web origin: %q", raw)
	}
}

func TestReasoningGroupStaysActiveWhileMemberStreams(t *testing.T) {
	list := NewList()
	list.SetRunning(true)
	list.SetStyles(DefaultStyles(true))
	list.SetWidth(80)
	list.SetHeight(8)
	list.SetItems([]agent.Block{
		{ID: agent.BlockID{Scope: agent.ScopeMessage, Key: "thinking-1", Kind: assistant.KindReasoning}, Kind: assistant.KindReasoning, Complete: true, Thinking: &assistant.ThinkingPayload{Content: "first"}},
		{ID: agent.BlockID{Scope: agent.ScopeMessage, Key: "thinking-2", Kind: assistant.KindReasoning}, Kind: assistant.KindReasoning, Complete: false, Thinking: &assistant.ThinkingPayload{Content: "second"}},
	})

	// The newest thinking is the run's live intent, so it labels the row.
	plain := ansi.Strip(list.Render())
	if !strings.Contains(plain, list.sty.StatusSpinner.Frame(0)) || !strings.Contains(plain, "second") || strings.Contains(plain, "✓") {
		t.Fatalf("active reasoning group = %q", plain)
	}
	if !list.HasAnimated() {
		t.Fatal("active reasoning group did not remain animated")
	}
}

func TestToolMarginsCollapseAcrossAdjacentItems(t *testing.T) {
	for _, test := range []struct {
		name   string
		blocks []agent.Block
		first  string
		second string
		gap    int
	}{
		{
			name:   "write then exec",
			gap:    1,
			blocks: []agent.Block{layoutToolBlock("write_file", `{"path":"one.txt"}`), layoutToolBlock("exec_command", `{"cmd":"pwd"}`)},
			first:  "Wrote one.txt",
			second: "Ran pwd",
		},
		{
			name:   "exec then write",
			gap:    1,
			blocks: []agent.Block{layoutToolBlock("exec_command", `{"cmd":"pwd"}`), layoutToolBlock("write_file", `{"path":"one.txt"}`)},
			first:  "Ran pwd",
			second: "Wrote one.txt",
		},
		{
			name:   "write then edit",
			blocks: []agent.Block{layoutToolBlock("write_file", `{"path":"one.txt"}`), layoutToolBlock("edit_file", `{"path":"one.txt"}`)},
			first:  "Wrote one.txt",
			second: "Edited one.txt",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			list := NewList()
			list.SetStyles(DefaultStyles(true))
			list.SetWidth(80)
			list.SetHeight(8)
			list.SetItems(test.blocks)

			rows := strings.Split(ansi.Strip(list.Render()), "\n")
			first, second := -1, -1
			for i, row := range rows {
				if strings.Contains(row, test.first) {
					first = i
				}
				if strings.Contains(row, test.second) {
					second = i
				}
			}
			if first < 0 || second < 0 {
				t.Fatalf("tool rows missing from render:\n%s", strings.Join(rows, "\n"))
			}
			if got, want := second-first-1, test.gap; got != want {
				t.Fatalf("blank rows between tools = %d, want %d:\n%s", got, want, strings.Join(rows, "\n"))
			}
		})
	}
}

// Failed calls show their outcome beneath an opened group header.
func TestInspectionGroupRowsCarryTheirOwnOutcome(t *testing.T) {
	for _, tc := range []struct {
		name   string
		header string
		blocks []agent.Block
	}{
		{"mixed", "Files · 2 calls · 1 failed", []agent.Block{
			inspectBlock("1", "read_file", `{"path":"README.md"}`, agent.ToolSuccess, "readme body"),
			inspectBlock("2", "read_file", `{"path":"missing.md"}`, agent.ToolError, "open missing.md: no such file"),
		}},
		{"all failed", "Files · 2 calls · 2 failed", []agent.Block{
			inspectBlock("1", "read_file", `{"path":"one"}`, agent.ToolError, "first error\nwith detail"),
			inspectBlock("2", "read_file", `{"path":"two"}`, agent.ToolError, "second error"),
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			list := NewList()
			list.SetStyles(DefaultStyles(true))
			list.SetWidth(80)
			list.SetHeight(12)
			list.SetItems(tc.blocks)
			openGroups(list)
			plain := ansi.Strip(list.Render())
			// The open-row glyph differs by OS, so it comes from the styles.
			if header := "✗  " + list.sty.Accordion.Expanded + " " + tc.header; !strings.Contains(plain, header) {
				t.Fatalf("group header is not %q:\n%s", header, plain)
			}
			for _, block := range tc.blocks {
				if block.Tool.Status != agent.ToolError {
					continue
				}
				want := collapseWS(block.Tool.Output)
				if !strings.Contains(plain, want) {
					t.Fatalf("group row missing %q:\n%s", want, plain)
				}
			}
		})
	}

	t.Run("lifecycle and width", func(t *testing.T) {
		list := NewList()
		list.SetStyles(DefaultStyles(true))
		list.SetWidth(40)
		list.SetHeight(12)
		list.SetItems([]agent.Block{
			inspectBlock("1", "read_file", `{"path":"a.go"}`, agent.ToolDenied, ""),
			inspectBlock("2", "read_file", `{"path":"b.go"}`, agent.ToolCancelled, ""),
			inspectBlock("3", "read_file", `{"path":"c.go"}`, agent.ToolError, strings.Repeat("very long error ", 10)),
			inspectBlock("4", "read_file", `{"path":"d.go"}`, agent.ToolError, ""),
		})
		openGroups(list)
		lines := strings.Split(strings.TrimRight(list.Document(), "\n"), "\n")
		plain := ansi.Strip(strings.Join(lines, "\n"))
		for _, want := range []string{"Read a.go · denied", "Read b.go · stopped", "very long error", "failed"} {
			if !strings.Contains(plain, want) {
				t.Fatalf("group row missing %q:\n%s", want, plain)
			}
		}
		if len(lines) != 7 {
			t.Fatalf("group rendered %d lines, want the header, four calls and two errors:\n%s", len(lines), plain)
		}
	})
}

func TestInspectionGroupCacheInvalidatesWhenMemberIsAdded(t *testing.T) {
	first := inspectBlock("1", "read_file", `{"path":"one"}`, agent.ToolSuccess, "")
	second := inspectBlock("2", "read_file", `{"path":"two"}`, agent.ToolSuccess, "")
	list := NewList()
	list.SetStyles(DefaultStyles(true))
	list.SetWidth(80)
	list.SetHeight(8)
	list.SetItems([]agent.Block{first})
	if got := ansi.Strip(list.Render()); !strings.Contains(got, "Read one") {
		t.Fatalf("initial group render = %q", got)
	}

	list.SetItems([]agent.Block{first, second})
	openGroups(list)
	if got := ansi.Strip(list.Render()); !strings.Contains(got, "Read one") || !strings.Contains(got, "Read two") {
		t.Fatalf("group cache retained stale members: %q", got)
	}
}

func TestInspectionGroupRowsStayWithinWidth(t *testing.T) {
	list := NewList()
	list.SetStyles(DefaultStyles(true))
	list.SetWidth(18)
	list.SetHeight(20)
	list.SetItems([]agent.Block{
		inspectBlock("1", "read_file", `{"path":"a-very-long-file-name.md"}`, agent.ToolError, ""),
		inspectBlock("2", "read_file", `{"path":"another-long-file-name.md"}`, agent.ToolError, "open failed because the path is unavailable"),
	})
	for _, row := range strings.Split(list.Render(), "\n") {
		if got := ansi.StringWidth(row); got > list.Width() {
			t.Errorf("row width = %d, want <= %d: %q", got, list.Width(), ansi.Strip(row))
		}
	}
}

func TestInspectionSpinnerAnimationKeepsHeaderWidth(t *testing.T) {
	list := NewList()
	list.SetRunning(true)
	list.SetStyles(DefaultStyles(true))
	list.SetWidth(80)
	list.SetHeight(5)
	list.SetItems([]agent.Block{inspectBlock("1", "read_file", `{"path":"one"}`, agent.ToolRunning, "")})
	var width int
	seen := map[string]bool{}
	// This single running tool is guttered, but the gutter is spliced in after
	// the status glyph so the glyph stays the row's leftmost cell.
	for _, frame := range []int{0, 8, 16} {
		list.SetFrame(frame)
		header := headerOf(list.Render())
		seen[ansi.Strip(header)] = true
		if got, want := string([]rune(ansi.Strip(header))[0]), list.sty.StatusSpinner.Frame(frame); got != want {
			t.Fatalf("frame %d glyph = %q, want %q", frame, got, want)
		}
		if frame == 0 {
			width = ansi.StringWidth(header)
		} else if got := ansi.StringWidth(header); got != width {
			t.Fatalf("frame %d header width = %d, want %d", frame, got, width)
		}
	}
	if len(seen) != 3 {
		t.Fatalf("spinner animation rendered %d distinct frames, want 3", len(seen))
	}
}

func TestVisibleSurfaceTracksPartiallyScrolledMarkdown(t *testing.T) {
	list := NewList()
	list.SetStyles(DefaultStyles(true))
	list.SetWidth(24)
	list.SetHeight(1)
	list.SetItems([]agent.Block{
		{ID: agent.BlockID{Scope: agent.ScopeMessage, Key: "first", Kind: assistant.KindText}, Role: assistant.RoleAssistant, Kind: assistant.KindText, Markdown: &assistant.MarkdownPayload{Content: "first\n\nsecond"}},
	})

	list.ScrollToTop()
	if !list.ScrollByChanged(1) {
		t.Fatal("scrolling to the second Markdown row did not report a change")
	}
	if got := list.VisibleSurface().Top; got != 1 {
		t.Fatalf("visible top = %d, want 1", got)
	}
}

func TestResizeNormalizesScrolledOffsetAfterWrappingChanges(t *testing.T) {
	list := NewList()
	list.SetStyles(DefaultStyles(true))
	list.SetWidth(20)
	list.SetHeight(4)
	list.SetItems([]agent.Block{
		{ID: agent.BlockID{Scope: agent.ScopeMessage, Key: "first", Kind: assistant.KindText}, Role: assistant.RoleAssistant, Kind: assistant.KindText, Markdown: &assistant.MarkdownPayload{Content: strings.Repeat("first ", 20)}},
		{ID: agent.BlockID{Scope: agent.ScopeMessage, Key: "second", Kind: assistant.KindText}, Role: assistant.RoleAssistant, Kind: assistant.KindText, Markdown: &assistant.MarkdownPayload{Content: strings.Repeat("second ", 20)}},
	})

	list.ScrollToTop()
	list.Render()
	oldHeight := list.itemHeight(0)
	list.offsetLine = oldHeight - 1

	list.SetWidth(80)

	if list.offsetIdx >= len(list.view) {
		t.Fatalf("offset index = %d, want an item in the document", list.offsetIdx)
	}
	if got, limit := list.offsetLine, list.itemHeight(list.offsetIdx)+list.gapAfter(list.offsetIdx); got >= limit {
		t.Fatalf("offset line = %d, want < %d after resize", got, limit)
	}
	surface := list.VisibleSurface()
	documentRows := strings.Split(ansi.Strip(list.Document()), "\n")
	visibleRows := strings.Split(ansi.Strip(surface.Content), "\n")
	if surface.Top >= len(documentRows) || visibleRows[0] != documentRows[surface.Top] {
		t.Fatalf("visible top/content desynchronized: top=%d visible=%q document=%q", surface.Top, visibleRows[0], documentRows[surface.Top])
	}
}

func TestDocumentUsesFullRowsAndNoViewportFill(t *testing.T) {
	list := NewList()
	list.SetStyles(DefaultStyles(true))
	list.SetWidth(24)
	list.SetHeight(10)
	list.SetItems([]agent.Block{
		{ID: agent.BlockID{Scope: agent.ScopeMessage, Key: "first", Kind: assistant.KindText}, Role: assistant.RoleAssistant, Kind: assistant.KindText, Markdown: &assistant.MarkdownPayload{Content: "first"}},
		{ID: agent.BlockID{Scope: agent.ScopeMessage, Key: "second", Kind: assistant.KindText}, Role: assistant.RoleAssistant, Kind: assistant.KindText, Markdown: &assistant.MarkdownPayload{Content: "second"}},
	})

	document := list.Document()
	if got := len(strings.Split(document, "\n")); got != 4 {
		t.Fatalf("document rows = %d, want two items, gap, and trailing gap", got)
	}
	if strings.Count(document, "\n") >= list.Height() {
		t.Fatalf("document unexpectedly includes viewport fill rows: %q", document)
	}
}

func inspectBlock(id, name, input string, status agent.ToolStatus, output string) agent.Block {
	return agent.Block{
		ID:   agent.BlockID{Scope: agent.ScopeTool, Key: id},
		Kind: assistant.KindToolResult,
		Tool: &agent.ToolBlock{Name: name, Input: input, Output: output, Status: status, IsClientSide: true},
	}
}

func layoutToolBlock(name, input string) agent.Block {
	return agent.Block{
		ID:   agent.BlockID{Scope: agent.ScopeTool, Key: name + input},
		Kind: assistant.KindToolResult,
		Tool: &agent.ToolBlock{Name: name, Input: input, Status: agent.ToolSuccess, IsClientSide: true},
	}
}

func TestToggleAllDisclosureKeepsViewportAnchoredOnCollapse(t *testing.T) {
	list := NewList()
	list.SetStyles(DefaultStyles(true))
	list.SetWidth(80)
	list.SetHeight(2)
	list.SetItems([]agent.Block{disclosableToolBlock("1"), disclosableToolBlock("2")})
	list.ToggleAllDisclosure() // expand everything
	list.Render()              // populate the render cache ToggleAllDisclosure reads through

	list.offsetIdx, list.offsetLine = 0, 2 // scrolled two lines into item 0's body

	list.ToggleAllDisclosure() // collapse everything

	if list.offsetIdx != 0 {
		t.Fatalf("collapsing walked the viewport to item %d, want it to stay anchored on item 0", list.offsetIdx)
	}
	if h := list.itemHeight(0); list.offsetLine >= h {
		t.Fatalf("offsetLine %d falls outside item 0's collapsed height %d", list.offsetLine, h)
	}
}

// TestGutterReservation: single tools and reasoning groups reserve the
// accordion gutter, and only when the viewport leaves room for content beside
// it.
func TestGutterReservation(t *testing.T) {
	reasoning := agent.Block{ID: agent.BlockID{Scope: agent.ScopeMessage, Key: "thinking", Kind: assistant.KindReasoning}, Kind: assistant.KindReasoning, Complete: true, Thinking: &assistant.ThinkingPayload{Content: "plan"}}
	tool := toolBlockOf(agent.ToolSuccess)
	tool.ID = agent.BlockID{Scope: agent.ScopeTool, Key: "call-1"}
	gutterWidth := components.AccordionWidth(DefaultStyles(true).Accordion)
	for _, tc := range []struct {
		name  string
		block agent.Block
		width int
		want  int
	}{
		{"single tool", tool, 80, gutterWidth},
		{"reasoning group", reasoning, 80, gutterWidth},
		{"no room left for content", tool, gutterWidth, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			list := NewList()
			list.SetStyles(DefaultStyles(true))
			list.SetWidth(tc.width)
			list.SetHeight(8)
			list.SetItems([]agent.Block{tc.block})
			if got := list.gutter(list.view[0]); got != tc.want {
				t.Fatalf("gutter() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestGutteredItemStaysWithinTotalWidth(t *testing.T) {
	list := listWithTool(agent.ToolSuccess)
	for _, line := range list.renderItem(0) {
		if w := ansi.StringWidth(line); w > list.width {
			t.Fatalf("rendered line %q is %d cells wide, want <= %d", line, w, list.width)
		}
	}
}

// TestEveryToolExpandsToItsOutput: a default tool shows only its header until
// expanded, even when there is nothing to show.
func TestEveryToolExpandsToItsOutput(t *testing.T) {
	for _, tc := range []struct {
		name, output, want string
	}{
		{"no output", "", "(no output)"},
		{"multi-line output", disclosableOutput, disclosableOutput},
	} {
		t.Run(tc.name, func(t *testing.T) {
			list := listWithTool(agent.ToolSuccess)
			block := list.items[0]
			tool := *block.Tool
			tool.Output = tc.output
			block.Tool = &tool
			list.SetItems([]agent.Block{block})
			id := list.view[0].id

			if got := ansi.Strip(strings.Join(list.renderItem(0), "\n")); !strings.Contains(got, list.sty.Accordion.Collapsed) || strings.Contains(got, "\n") {
				t.Fatalf("tool did not start collapsed on its header:\n%s", got)
			}
			list.ToggleDisclosure(id)
			got := list.renderItem(0)
			for _, want := range append([]string{list.sty.Accordion.Expanded}, strings.Split(tc.want, "\n")...) {
				if !strings.Contains(ansi.Strip(strings.Join(got, "\n")), want) {
					t.Fatalf("expanded view missing %q:\n%s", want, ansi.Strip(strings.Join(got, "\n")))
				}
			}
			if height := list.itemHeight(0); height != len(got) {
				t.Fatalf("expanded height = %d, rendered %d rows", height, len(got))
			}
			list.ToggleDisclosure(id)
			if got := list.itemHeight(0); got != 1 {
				t.Fatalf("re-collapsed height = %d, want the header only", got)
			}
		})
	}
}

// TestNothingToExpandDrawsNoGutter: a block without a full view renders at the
// full width with no gutter, is not clickable, and ignores ctrl+o.
func TestNothingToExpandDrawsNoGutter(t *testing.T) {
	question := agent.Block{
		ID:   agent.BlockID{Scope: agent.ScopeTool, Key: "call-1"},
		Kind: assistant.KindToolResult, Complete: true,
		Tool: &agent.ToolBlock{
			Name: spec.AskUserQuestion, IsClientSide: true, Status: agent.ToolRunning,
			Input: `{"questions":[{"question":"One?","options":[{"label":"A","description":""}]}]}`,
		},
	}
	reasoning := agent.Block{ID: agent.BlockID{Scope: agent.ScopeMessage, Key: "thinking", Kind: assistant.KindReasoning}, Kind: assistant.KindReasoning, Complete: true, Thinking: &assistant.ThinkingPayload{Content: "  "}}
	for _, tc := range []struct {
		name  string
		block agent.Block
	}{
		{"question tool", question},
		{"reasoning without text", reasoning},
		{"redacted reasoning", agent.Block{ID: reasoning.ID, Kind: assistant.KindReasoning, Complete: true, Thinking: &assistant.ThinkingPayload{Content: "[redacted]", Redacted: true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			list := NewList()
			list.SetStyles(DefaultStyles(true))
			list.SetWidth(80)
			list.SetHeight(8)
			list.SetItems([]agent.Block{tc.block})

			if _, ok := list.AccordionAt(0); ok {
				t.Fatal("block with nothing to expand is clickable")
			}
			bare := list.renderPresentationItem(list.view[0], renderContext{width: list.width, sty: list.sty, frame: list.frame})
			if got := strings.Join(list.renderItem(0), "\n"); got != bare {
				t.Fatalf("block with nothing to expand was not rendered bare at full width:\n%s\nwant:\n%s", ansi.Strip(got), ansi.Strip(bare))
			}
			height := list.itemHeight(0)
			list.ToggleAllDisclosure()
			if got := list.itemHeight(0); got != height {
				t.Fatalf("ctrl+o changed the height from %d to %d", height, got)
			}
		})
	}
}

// TestDocumentAgreesWithVisibleSurfaceAcrossCollapseAndScroll compares each
// visible row against the document row it corresponds to (surface.Top + i)
// with a collapsed item and a non-zero scroll offset.
func TestDocumentAgreesWithVisibleSurfaceAcrossCollapseAndScroll(t *testing.T) {
	list := NewList()
	list.SetStyles(DefaultStyles(true))
	list.SetWidth(80)
	list.SetHeight(3)

	keys := []string{"call-0", "call-1", "call-2"}
	blocks := make([]agent.Block, len(keys))
	for i, key := range keys {
		blocks[i] = disclosableToolBlock(key)
	}
	list.SetItems(blocks)

	list.ToggleDisclosure(list.view[0].id)
	list.ScrollToTop()
	list.ScrollBy(1)

	surface := list.VisibleSurface()
	if surface.Top == 0 {
		t.Fatal("fixture did not scroll into a non-zero document offset")
	}
	documentLines := strings.Split(list.Document(), "\n")
	for i, line := range strings.Split(surface.Content, "\n") {
		row := surface.Top + i
		if row >= len(documentLines) {
			break // viewport-fill padding past the document's end
		}
		if line != documentLines[row] {
			t.Fatalf("surface row %d (document row %d) differs — surface %q, document %q", i, row, line, documentLines[row])
		}
	}
}

// Dark-theme hover fills, as SGR background parameters.
const (
	headerHoverFill = "48;2;34;36;43" // accordionHover (#22242B)
	detailHoverFill = "48;2;28;30;38" // accordionDetailHover (#1C1E26)
)

func hasHoverFill(line string) bool {
	return strings.Contains(line, headerHoverFill) || strings.Contains(line, detailHoverFill)
}

// listWithEditDiff returns a sized list holding one edit_file block whose
// collapsed view renders a multi-line diff preview below its header.
func listWithEditDiff() *List {
	var before, after strings.Builder
	for i := 1; i <= 5; i++ {
		fmt.Fprintf(&before, "line-%d\n", i)
		fmt.Fprintf(&after, "LINE-%d\n", i)
	}
	diff, display := filediff.BuildWithDisplay("a/f.go", "b/f.go", before.String(), after.String())
	block := editorToolBlock("edit_file", display, &filediff.State{
		Phase:  filediff.PhaseApplied,
		Change: &filediff.Change{Path: "f.go", Op: filediff.OpEdit, State: filediff.ChangeApplied, Diff: &diff},
	})
	block.ID = agent.BlockID{Scope: agent.ScopeTool, Key: "call-1"}

	list := NewList()
	list.SetStyles(DefaultStyles(true))
	list.SetWidth(80)
	list.SetHeight(20)
	list.SetItems([]agent.Block{block})
	return list
}

// TestAccordionZoneIsTheWholeRenderedBlock: whatever a guttered block renders
// (a lone header, a collapsed preview such as exec_command or edit_file, or
// the full disclosure) is both its click target and its hover region. From
// any of its rows, hover paints the header fill on row 0 and the detail fill
// below, and neither targeting nor painting reaches past its last row.
func TestAccordionZoneIsTheWholeRenderedBlock(t *testing.T) {
	for _, tc := range []struct {
		name     string
		list     func() *List
		expanded bool
	}{
		{"collapsed header only", func() *List { return listWithTool(agent.ToolSuccess) }, false},
		{"expanded detail", func() *List { l := listWithTool(agent.ToolSuccess); l.SetHeight(24); return l }, true},
		{"collapsed preview", listWithEditDiff, false},
		{"expanded preview", listWithEditDiff, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			list := tc.list()
			if tc.expanded {
				list.ToggleDisclosure(list.view[0].id)
			}
			list.ScrollToTop()
			height := list.itemHeight(0)
			if height >= list.height {
				t.Fatalf("fixture is %d rows in a %d-row viewport, want room below it", height, list.height)
			}

			for row := range height {
				if id, ok := list.AccordionAt(row); !ok || id != list.view[0].id {
					t.Fatalf("AccordionAt(%d) = %v, %t, want the block", row, id, ok)
				}
			}
			if _, ok := list.AccordionAt(height); ok {
				t.Fatalf("AccordionAt(%d) matched past the block's last row", height)
			}

			for _, pointer := range []int{0, height - 1} {
				list.SetPointerRow(pointer)
				lines := strings.Split(list.Render(), "\n")
				for row := range height {
					want := detailHoverFill
					if row == 0 {
						want = headerHoverFill
					}
					if !strings.Contains(lines[row], want) {
						t.Fatalf("pointer on row %d: row %d missing its hover fill %q:\n%s", pointer, row, want, lines[row])
					}
				}
				if hasHoverFill(lines[height]) {
					t.Fatalf("pointer on row %d: hover leaked past the block into row %d:\n%s", pointer, height, lines[height])
				}
			}
		})
	}
}

// TestAccordionZoneSurvivesTheHeaderScrollingOff: the header is not the
// hit-test anchor, so scrolling it off must keep the rest targeted, and the
// rows left on screen keep the detail fill rather than taking the header's.
func TestAccordionZoneSurvivesTheHeaderScrollingOff(t *testing.T) {
	list := listWithTool(agent.ToolSuccess)
	list.ToggleDisclosure(list.view[0].id)
	list.SetHeight(1)
	list.ScrollBy(1) // scroll past the header; no chevron remains visible

	if id, ok := list.AccordionAt(0); !ok || id != list.view[0].id {
		t.Fatalf("AccordionAt(0) = %v, %t, want the block even with its header scrolled off", id, ok)
	}
	if _, ok := list.AccordionAt(1); ok {
		t.Fatal("AccordionAt matched a row outside the viewport")
	}

	list.SetPointerRow(0)
	line := list.Render()
	if !strings.Contains(line, detailHoverFill) || strings.Contains(line, headerHoverFill) {
		t.Fatalf("visible detail row not painted with the detail fill alone:\n%s", line)
	}
}

func TestHoverPaintsOnlyTheSurfaceNotTheDocument(t *testing.T) {
	list := listWithTool(agent.ToolSuccess)
	list.ScrollToTop()
	resting := list.Render()
	document := list.Document()
	height := list.itemHeight(0)

	list.SetPointerRow(0)
	if !list.Hovered() {
		t.Fatal("pointer over the header did not hover it")
	}
	if list.Render() == resting {
		t.Fatal("hover did not change the rendered surface")
	}
	if list.Document() != document || list.itemHeight(0) != height {
		t.Fatal("hover leaked into the document or the item height")
	}

	list.SetPointerRow(1)
	if list.Hovered() || list.Render() != resting {
		t.Fatal("moving off the header row did not clear hover")
	}
}

// TestToggleAllDisclosure: the first ctrl+o expands, the next collapses, and
// each press discards individual toggles.
func TestToggleAllDisclosure(t *testing.T) {
	list := listWithTool(agent.ToolSuccess)
	compact := list.itemHeight(0)
	list.ToggleDisclosure(list.view[0].id)
	full := list.itemHeight(0)

	list.ToggleAllDisclosure()
	if got := list.itemHeight(0); got != full {
		t.Fatalf("expand-all height = %d, want %d", got, full)
	}
	list.ToggleDisclosure(list.view[0].id) // collapsed individually
	list.ToggleAllDisclosure()
	if got := list.itemHeight(0); got != compact {
		t.Fatalf("collapse-all height = %d, want %d (individual collapse discarded)", got, compact)
	}
}

func TestExpandAllAppliesToBlocksArrivingLater(t *testing.T) {
	list := listWithTool(agent.ToolSuccess)
	compact := list.itemHeight(0)
	list.ToggleAllDisclosure()

	list.SetItems(append(list.items, disclosableToolBlock("call-2")))
	if got := list.itemHeight(1); got <= compact {
		t.Fatalf("a block arriving after expand-all rendered %d lines, want more than the compact %d", got, compact)
	}
}

func TestResetClearsDisclosureState(t *testing.T) {
	list := listWithTool(agent.ToolSuccess)
	compact := list.itemHeight(0)
	blocks := list.items
	for _, expand := range []func(){
		list.ToggleAllDisclosure,
		func() { list.ToggleDisclosure(list.view[0].id) },
	} {
		expand()
		list.Reset()
		list.SetItems(blocks)
		if got := list.itemHeight(0); got != compact {
			t.Fatalf("after Reset height = %d, want the default compact %d", got, compact)
		}
	}
}

// TestHoverFollowsTheTailPinBeforeRender: a streamed append while following
// moves content under a stationary pointer. Hit-testing runs before the next
// render (pointer-shape reconciliation), so it must see the re-anchored tail.
func TestHoverFollowsTheTailPinBeforeRender(t *testing.T) {
	list := NewList()
	list.SetStyles(DefaultStyles(true))
	list.SetWidth(80)
	list.SetHeight(5) // fits one compact item
	blocks := make([]agent.Block, 0, 4)
	for i := range 4 {
		blocks = append(blocks, disclosableToolBlock(fmt.Sprintf("call-%d", i)))
	}
	list.SetItems(blocks[:3])
	chevronRow := func() int {
		for i, line := range strings.Split(list.Render(), "\n") {
			if strings.Contains(ansi.Strip(line), " "+list.sty.Accordion.Collapsed+" ") ||
				strings.Contains(ansi.Strip(line), " "+list.sty.Accordion.Expanded+" ") {
				return i
			}
		}
		t.Fatal("no chevron visible")
		return -1
	}
	row := chevronRow()
	list.SetPointerRow(row)
	if !list.Hovered() {
		t.Fatal("pointer over the header did not hover it")
	}

	// Streamed append of a one-line (header-only) tool: the tail pin shifts
	// content up by an odd row count, so a detail row lands under the pointer.
	blocks[3] = agent.Block{
		ID:   agent.BlockID{Scope: agent.ScopeTool, Key: "call-3"},
		Kind: assistant.KindToolResult,
		Tool: &agent.ToolBlock{Name: "list_monitors", Status: agent.ToolSuccess},
	}
	list.SetItems(blocks)
	hovered := list.Hovered()
	if want := chevronRow() == row; hovered != want {
		t.Fatalf("Hovered() before render = %t, but the rendered row under the pointer is a header: %t", hovered, want)
	}
}

func TestViewportStaysFilledAfterGrowing(t *testing.T) {
	blocks := make([]agent.Block, 10)
	for i := range blocks {
		blocks[i] = agent.Block{ID: agent.BlockID{Scope: agent.ScopeMessage, Key: fmt.Sprint(i), Kind: assistant.KindText}, Role: assistant.RoleAssistant, Kind: assistant.KindText, Markdown: &assistant.MarkdownPayload{Content: fmt.Sprintf("row %d", i)}}
	}
	grown := func(follow bool) *List {
		list := NewList()
		list.SetStyles(DefaultStyles(true))
		list.SetWidth(24)
		list.SetHeight(10)
		list.SetItems(blocks)
		list.SetHeight(3)
		list.Render()
		list.follow = follow
		list.SetHeight(10)
		return list
	}

	for _, follow := range []bool{true, false} {
		rows := strings.Split(ansi.Strip(grown(follow).Render()), "\n")
		if !strings.Contains(rows[1], "row 5") || !strings.Contains(rows[9], "row 9") {
			t.Fatalf("follow=%t: viewport not filled to the end:\n%s", follow, strings.Join(rows, "\n"))
		}
	}

	list := grown(true)
	list.ScrollBy(-1)
	if list.Following() || !strings.Contains(ansi.Strip(list.Render()), "row 4") {
		t.Fatal("scrolling before the next render did not start from the drawn rows")
	}

	// A tall first item can still be the viewport's first visible item at
	// the bottom. Scrolling away and back must restore follow before the
	// last block grows.
	list = NewList()
	list.SetStyles(DefaultStyles(true))
	list.SetWidth(80)
	list.SetHeight(8)
	headerRows := make([]string, 20)
	for i := range headerRows {
		headerRows[i] = fmt.Sprintf("splash row %d", i)
	}
	list.SetHeader(strings.Join(headerRows, "\n"))
	last := textBlock("last", "before")
	list.SetItems([]agent.Block{last})
	list.ScrollToBottom()
	if list.offsetIdx != 0 {
		t.Fatal("fixture needs the viewport to start inside the tall header")
	}

	list.ScrollBy(-3)
	if list.Following() {
		t.Fatal("scrolling up should stop following")
	}
	list.ScrollBy(3)
	if !list.Following() || !list.AtBottom() {
		t.Fatal("scrolling back to the visible bottom should resume following")
	}

	last.Rev++
	last.Markdown.Content = "before\nafter\ntail"
	list.SetItems([]agent.Block{last})
	if got := ansi.Strip(list.Render()); !strings.Contains(got, "tail") {
		t.Fatalf("grown block tail is hidden below the viewport:\n%s", got)
	}
	if !list.Following() || !list.AtBottom() {
		t.Fatal("growing the last block lost the bottom pin")
	}
}

// TestNoticeTextCarriesItsOwnColor is the regression guard for the notice body
// having been wrapped with a nil style: it then drew in the terminal's own
// foreground over a row this theme paints, which washed out in light mode.
func TestNoticeTextCarriesItsOwnColor(t *testing.T) {
	for _, test := range []struct {
		name   string
		isDark bool
	}{
		{name: "dark", isDark: true},
		{name: "light", isDark: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			sty := DefaultStyles(test.isDark)
			rendered := renderNotice(Notice{Level: NoticeWarn, Text: "something to report"}, 40, sty)

			r, g, b, _ := sty.NoticeText.GetForeground().RGBA()
			want := fmt.Sprintf("38;2;%d;%d;%d", r>>8, g>>8, b>>8)
			if !strings.Contains(rendered, want) {
				t.Errorf("notice text foreground %s missing from %q", want, rendered)
			}
		})
	}
}

func TestServerStackKeepsIndependentDisclosureOnCompletion(t *testing.T) {
	list := NewList()
	list.SetStyles(DefaultStyles(true))
	list.SetWidth(100)
	list.SetHeight(40)
	first := disclosableToolBlock("first")
	first.Tool.Title = "Searching logs"
	first.Tool.IsClientSide = false
	first.Tool.Status = agent.ToolRunning
	second := disclosableToolBlock("second")
	second.Tool.Title = "Fetched metric"
	second.Tool.IsClientSide = false
	list.SetItems([]agent.Block{first, second})
	openGroups(list)
	if len(list.view) != 3 || list.gapAfter(0) != 0 {
		t.Fatal("server calls should stack tightly under a shared header")
	}
	list.ToggleDisclosure(first.ID)
	// The transcript replaces a call's ToolBlock rather than change it.
	replace := func(block *agent.Block, change func(*agent.ToolBlock)) {
		tool := *block.Tool
		change(&tool)
		block.Tool = &tool
	}
	first.Rev++
	replace(&first, func(tool *agent.ToolBlock) { tool.Title, tool.Status = "Searched logs", agent.ToolSuccess })
	list.SetItems([]agent.Block{first, second})
	if !list.expanded(first.ID) || list.expanded(second.ID) {
		t.Fatal("completion changed disclosure")
	}
	if got := ansi.Strip(strings.Join(list.renderItem(1), "\n")); !strings.Contains(got, "✓") || !strings.Contains(got, "Searched logs") || !strings.Contains(got, "Output:") {
		t.Fatalf("completed expansion: %s", got)
	}
	if got := strings.Join(list.renderItem(2), "\n"); strings.Contains(got, "Output:") {
		t.Fatal("sibling expanded")
	}
	skill := disclosableToolBlock("skill")
	skill.Tool = &agent.ToolBlock{Name: spec.Skill, Input: `{"skill_name":"logs"}`, Status: agent.ToolSuccess}
	replace(&first, func(tool *agent.ToolBlock) { tool.IsClientSide = true })
	replace(&second, func(tool *agent.ToolBlock) { tool.IsClientSide = true })
	list.SetItems([]agent.Block{first, skill, second}) // Standalone client calls bound the skill.
	if len(list.view) != 3 {
		t.Fatalf("got %d items, want the three standalone calls", len(list.view))
	}
	if list.gapAfter(0) != 0 || list.gapAfter(1) != 0 {
		t.Fatal("standalone skill loading added padding")
	}
}

func TestToolGroupsKeepReasoningAndChildDisclosure(t *testing.T) {
	for _, family := range []struct {
		name          string
		first, second spec.Identity
		input         string
		closed        bool
	}{
		{"Analyzing", spec.Identity{Name: "search_datadog_dashboards"}, spec.Identity{Name: "fetch_one"}, `{}`, true},
		{"Files", spec.ClientReadFile, spec.ClientReadFile, `{"path":"a.go"}`, true},
		{"Edits", spec.ClientEditFile, spec.ClientWriteFile, `{"path":"a.go"}`, false},
	} {
		t.Run(family.name, func(t *testing.T) {
			list := NewList()
			list.SetRunning(true)
			list.SetStyles(DefaultStyles(true))
			list.SetWidth(100)
			list.SetHeight(80)
			first, second := disclosableToolBlock("first"), disclosableToolBlock("second")
			first.Tool = &agent.ToolBlock{Name: family.first.Name, IsClientSide: family.first.ClientSide, Input: family.input, Status: agent.ToolSuccess, Output: "first output"}
			second.Tool = &agent.ToolBlock{Name: family.second.Name, IsClientSide: family.second.ClientSide, Input: family.input, Status: agent.ToolSuccess, Output: "second output"}
			reasoning := agent.Block{ID: agent.BlockID{Scope: agent.ScopeMessage, Key: "reasoning"}, Kind: assistant.KindReasoning, Thinking: &assistant.ThinkingPayload{Content: "working it out"}}
			list.SetItems([]agent.Block{first})
			list.ToggleDisclosure(first.ID)
			skill := disclosableToolBlock("skill")
			skill.Tool = &agent.ToolBlock{Name: spec.Skill, Input: `{"skill_name":"logs"}`, Status: agent.ToolSuccess}
			leading := skill
			leading.ID.Key = "leading-skill"
			blocks := []agent.Block{leading, first, reasoning, skill, second}
			list.SetItems(blocks)
			if _, ok := list.AccordionAt(0); ok != family.closed {
				t.Fatalf("group header collapsible = %v, want %v", ok, family.closed)
			}
			openGroups(list)
			if len(list.view) != 6 || list.view[0].kind != itemToolGroup || !list.expanded(first.ID) {
				t.Fatal("group lost its children or existing disclosure")
			}
			got := ansi.Strip(list.Document())
			// The unfinished reasoning is the run's live intent, so its text labels it.
			for _, want := range []string{family.name, "working it out", "first output", "Loaded skill logs"} {
				if !strings.Contains(got, want) {
					t.Fatalf("missing %q:\n%s", want, got)
				}
			}
			if family.name == "Edits" && !strings.Contains(got, "2 changes across 1 file") {
				t.Fatalf("edit file count:\n%s", got)
			}
			if !list.HasAnimated() {
				t.Fatal("unfinished reasoning should keep group active")
			}
			list.ToggleDisclosure(first.ID)
			list.ToggleDisclosure(second.ID)
			if !list.expanded(second.ID) || list.expanded(first.ID) {
				t.Fatal("child disclosure must remain independent")
			}
			blocks[2].Complete = true
			blocks[2].Rev++
			list.SetItems(blocks)
			if list.HasAnimated() || !list.expanded(second.ID) {
				t.Fatal("completion changed disclosure or retained animation")
			}
			if family.name == "Analyzing" && !strings.Contains(ansi.Strip(list.Document()), "Analyzed · 4 calls") {
				t.Fatal("completed server group should say Analyzed")
			}
			list.ToggleAllDisclosure()
			if got := ansi.Strip(list.Document()); !strings.Contains(got, "working it out") {
				t.Fatalf("reasoning did not expand:\n%s", got)
			}
			list.ToggleAllDisclosure()
			// Collapsing everything closes groups too; the live reasoning stays.
			if want := map[bool]int{false: 6, true: 2}[family.closed]; len(list.view) != want {
				t.Fatalf("collapsed view has %d items, want %d", len(list.view), want)
			}
			for _, width := range []int{1, 8, 40} {
				list.SetWidth(width)
				for _, row := range strings.Split(list.Document(), "\n") {
					if ansi.StringWidth(row) > width {
						t.Fatalf("row exceeds %d cells: %q", width, row)
					}
				}
			}
		})
	}
}

// A closed group shows only its work in progress: running calls and the run's
// newest reasoning, which carries the model's intent as its label.
func TestClosedGroupShowsWorkInProgress(t *testing.T) {
	thinking := func(key, text string, redacted bool) agent.Block {
		return agent.Block{ID: agent.BlockID{Scope: agent.ScopeMessage, Key: key, Kind: assistant.KindReasoning}, Kind: assistant.KindReasoning, Complete: true, Thinking: &assistant.ThinkingPayload{Content: text, Redacted: redacted}}
	}
	server := func(key, title string, status agent.ToolStatus) agent.Block {
		return agent.Block{ID: agent.BlockID{Scope: agent.ScopeTool, Key: key}, Kind: assistant.KindToolCall, Tool: &agent.ToolBlock{Name: "search_datadog_" + key, Input: `{}`, Title: title, Status: status}}
	}
	edit := func(key string, status agent.ToolStatus) agent.Block {
		return agent.Block{ID: agent.BlockID{Scope: agent.ScopeTool, Key: key}, Kind: assistant.KindToolCall, Tool: &agent.ToolBlock{Name: spec.EditFile, IsClientSide: true, Input: `{"path":"` + key + `.go"}`, Status: status}}
	}
	answer := agent.Block{ID: agent.BlockID{Scope: agent.ScopeMessage, Key: "answer", Kind: assistant.KindText}, Role: assistant.RoleAssistant, Kind: assistant.KindText, Markdown: &assistant.MarkdownPayload{Content: "the answer"}}
	memory := agent.Block{ID: agent.BlockID{Scope: agent.ScopeMessage, Key: "memory", Kind: assistant.KindMemory}, Role: assistant.RoleAssistant, Kind: assistant.KindMemory, Complete: true, Memory: &assistant.MemoryContextPayload{Memories: []assistant.RetrievedMemory{{MemoryID: "m1", Title: "Runbook", Preview: "Use the primary pool."}}}}
	burst := []agent.Block{
		thinking("t1", "Let me search the logs.", false),
		server("logs", "Searched logs", agent.ToolSuccess),
		thinking("t2", "Errors spike at 07:02.\nNext I will check monitors.", false),
		server("monitors", "Searching monitors", agent.ToolRunning),
	}
	approved := agent.Block{ID: agent.BlockID{Scope: agent.ScopeTool, Key: "gate"}, Kind: assistant.KindToolCall, Tool: &agent.ToolBlock{
		Name: spec.ApprovalRequest, IsClientSide: true, Status: agent.ToolSuccess,
		Input: `{"tool_name":"search_datadog_monitors","tool_args":{},"tool_call_id":"call-1"}`,
	}}
	for _, tc := range []struct {
		name         string
		blocks       []agent.Block
		running      bool
		act          func(*List)
		want, hidden []string
	}{
		// An approved request has not begun until the call's result replaces it.
		{
			name: "approved request", blocks: []agent.Block{burst[1], approved},
			want:   []string{"Analyzed · 2 calls"},
			hidden: []string{"✓"},
		},
		{
			name: "running", blocks: burst, running: true,
			want:   []string{"Analyzing · 2 calls · 1 running", "Errors spike at 07:02. Next I will check monitors.", "Searching monitors"},
			hidden: []string{"Let me search the logs.", "Searched logs", "Reasoning"},
		},
		{
			name: "run ended", blocks: burst, running: true, act: func(l *List) { l.SetRunning(false) },
			want:   []string{"Analyzing · 2 calls"},
			hidden: []string{"Errors spike", "Reasoning", "Searching monitors"},
		},
		// A row that stays visible must not keep the intent from its cached render.
		{
			name: "run ended before an ungrouped call", blocks: []agent.Block{thinking("t1", "Let me run the tests.", false), disclosableToolBlock("run")}, running: true, act: func(l *List) { l.SetRunning(false) },
			want:   []string{"Reasoning"},
			hidden: []string{"Let me run the tests."},
		},
		{
			name: "opened", blocks: burst, running: true, act: openGroups,
			want:   []string{"Reasoning", "Searched logs", "Errors spike at 07:02. Next I will check monitors.", "Searching monitors"},
			hidden: []string{"Let me search the logs."},
		},
		{
			name: "answer after reasoning", blocks: append(slices.Clone(burst[:3]), answer), running: true,
			want:   []string{"Analyzed · 1 call", "the answer"},
			hidden: []string{"Errors spike", "Reasoning"},
		},
		// The backend adds memories while the model works; the model has not moved on.
		{
			name: "memories after reasoning", blocks: []agent.Block{thinking("t1", "Checking the pool size.", false), memory}, running: true,
			want:   []string{"Checking the pool size.", "1 memory found"},
			hidden: []string{"Reasoning"},
		},
		{
			name: "redacted newest reasoning", blocks: []agent.Block{burst[0], burst[1], thinking("t2", "[redacted]", true), burst[3]}, running: true,
			want:   []string{"Searching monitors"},
			hidden: []string{"Let me search the logs.", "[redacted]", "Reasoning"},
		},
		{
			name: "edits stay open", blocks: []agent.Block{edit("a", agent.ToolSuccess), thinking("t1", "Now the test.", false), edit("b", agent.ToolRunning)}, running: true,
			want: []string{"Edits · 2 changes across 2 files", "Edited a.go", "Now the test.", "Editing b.go"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			list := NewList()
			list.SetStyles(DefaultStyles(true))
			list.SetWidth(100)
			list.SetHeight(40)
			list.SetRunning(tc.running)
			list.SetItems(tc.blocks)
			_ = list.Document() // fill the render cache before acting
			if tc.act != nil {
				tc.act(list)
			}
			got := ansi.Strip(list.Document())
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("missing %q:\n%s", want, got)
				}
			}
			for _, hidden := range tc.hidden {
				if strings.Contains(got, hidden) {
					t.Errorf("shows %q:\n%s", hidden, got)
				}
			}
		})
	}
}

func TestServerGroupingBoundaries(t *testing.T) {
	first := disclosableToolBlock("first")
	first.Tool.Name, first.Tool.Namespace, first.Tool.IsClientSide = "search_datadog_logs", nil, false
	last := disclosableToolBlock("last")
	last.Tool.Name, last.Tool.Namespace, last.Tool.IsClientSide = "search_datadog_docs", nil, false
	for _, tc := range []struct {
		name    string
		tool    agent.ToolBlock
		grouped bool
	}{
		// Backend naming conventions do not affect generic grouping.
		{"same family", agent.ToolBlock{Name: "search_datadog_metrics", Input: `{"telemetry":{"intent":"Discover what metrics exist in the org for an overview"},"max_tokens":4000}`}, true},
		{"metric wire name", agent.ToolBlock{Name: "get_datadog_metric"}, true},
		{"fetch wire name", agent.ToolBlock{Name: "fetch_one"}, true},
		{"new server tool", agent.ToolBlock{Name: "future_backend_tool"}, true},
		{"logs wire name", agent.ToolBlock{Name: "analyze_datadog_logs"}, true},
		{"web catalog alias", agent.ToolBlock{Name: "mcp_datadog_search_datadog_metrics"}, true},
		{"code explorer", agent.ToolBlock{Name: "mcp_code-explorer_View"}, true},
		{"server mutation", agent.ToolBlock{Name: "update_monitor"}, true},
		{"catalog search", agent.ToolBlock{Name: "search_datadog_sdk", Input: `{"code":"return 1;"}`}, true},
		{"code execution", agent.ToolBlock{Name: "execute_code", Input: `{"code":"return 1;"}`}, true},
		{"streaming code", agent.ToolBlock{Name: "execute_code", InputPartial: `{"code":"ret`, Status: agent.ToolRunning}, true},
		{"client", agent.ToolBlock{Name: spec.ReadFile, IsClientSide: true}, false},
		{"namespace", agent.ToolBlock{Name: "search_datadog_logs", Namespace: new("other")}, true},
		{"approval", agent.ToolBlock{Name: "search_datadog_logs", Status: agent.ToolAwaitingApproval}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			middle := agent.Block{ID: agent.BlockID{Scope: agent.ScopeTool, Key: "middle"}, Kind: assistant.KindToolCall, Tool: &tc.tool}
			view := buildPresentation("", []agent.Block{first, middle, last})
			want := 3
			if tc.grouped {
				want = 4
			}
			if len(view) != want {
				t.Fatalf("got %d items, want %d", len(view), want)
			}
		})
	}
}

func TestFollowUpSuggestionsAreUnlisted(t *testing.T) {
	first := disclosableToolBlock("first")
	first.Tool.Name, first.Tool.Namespace, first.Tool.IsClientSide = "search_datadog_logs", nil, false
	suggest := agent.Block{ID: agent.BlockID{Scope: agent.ScopeTool, Key: "suggest"}, Kind: assistant.KindToolCall, Tool: &agent.ToolBlock{Name: spec.ServerSuggestFollowUps.Name, Input: `{"prompts":["Check my monitors"]}`, Status: agent.ToolSuccess}}
	last := disclosableToolBlock("last")
	last.Tool.Name, last.Tool.Namespace, last.Tool.IsClientSide = "search_datadog_docs", nil, false
	blocks := []agent.Block{first, suggest, last}

	list := NewList()
	list.SetStyles(DefaultStyles(true))
	list.SetWidth(100)
	list.SetHeight(20)
	list.SetItems(blocks)
	openGroups(list)
	// The calls around it still form one group: a header and its two rows.
	if got := len(list.view); got != 3 {
		t.Fatalf("got %d items, want 3", got)
	}
	if plain := ansi.Strip(list.Render()); strings.Contains(plain, "follow") || strings.Contains(plain, "Check my monitors") {
		t.Fatalf("transcript lists the suggestions:\n%s", plain)
	}
	if blocks[1].ID != suggest.ID {
		t.Fatal("unlisting changed the caller's blocks")
	}
}

func TestLeadingReasoningJoinsTheGroupOfItsCall(t *testing.T) {
	reasoning := agent.Block{ID: agent.BlockID{Scope: agent.ScopeMessage, Key: "thinking", Kind: assistant.KindReasoning}, Kind: assistant.KindReasoning, Complete: true, Thinking: &assistant.ThinkingPayload{Content: "plan"}}
	server := func(status agent.ToolStatus) agent.Block {
		return agent.Block{ID: agent.BlockID{Scope: agent.ScopeTool, Key: "call"}, Kind: assistant.KindToolCall, Tool: &agent.ToolBlock{Name: "search_datadog_logs", Input: `{}`, Status: status}}
	}
	answer := agent.Block{ID: agent.BlockID{Scope: agent.ScopeMessage, Key: "answer", Kind: assistant.KindText}, Kind: assistant.KindText, Markdown: &assistant.MarkdownPayload{Content: "answer"}}
	for _, tc := range []struct {
		name string
		next agent.Block
		want []itemKind
	}{
		{"groupable call", server(agent.ToolRunning), []itemKind{itemToolGroup, itemReasoning, itemTool}},
		{"call awaiting approval", server(agent.ToolAwaitingApproval), []itemKind{itemReasoning, itemTool}},
		{"ungrouped call", disclosableToolBlock("run"), []itemKind{itemReasoning, itemTool}},
		{"answer", answer, []itemKind{itemReasoning, itemBlock}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []itemKind
			for _, it := range buildPresentation("", []agent.Block{reasoning, tc.next}) {
				got = append(got, it.kind)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("kinds = %v, want %v", got, tc.want)
			}
		})
	}
}

// A widget's operations outlive its turn, so its spinner must run while no
// run is active. Like an accordion, its whole block takes clicks and hovers,
// and nothing is written to the terminal as a hyperlink.
func TestWidgetViewAnimatesAfterTurnAndIsClickable(t *testing.T) {
	id := agent.BlockID{Key: "w"}
	list := NewList()
	list.SetStyles(DefaultStyles(true))
	list.SetWidth(60)
	list.SetHeight(20)
	list.SetItems([]agent.Block{{ID: id, Kind: assistant.KindApp, Complete: true, App: &assistant.AppPayload{}}})
	list.SetRunning(false)

	view := WidgetView{Image: graphics.Image{Columns: 40, Rows: 8}, Loading: "Rendering", Action: WidgetOpen}
	list.SetWidgetViews(map[agent.BlockID]WidgetView{id: view})
	list.SetRunning(true)
	if !list.HasAnimated() || list.Working() {
		t.Fatal("a loading widget must animate without counting as the agent's work")
	}
	list.SetRunning(false)
	if !list.HasAnimated() {
		t.Fatal("loading widget did not animate after the turn")
	}
	view.Loading = ""
	list.SetWidgetViews(map[agent.BlockID]WidgetView{id: view})
	if list.HasAnimated() {
		t.Fatal("idle widget kept animating")
	}

	clickable := func() int {
		n := 0
		for y := range 20 {
			for x := range 60 {
				if hit, ok := list.LinkAt(x, y); ok && hit.Action == WidgetOpen {
					n++
				}
			}
		}
		return n
	}
	if got, want := clickable(), (1+8)*60; got != want {
		t.Fatalf("%d clickable cells, want the block's rows: %d", got, want)
	}
	idle := list.Render()
	if strings.Contains(idle, "\x1b]8;") {
		t.Fatal("a widget action was written as a terminal hyperlink")
	}
	list.SetPointer(50, 4)
	if list.Render() == idle {
		t.Fatal("hovering the widget did not highlight it")
	}
	// The highlight repaints backgrounds only: image cells keep their marks.
	view.Image.ID = 0xB10001
	list.SetWidgetViews(map[agent.BlockID]WidgetView{id: view})
	list.SetPointer(0, 20)
	plain := list.Render()
	list.SetPointer(50, 4)
	trimmed := func(s string) string {
		lines := strings.Split(ansi.Strip(s), "\n")
		for i := range lines {
			lines[i] = strings.TrimRight(lines[i], " ")
		}
		return strings.Join(lines, "\n")
	}
	if hovered := list.Render(); trimmed(hovered) != trimmed(plain) || strings.Count(hovered, "38;2;177;0;1") != strings.Count(plain, "38;2;177;0;1") {
		t.Fatal("hovering changed the image's placeholder cells")
	}

	// Views belong to the transcript they were set for.
	list.ReplaceTranscript(list.items, nil, nil)
	if clickable() != 0 {
		t.Fatal("a replaced transcript kept its widget views")
	}
}

func TestListLinkAt(t *testing.T) {
	id := agent.BlockID{Scope: agent.ScopeLocal, Key: "links"}

	for _, tc := range []struct {
		name string
		md   string
		url  string
	}{
		{
			name: "wrapped_prose_and_scrolled",
			md:   "See [a deliberately very long link title that wraps across rows](https://example.com/wrap) now.",
			url:  "https://example.com/wrap",
		},
		{
			name: "wrapped_table_cell",
			md:   "| Service | Doc |\n|---|---|\n| web | [a long documentation title that wraps within its table cell](https://example.com/web) |",
			url:  "https://example.com/web",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			list := NewList()
			list.SetStyles(StylesFor(styles.Default(true)))
			list.SetWidth(30)
			list.SetHeight(12)
			list.SetTranscript([]agent.Block{{ID: id, Rev: 1, Role: assistant.RoleAssistant, Kind: assistant.KindText, Markdown: &assistant.MarkdownPayload{Content: tc.md}}}, nil, nil)

			lines := strings.Split(ansi.Strip(list.Render()), "\n")
			firstLinkRow, linkRows := -1, 0
			for y := range lines {
				for x := range 30 {
					if hit, ok := list.LinkAt(x, y); ok && hit.URL == tc.url {
						if firstLinkRow < 0 {
							firstLinkRow = y
						}
						linkRows++
						break
					}
				}
			}
			if linkRows < 2 {
				t.Fatalf("expected wrapped link on >=2 rows, got %d", linkRows)
			}

			// Scroll past the first row of the wrapped link; the continuation row
			// at viewport y=0 must still resolve the hyperlink on its own.
			list.SetHeight(2)
			list.ScrollToTop()
			list.ScrollBy(firstLinkRow + 1)
			foundAfterScroll := false
			for x := range 30 {
				if hit, ok := list.LinkAt(x, 0); ok && hit.URL == tc.url {
					foundAfterScroll = true
					break
				}
			}
			if !foundAfterScroll {
				t.Fatal("expected wrapped link continuation row at y=0 to resolve URL after scrolling")
			}
		})
	}

	t.Run("wide_grapheme_and_rev_invalidation", func(t *testing.T) {
		list := NewList()
		list.SetStyles(StylesFor(styles.Default(true)))
		list.SetWidth(60)
		list.SetHeight(10)
		list.SetTranscript([]agent.Block{{
			ID: id, Rev: 1, Role: assistant.RoleAssistant, Kind: assistant.KindText,
			Markdown: &assistant.MarkdownPayload{Content: "[日本語](https://example.com/jp) plain"},
		}}, nil, nil)

		// Find the first linked column and verify all 6 display columns of "日本語" match
		// while the trailing " plain" does not.
		plain := ansi.Strip(list.Render())
		firstRow := strings.Split(plain, "\n")[0]
		startCol := strings.Index(firstRow, "日")
		if startCol < 0 {
			t.Fatalf("missing wide link text in %q", firstRow)
		}
		var firstRev uint64
		for col := startCol; col < startCol+6; col++ {
			hit, ok := list.LinkAt(col, 0)
			if !ok || hit.URL != "https://example.com/jp" {
				t.Fatalf("col %d: got (%+v, %v), want https://example.com/jp", col, hit, ok)
			}
			firstRev = hit.Rev
		}
		if hit, ok := list.LinkAt(startCol+6, 0); ok {
			t.Fatalf("col %d after link: unexpected hit %+v", startCol+6, hit)
		}

		// Updating the block revision must invalidate cached row links.
		list.SetTranscript([]agent.Block{{
			ID: id, Rev: 2, Role: assistant.RoleAssistant, Kind: assistant.KindText,
			Markdown: &assistant.MarkdownPayload{Content: "[日本語](https://example.com/updated) plain"},
		}}, nil, nil)
		hit, ok := list.LinkAt(startCol, 0)
		if !ok || hit.URL != "https://example.com/updated" || hit.Rev == firstRev {
			t.Fatalf("after rev bump: got (%+v, %v), want updated url and new rev (was %d)", hit, ok, firstRev)
		}
	})
}

// A click on any cell of a tag, wrapped or not, reports its entity.
func TestListLinkAtReportsEntityTags(t *testing.T) {
	const origin = "https://acme.datadoghq.com"
	for _, tc := range []struct {
		name, content string
		width, rows   int
		want          []LinkHit
	}{
		{"service", "See `service:checkout-api`.", 60, 1, []LinkHit{{Ref: cards.Ref{Kind: cards.Service, Key: "checkout-api"}}}},
		{"team", "Ask `team:payments`.", 60, 1, []LinkHit{{Ref: cards.Ref{Kind: cards.Team, Key: "payments"}}}},
		{"escaped value", "On `host:a:b%c`.", 60, 1, []LinkHit{{Ref: cards.Ref{Kind: cards.Host, Key: "a:b%c"}}}},
		{"wrapped", "Long `service:checkout-api-production-east`.", 24, 2, []LinkHit{
			{Ref: cards.Ref{Kind: cards.Service, Key: "checkout-api-production-east"}},
		}},
		{"plain code", "In `env:prod`.", 60, 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := NewList()
			l.SetWidth(tc.width)
			l.SetHeight(10)
			l.SetLinks(browser.Links{Origin: origin})
			id := agent.BlockID{Scope: agent.ScopeMessage, Key: "a", Kind: assistant.KindText}
			l.SetTranscript([]agent.Block{{
				ID: id, Role: assistant.RoleAssistant, Kind: assistant.KindText, Complete: true,
				Markdown: &assistant.MarkdownPayload{Content: tc.content},
			}}, nil, nil)
			var got []LinkHit
			rows := map[int]bool{}
			for y := range 10 {
				for x := range tc.width {
					hit, ok := l.LinkAt(x, y)
					if !ok {
						continue
					}
					rows[y] = true
					hit.BlockID, hit.Rev, hit.Row = agent.BlockID{}, 0, 0
					if !slices.Contains(got, hit) {
						got = append(got, hit)
					}
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("hits = %+v, want %+v in:\n%s", got, tc.want, ansi.Strip(l.Document()))
			}
			if len(rows) != tc.rows {
				t.Fatalf("tag spans %d rows, want %d:\n%s", len(rows), tc.rows, ansi.Strip(l.Document()))
			}
		})
	}
}

// A workspace change keeps earlier replies' file links on the workspace they
// were written in, also when a fork copies them or a resume reloads them;
// later replies resolve in the new one.
func TestListKeepsEarlierFileLinksAfterWorkspaceChange(t *testing.T) {
	block := func(scope agent.BlockScope, key string, role assistant.Role, text string) agent.Block {
		return agent.Block{ID: agent.BlockID{Scope: scope, Key: key, Kind: assistant.KindText}, Rev: 1, Role: role, Kind: assistant.KindText, Markdown: &assistant.MarkdownPayload{Content: text}}
	}
	prompt := func(scope agent.BlockScope, key, text string) agent.Block {
		return block(scope, key, assistant.RoleUser, text)
	}
	reply := func(scope agent.BlockScope, key string) agent.Block {
		return block(scope, key, assistant.RoleAssistant, "See [main](main.go).")
	}
	// The server copies messages under new IDs, and each transcript mints
	// local prompt IDs from 1 again.
	fork := func(l *List) {
		l.ReplaceTranscript([]agent.Block{
			prompt(agent.ScopeCopied, "msg:c1#text", "Fix it"),
			reply(agent.ScopeCopied, "msg:c2#text"),
			prompt(agent.ScopeLocal, "1", "Test it"),
			reply(agent.ScopeMessage, "c"),
		}, nil, nil)
	}
	// "Fix it" got no reply the first time and was repeated. "Test it" failed
	// before the server saw it, and a background task reported in after it.
	first := []agent.Block{
		prompt(agent.ScopeLocal, "1", "Fix it"),
		prompt(agent.ScopeLocal, "2", "Fix it"),
		reply(agent.ScopeMessage, "a"),
		prompt(agent.ScopeLocal, "3", "Test it"),
		block(agent.ScopeMessage, "t", assistant.RoleAssistant, "Task done."),
	}
	tests := []struct {
		name         string
		after        func(*List)
		old, current int
	}{
		{"later reply", func(l *List) {
			l.SetTranscript(append(slices.Clone(first), prompt(agent.ScopeLocal, "4", "Test it"), reply(agent.ScopeMessage, "b")), nil, nil)
		}, 1, 1},
		{"fork after retrying in the new workspace", func(l *List) {
			l.SetTranscript(append(slices.Clone(first), prompt(agent.ScopeLocal, "4", "Test it"), reply(agent.ScopeMessage, "b")), nil, nil)
			l.ReplaceTranscript([]agent.Block{
				prompt(agent.ScopeCopied, "msg:h1#text", "Fix it"),
				reply(agent.ScopeCopied, "msg:h2#text"),
				prompt(agent.ScopeCopied, "msg:h3#text", "Test it"),
				reply(agent.ScopeCopied, "msg:h4#text"),
			}, nil, nil)
		}, 1, 1},
		{"fork", fork, 1, 1},
		// The server kept the unanswered attempt.
		{"fork with a saved unanswered prompt", func(l *List) {
			l.ReplaceTranscript([]agent.Block{
				prompt(agent.ScopeCopied, "msg:g1#text", "Fix it"),
				prompt(agent.ScopeCopied, "msg:g2#text", "Fix it"),
				reply(agent.ScopeCopied, "msg:g3#text"),
			}, nil, nil)
		}, 1, 0},
		{"fork of the fork", func(l *List) {
			fork(l)
			l.ReplaceTranscript([]agent.Block{
				prompt(agent.ScopeCopied, "msg:d1#text", "Fix it"),
				reply(agent.ScopeCopied, "msg:d2#text"),
				prompt(agent.ScopeCopied, "msg:d3#text", "Test it"),
				reply(agent.ScopeCopied, "msg:d4#text"),
			}, nil, nil)
		}, 1, 1},
		// History keys the answer by the message ID it streamed with.
		{"resume", func(l *List) {
			l.Reset()
			l.SetTranscript([]agent.Block{prompt(agent.ScopeMessage, "p", "Fix it"), first[2], prompt(agent.ScopeLocal, "1", "Test it"), reply(agent.ScopeMessage, "d")}, nil, nil)
		}, 1, 1},
		{"fork of the resumed conversation", func(l *List) {
			l.Reset()
			l.SetTranscript([]agent.Block{prompt(agent.ScopeMessage, "p", "Fix it"), first[2]}, nil, nil)
			l.ReplaceTranscript([]agent.Block{prompt(agent.ScopeCopied, "msg:f1#text", "Fix it"), reply(agent.ScopeCopied, "msg:f2#text")}, nil, nil)
		}, 1, 0},
		// The same prompt in another conversation is not the one /cd pinned.
		{"fork of a new conversation", func(l *List) {
			l.Reset()
			l.SetTranscript([]agent.Block{prompt(agent.ScopeLocal, "1", "Fix it"), reply(agent.ScopeMessage, "e")}, nil, nil)
			l.ReplaceTranscript([]agent.Block{prompt(agent.ScopeCopied, "msg:e1#text", "Fix it"), reply(agent.ScopeCopied, "msg:e2#text")}, nil, nil)
		}, 0, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before, after := t.TempDir(), t.TempDir()
			list := NewList()
			list.SetStyles(StylesFor(styles.Default(true)))
			list.SetWidth(60)
			list.SetHeight(40)
			list.SetLinks(browser.Links{Workspace: before})
			list.SetTranscript(first, nil, nil)
			list.SetLinks(browser.Links{Workspace: after})
			tt.after(list)

			out := list.Render()
			old, current := browser.Links{Workspace: before}.Resolve("main.go"), browser.Links{Workspace: after}.Resolve("main.go")
			if got, want := [2]int{strings.Count(out, ";"+old+"\a"), strings.Count(out, ";"+current+"\a")}, [2]int{tt.old, tt.current}; got != want {
				t.Fatalf("links to %q and %q = %v, want %v", old, current, got, want)
			}
		})
	}
}
