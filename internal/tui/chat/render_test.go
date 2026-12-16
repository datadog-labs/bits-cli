package chat

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tools/spec"
	"github.com/datadog-labs/bits-cli/internal/tui/styles"
)

func toolBlockOf(status agent.ToolStatus) agent.Block {
	return agent.Block{
		Kind: assistant.KindToolResult,
		Tool: &agent.ToolBlock{
			Name:      "search_logs",
			Namespace: new("datadog"),
			Input:     ` { "query": "timeout" } `,
			Output:    "ok: 4 results",
			Status:    status,
		},
	}
}

func headerOf(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}

func TestReasoningRendersAsCompactActivity(t *testing.T) {
	block := agent.Block{
		Kind:     assistant.KindReasoning,
		Thinking: &assistant.ThinkingPayload{Content: "private reasoning body"},
	}
	sty := DefaultStyles(true)

	first := ansi.Strip(RenderBlock(block, 80, sty, 0))
	second := ansi.Strip(RenderBlock(block, 80, sty, 8))
	if !strings.Contains(first, sty.StatusSpinner.Frame(0)+" Reasoning.") || first == second {
		t.Fatalf("active reasoning did not render compact animated status: %q, %q", first, second)
	}
	if strings.Contains(first, block.Thinking.Content) {
		t.Fatalf("active reasoning exposed its body: %q", first)
	}

	block.Complete = true
	settled := ansi.Strip(RenderBlock(block, 80, sty, 16))
	if settled != "✓ Reasoning" {
		t.Fatalf("completed reasoning = %q, want %q", settled, "✓ Reasoning")
	}
}

func TestGenericToolUsesQualifiedNameCompactInputAndQuietStatus(t *testing.T) {
	for _, test := range []struct {
		status agent.ToolStatus
		want   string
	}{
		{agent.ToolRunning, "datadog.search_logs({\"query\":\"timeout\"})"},
		{agent.ToolAwaitingApproval, "datadog.search_logs({\"query\":\"timeout\"}) · awaiting approval"},
		{agent.ToolSuccess, "datadog.search_logs({\"query\":\"timeout\"})"},
		{agent.ToolError, "datadog.search_logs({\"query\":\"timeout\"})"},
	} {
		got := ansi.Strip(headerOf(RenderBlock(toolBlockOf(test.status), 100, DefaultStyles(true), 0)))
		if !strings.Contains(got, test.want) {
			t.Errorf("status %v header = %q, want %q", test.status, got, test.want)
		}
		if strings.Contains(got, " running ") || strings.Contains(got, " error ") {
			t.Errorf("header retained a status pill label: %q", got)
		}
	}
}

func TestExactToolIdentityControlsSpecialization(t *testing.T) {
	local := agent.Block{Kind: assistant.KindToolResult, Tool: &agent.ToolBlock{
		Name: "read_file", Input: `{"path":"README.md"}`, Status: agent.ToolSuccess, IsClientSide: true,
	}}
	server := local
	server.Tool = &agent.ToolBlock{Name: "read_file", Namespace: new("remote"), Input: `{"path":"README.md"}`, Output: "body", Status: agent.ToolSuccess}

	if got := ansi.Strip(RenderBlock(local, 80, DefaultStyles(true), 0)); !strings.Contains(got, "Read README.md") || strings.Contains(got, "body") {
		t.Fatalf("local read rendering = %q", got)
	}
	full := renderContext{width: 80, sty: DefaultStyles(true), disclosure: fullView}
	if got := ansi.Strip(renderPresentedTool(server.Tool, classifyTool(server.Tool), full)); !strings.Contains(got, `remote.read_file({"path":"README.md"})`) || !strings.Contains(got, "body") {
		t.Fatalf("server read rendering = %q", got)
	}
}

func TestListFilesRendersExplicitDepth(t *testing.T) {
	block := agent.Block{Kind: assistant.KindToolResult, Tool: &agent.ToolBlock{
		Name: spec.ListFiles, Input: `{"path":"internal","depth":2}`, Status: agent.ToolSuccess, IsClientSide: true,
	}}
	plain := ansi.Strip(RenderBlock(block, 80, DefaultStyles(true), 0))
	if !strings.Contains(plain, "List internal · depth 2") {
		t.Fatalf("list_files summary = %q, want path and depth", plain)
	}
}

func TestInvalidInspectionInputStillHidesSuccessfulOutput(t *testing.T) {
	for _, test := range []struct {
		name     string
		toolName string
		input    string
	}{
		{name: "read", toolName: "read_file", input: `{}`},
		{name: "list", toolName: "list_files", input: `{"path":`},
		{name: "search", toolName: "grep_files", input: `{"pattern":""}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			block := agent.Block{Kind: assistant.KindToolResult, Tool: &agent.ToolBlock{
				Name:  test.toolName,
				Input: test.input, Output: "hidden inspection output", Status: agent.ToolSuccess, IsClientSide: true,
			}}
			if got := ansi.Strip(RenderBlock(block, 80, DefaultStyles(true), 0)); strings.Contains(got, "hidden inspection output") {
				t.Fatalf("successful invalid inspection input exposed output: %q", got)
			}
		})
	}
}

func TestLocalInspectionActionsUseLifecycleVerbsForValidAndPartialInput(t *testing.T) {
	for _, test := range []struct {
		name    string
		tool    string
		input   string
		partial bool
		status  agent.ToolStatus
		want    string
		output  bool
	}{
		{name: "Reading valid path", tool: spec.ReadFile, input: `{"path":"README.md"}`, status: agent.ToolRunning, want: "Reading README.md"},
		{name: "Listing valid path", tool: spec.ListFiles, input: `{"path":""}`, status: agent.ToolRunning, want: "Listing ."},
		{name: "Searching valid pattern", tool: spec.GrepFiles, input: `{"pattern":"TODO","path":"internal"}`, status: agent.ToolRunning, want: "Searching TODO in internal"},
		{name: "Search awaiting approval", tool: spec.GrepFiles, input: `{"pattern":"TODO","path":"internal"}`, status: agent.ToolAwaitingApproval, want: "Search TODO in internal · awaiting approval"},
		{name: "Reading partial input", tool: spec.ReadFile, input: `{"path":"READ`, partial: true, status: agent.ToolRunning, want: "Reading"},
		{name: "Listing malformed settled input", tool: spec.ListFiles, input: `{"path":`, status: agent.ToolSuccess, want: "✓ List"},
		{name: "Searching malformed error input", tool: spec.GrepFiles, input: `{"pattern":`, status: agent.ToolError, want: "✗ Search", output: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			tool := &agent.ToolBlock{
				Name:         test.tool,
				Status:       test.status,
				Output:       "inspection diagnostic",
				IsClientSide: true,
			}
			if test.partial {
				tool.InputPartial = test.input
			} else {
				tool.Input = test.input
			}
			block := agent.Block{Kind: assistant.KindToolResult, Tool: tool}

			got := ansi.Strip(RenderBlock(block, 80, DefaultStyles(true), 0))
			if !strings.Contains(got, test.want) {
				t.Fatalf("rendering = %q, want %q", got, test.want)
			}
			if strings.Contains(got, "inspection diagnostic") != test.output {
				t.Fatalf("compact view did not respect error visibility: %q", got)
			}
			full := ansi.Strip(renderPresentedTool(tool, classifyTool(tool), renderContext{width: 80, sty: DefaultStyles(true), disclosure: fullView}))
			if test.output && !strings.Contains(full, "inspection diagnostic") {
				t.Fatalf("full view hid the inspection diagnostic: %q", full)
			}
		})
	}
}

func TestRemoteInspectionNamedToolStaysGenericWithPartialInput(t *testing.T) {
	block := agent.Block{Kind: assistant.KindToolResult, Tool: &agent.ToolBlock{
		Name:         spec.ReadFile,
		Namespace:    new("remote"),
		InputPartial: `{"path":"README`,
		Status:       agent.ToolRunning,
	}}

	got := ansi.Strip(RenderBlock(block, 80, DefaultStyles(true), 0))
	if !strings.Contains(got, "remote.read_file") || strings.Contains(got, "Reading") {
		t.Fatalf("remote partial inspection rendering = %q", got)
	}
}

func TestExecCommandDecodesEnvelopeAndBoundsOutput(t *testing.T) {
	exit := 1
	result := fmt.Sprintf(`{"status":"nonzero_exit","exit_code":%d,"duration_ms":19,"truncated":true,"output_incomplete":true,"stdout":"out-1\nout-2\nout-3","stderr":"err-1\nerr-2\nerr-3"}`, exit)
	block := agent.Block{Kind: assistant.KindToolResult, Tool: &agent.ToolBlock{
		Name: "exec_command", Input: `{"cmd":"go   test\n./...","workdir":".","timeout_ms":30000}`, Output: result,
		Status: agent.ToolError, IsClientSide: true,
	}}
	plain := ansi.Strip(RenderBlock(block, 80, DefaultStyles(true), 0))
	for _, want := range []string{"Run failed go   test in . · timeout 30s · exit 1", "  │ ./...", "stdout: out-1", "err-3", "… output truncated and incomplete"} {
		if !strings.Contains(plain, want) {
			t.Errorf("exec rendering missing %q:\n%s", want, plain)
		}
	}
	if strings.Contains(plain, "␊") {
		t.Errorf("exec summary exposed a control picture:\n%s", plain)
	}
	for _, hidden := range []string{`"duration_ms"`, `"stdout"`, `"truncated"`} {
		if strings.Contains(plain, hidden) {
			t.Errorf("exec rendering exposed JSON field %q:\n%s", hidden, plain)
		}
	}
	if got, wantMax := strings.Count(plain, "\n")+1, 2+execOutputMaxLines; got > wantMax {
		t.Fatalf("exec rendering used %d lines, want <= %d:\n%s", got, wantMax, plain)
	}

	full := ansi.Strip(renderPresentedTool(block.Tool, classifyTool(block.Tool), renderContext{width: 80, sty: DefaultStyles(true), disclosure: fullView}))
	for _, row := range []string{"out-1", "out-2", "out-3", "err-1", "err-2", "err-3"} {
		if !strings.Contains(full, row) {
			t.Errorf("expanded exec view is missing %s:\n%s", row, full)
		}
	}
}

// A command left running reads as started, and waits and stops name the
// command they target and what it printed since. Output keeps its shape in
// the compact view.
func TestCommandToolsRenderBackgroundCommands(t *testing.T) {
	for _, test := range []struct {
		name, tool, input, output string
		status                    agent.ToolStatus
		want                      []string
	}{
		{
			name: "started", tool: spec.ExecCommand, input: `{"cmd":"make build"}`,
			output: `{"status":"running","command_id":"cmd_4f1a09c2b7e3","stdout":"[1/40] compile"}`,
			want:   []string{"Started make build in . · running", "[1/40] compile"},
		},
		{
			name: "waited, still running", tool: spec.WaitCommand, input: `{"command_id":"cmd_4f1a09c2b7e3"}`,
			output: `{"status":"running","command_id":"cmd_4f1a09c2b7e3","command":"make build","stdout":"[20/40] compile"}`,
			want:   []string{"Waited for make build · running", "[20/40] compile"},
		},
		{
			name: "waited for the exit", tool: spec.WaitCommand, input: `{"command_id":"cmd_4f1a09c2b7e3"}`,
			output: `{"status":"nonzero_exit","exit_code":2,"command":"make build\nmake test","stderr":"error: undefined"}`,
			status: agent.ToolError,
			want:   []string{"✗", "Waited for make build · exit 2", "error: undefined"},
		},
		{
			name: "stopped", tool: spec.StopCommand, input: `{"command_id":"cmd_4f1a09c2b7e3"}`,
			output: `{"status":"cancellation","command":"npm run dev"}`,
			want:   []string{"Stopped npm run dev"},
		},
		{
			name: "waiting", tool: spec.WaitCommand, input: `{"command_id":"cmd_4f1a09c2b7e3"}`,
			want: []string{"Waiting for command"},
		},
		{
			name: "diagnostic between blank lines", tool: spec.ExecCommand, input: `{"cmd":"make"}`,
			output: `{"status":"success","stdout":"` + strings.Repeat(`   \n`, 20) + `error: x\n` + strings.Repeat(`   \n`, 20) + `"}`,
			want:   []string{"Ran make", "└ error: x"},
		},
		{
			name: "long line counts as one", tool: spec.ExecCommand, input: `{"cmd":"make"}`,
			output: `{"status":"success","stdout":"a\nb\n` + strings.Repeat("x", 300) + `\nc\nd"}`,
			want:   []string{"└ a", "… +1 line\n", "d"},
		},
		{
			name: "label beside its stream's first line", tool: spec.ExecCommand, input: `{"cmd":"make"}`,
			output: `{"status":"nonzero_exit","exit_code":1,"stdout":"built\n","stderr":"\n\nerror: x\n"}`,
			want:   []string{"stdout: built", "stderr: error: x"},
		},
		{
			name: "carriage return without line feed", tool: spec.ExecCommand, input: `{"cmd":"printf 'done\\r'"}`,
			output: `{"status":"success","stdout":"done\r"}`,
			want:   []string{"done␍"},
		},
		{
			name: "form feed alone", tool: spec.ExecCommand, input: `{"cmd":"printf '\\f'"}`,
			output: `{"status":"success","stdout":"\f"}`,
			want:   []string{"␌"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			status := cmp.Or(test.status, agent.ToolSuccess)
			if test.output == "" {
				status = agent.ToolRunning
			}
			block := agent.Block{Kind: assistant.KindToolResult, Tool: &agent.ToolBlock{
				Name: test.tool, Input: test.input, Output: test.output, Status: status, IsClientSide: true,
			}}
			plain := ansi.Strip(RenderBlock(block, 100, DefaultStyles(true), 0))
			for _, want := range test.want {
				if !strings.Contains(plain, want) {
					t.Errorf("rendering missing %q:\n%s", want, plain)
				}
			}
		})
	}
}

func TestExecCommandRendersNoOutputForEmptyTerminalResults(t *testing.T) {
	for _, test := range []struct {
		name       string
		result     spec.ExecCommandOutput
		toolStatus agent.ToolStatus
	}{
		{name: "success", result: spec.ExecCommandOutput{Status: spec.ExecSucceeded}, toolStatus: agent.ToolSuccess},
		{name: "nonzero exit", result: spec.ExecCommandOutput{Status: spec.ExecNonZeroExit}, toolStatus: agent.ToolError},
		{name: "timeout", result: spec.ExecCommandOutput{Status: spec.ExecTimedOut}, toolStatus: agent.ToolError},
		{name: "launch failure", result: spec.ExecCommandOutput{Status: spec.ExecLaunchFailed}, toolStatus: agent.ToolError},
		{name: "cancelled", result: spec.ExecCommandOutput{Status: spec.ExecCancelled}, toolStatus: agent.ToolCancelled},
		{name: "whitespace only", result: spec.ExecCommandOutput{Status: spec.ExecSucceeded, Stdout: " \t\n", Stderr: "\r\n"}, toolStatus: agent.ToolSuccess},
	} {
		t.Run(test.name, func(t *testing.T) {
			output, err := json.Marshal(test.result)
			if err != nil {
				t.Fatal(err)
			}
			block := agent.Block{Kind: assistant.KindToolResult, Tool: &agent.ToolBlock{
				Name: spec.ExecCommand, Input: `{"cmd":"true"}`, Output: string(output), Status: test.toolStatus,
				IsClientSide: true,
			}}

			plain := ansi.Strip(RenderBlock(block, 80, DefaultStyles(true), 0))
			if !strings.Contains(plain, "  └ (no output)") {
				t.Fatalf("exec rendering = %q, want no-output gutter", plain)
			}
			for _, width := range []int{6, 12, 80} {
				for _, row := range strings.Split(RenderBlock(block, width, DefaultStyles(true), 0), "\n") {
					if got := ansi.StringWidth(row); got > width {
						t.Fatalf("row width = %d, want <= %d: %q", got, width, ansi.Strip(row))
					}
				}
			}
		})
	}
}

func TestCancelledExecCommandRendersOutput(t *testing.T) {
	for _, tc := range []struct {
		name     string
		output   string
		expanded bool
		want     []string
		absent   []string
	}{
		{
			name:   "compact view shows stdout and stderr before cancellation",
			output: `{"status":"cancellation","stdout":"line 1\nline 2\n","stderr":"warn 1\n"}`,
			want:   []string{"stdout: line 1", "line 2", "stderr: warn 1"},
		},
		{
			name:     "expanded view shows full stdout before cancellation",
			output:   `{"status":"cancellation","stdout":"line 1\nline 2\nline 3\nline 4\nline 5\nline 6\nline 7\n"}`,
			expanded: true,
			want:     []string{"line 1", "line 4", "line 7"},
		},
		{
			name:   "synthetic non-JSON cancellation stays bare header",
			output: "tool execution was cancelled by the user",
			absent: []string{"tool execution was cancelled", "(no output)"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			block := agent.Block{
				ID:   agent.BlockID{Scope: agent.ScopeTool, Key: "exec-1"},
				Kind: assistant.KindToolResult,
				Tool: &agent.ToolBlock{
					Name:         spec.ExecCommand,
					Input:        `{"cmd":"make test"}`,
					Output:       tc.output,
					Status:       agent.ToolCancelled,
					IsClientSide: true,
				},
			}
			l := NewList()
			l.SetWidth(80)
			l.SetHeight(30)
			l.SetStyles(DefaultStyles(true))
			l.SetTranscript([]agent.Block{block}, nil, nil)
			if tc.expanded {
				l.ToggleAllDisclosure()
			}
			plain := ansi.Strip(l.Render())
			for _, want := range tc.want {
				if !strings.Contains(plain, want) {
					t.Errorf("missing %q in:\n%s", want, plain)
				}
			}
			for _, absent := range tc.absent {
				if strings.Contains(plain, absent) {
					t.Errorf("unexpected %q in:\n%s", absent, plain)
				}
			}
		})
	}
}

func TestExecCommandNoOutputOnlyAppearsForReturnedEmptyOutput(t *testing.T) {
	for _, test := range []struct {
		name   string
		tool   agent.ToolBlock
		absent string
	}{
		{
			name: "running without result",
			tool: agent.ToolBlock{Name: spec.ExecCommand, Input: `{"cmd":"sleep 1"}`, Status: agent.ToolRunning, IsClientSide: true},
		},
		{
			name: "awaiting approval without result",
			tool: agent.ToolBlock{Name: spec.ExecCommand, Input: `{"cmd":"true"}`, Status: agent.ToolAwaitingApproval, IsClientSide: true},
		},
		{
			name: "denied without result",
			tool: agent.ToolBlock{Name: spec.ExecCommand, Input: `{"cmd":"true"}`, Status: agent.ToolDenied, IsClientSide: true},
		},
		{
			name:   "incomplete output marker",
			tool:   agent.ToolBlock{Name: spec.ExecCommand, Input: `{"cmd":"true"}`, Output: `{"status":"success","output_incomplete":true,"stdout":"","stderr":""}`, Status: agent.ToolSuccess, IsClientSide: true},
			absent: "… output incomplete",
		},
		{
			name:   "malformed legacy result",
			tool:   agent.ToolBlock{Name: spec.ExecCommand, Input: `{"cmd":"true"}`, Output: "legacy output", Status: agent.ToolSuccess, IsClientSide: true},
			absent: "legacy output",
		},
		{
			name: "decoded result without terminal status",
			tool: agent.ToolBlock{Name: spec.ExecCommand, Input: `{"cmd":"true"}`, Output: `{}`, Status: agent.ToolSuccess, IsClientSide: true},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			block := agent.Block{Kind: assistant.KindToolResult, Tool: &test.tool}
			plain := ansi.Strip(RenderBlock(block, 80, DefaultStyles(true), 0))
			if strings.Contains(plain, "(no output)") {
				t.Fatalf("exec rendering unexpectedly included no-output marker: %q", plain)
			}
			if test.absent != "" && !strings.Contains(plain, test.absent) {
				t.Fatalf("exec rendering = %q, want existing detail %q", plain, test.absent)
			}
		})
	}
}

func TestExecCommandPreservesSafeBoundedMultilineInvocation(t *testing.T) {
	command := "python3 - <<'PY'\r\n\timport json\r\nprint('long command line that must be truncated at narrow widths')\r\nline-4\r\nline-5\r\nline-6\r\nline-7\r\nline-8\r\nline-9\r\nline-10\r\nline-11\r\nline-12\r\nPY\x1b"
	input, err := json.Marshal(spec.ExecCommandInput{Cmd: command})
	if err != nil {
		t.Fatal(err)
	}
	block := agent.Block{Kind: assistant.KindToolResult, Tool: &agent.ToolBlock{
		Name: spec.ExecCommand, Input: string(input), Status: agent.ToolSuccess, IsClientSide: true,
	}}

	plain := ansi.Strip(RenderBlock(block, 32, DefaultStyles(true), 0))
	want := strings.Join([]string{
		"✓ Ran python3 - <<'PY' in .",
		"  │     import json",
		"  │ print('long command line th…",
		"  │ … +4 lines",
		"  │ line-8",
		"  │ line-9",
		"  │ line-10",
		"  │ line-11",
		"  │ line-12",
		"  │ PY␛",
	}, "\n")
	if plain != want {
		t.Fatalf("multiline exec rendering:\n%s\nwant:\n%s", plain, want)
	}
	if got := strings.Count(plain, "\n") + 1; got != execCommandMaxLines {
		t.Fatalf("multiline invocation used %d lines, want %d", got, execCommandMaxLines)
	}
	for _, row := range strings.Split(RenderBlock(block, 32, DefaultStyles(true), 0), "\n") {
		if got := ansi.StringWidth(row); got > 32 {
			t.Fatalf("row width = %d, want <= 32: %q", got, ansi.Strip(row))
		}
	}
}

func TestExecCommandHighlightsQuotedHeredocAsOneShellDocument(t *testing.T) {
	input, err := json.Marshal(spec.ExecCommandInput{Cmd: "python3 - <<'PY'\nimport json\npayload = {\"enabled\": True}\nprint(payload[\"enabled\"])\nPY"})
	if err != nil {
		t.Fatal(err)
	}
	block := agent.Block{Kind: assistant.KindToolResult, Tool: &agent.ToolBlock{
		Name: spec.ExecCommand, Input: string(input), Status: agent.ToolSuccess, IsClientSide: true,
	}}
	sty := DefaultStyles(true)
	sty.StatusSuccess = lipgloss.NewStyle()
	sty.ToolName = lipgloss.NewStyle()
	sty.ToolArgument = lipgloss.NewStyle()
	sty.ToolDetail = lipgloss.NewStyle()

	rows := strings.Split(RenderBlock(block, 80, sty, 0), "\n")
	if got, want := len(rows), 5; got != want {
		t.Fatalf("rendered %d rows, want %d", got, want)
	}
	if !strings.ContainsRune(rows[0], '\x1b') {
		t.Fatalf("exec header was not syntax highlighted: %q", rows[0])
	}
	var heredocStyle string
	for i, row := range rows[1:] {
		start := strings.Index(row, "\x1b[")
		if start < 0 {
			t.Fatalf("heredoc row %d was not highlighted: %q", i+1, row)
		}
		end := strings.Index(row[start:], "m")
		if end < 0 {
			t.Fatalf("heredoc row %d has an incomplete style: %q", i+1, row)
		}
		style := row[start : start+end+1]
		if heredocStyle == "" {
			heredocStyle = style
		} else if style != heredocStyle {
			t.Errorf("heredoc row %d style = %q, want literal style %q", i+1, style, heredocStyle)
		}
	}
}

func TestExecCommandApprovalUsesSpecializedMultilineRenderer(t *testing.T) {
	input, err := json.Marshal(spec.ExecCommandInput{Cmd: "python3 - <<'PY'\r\nprint('hello')\r\nPY"})
	if err != nil {
		t.Fatal(err)
	}
	tool := &agent.ToolBlock{
		Name:         spec.ExecCommand,
		Input:        string(input),
		Status:       agent.ToolAwaitingApproval,
		IsClientSide: true,
		Approval: &agent.ApprovalPrompt{
			Detail: "cwd: /workspace · unsandboxed",
		},
	}
	sty := DefaultStyles(true)
	sty.ToolArgument = lipgloss.NewStyle()
	sty.ToolDetail = lipgloss.NewStyle()

	rendered, ok := approvalBody(tool, sty)
	if !ok {
		t.Fatal("exec_command did not select its approval renderer")
	}
	plain := ansi.Strip(rendered)
	if want := "python3 - <<'PY'\nprint('hello')\nPY\ncwd: /workspace · unsandboxed"; plain != want {
		t.Fatalf("exec approval rendering:\n%s\nwant:\n%s", plain, want)
	}
	if strings.Contains(plain, "␊") {
		t.Fatalf("exec approval exposed newline as a control picture: %q", plain)
	}
	if !strings.ContainsRune(rendered, '\x1b') {
		t.Fatalf("exec approval was not syntax highlighted: %q", rendered)
	}

	if rendered, ok := approvalBody(&agent.ToolBlock{Name: "other", Approval: &agent.ApprovalPrompt{Detail: "generic"}}, sty); ok || rendered != "" {
		t.Fatalf("generic tool selected specialized approval rendering: %q, %v", rendered, ok)
	}
}

// approvalBody renders tool's own approval body at width 80, if it has one.
func approvalBody(tool *agent.ToolBlock, sty Styles) (string, bool) {
	design := ApprovalOf(tool, sty)
	if design.Render == nil {
		return "", false
	}
	return design.Render(80), true
}

// An approval_request gating startBackgroundTask presents the task, and the
// call that starts it reads as an action on the task.
func TestBackgroundTaskApprovalAndCallPresentTheTask(t *testing.T) {
	args := `{"task":{"agent_id":"investigation","task_name":"Why 500s","payload":{
		"type":"general_investigation","description":"Error spike on checkout","tags":["service:checkout","env:prod"],
		"start_time":1792670400000,"end_time":1792679400000}}}`
	gate := func(name string) *agent.ToolBlock {
		return &agent.ToolBlock{
			Name: spec.ApprovalRequest, IsClientSide: true, Status: agent.ToolAwaitingApproval,
			Input:    fmt.Sprintf(`{"tool_name":%q,"tool_args":%s,"tool_call_id":"call-1"}`, name, args),
			Approval: &agent.ApprovalPrompt{Title: "Start it?", Detail: "tool: " + name},
		}
	}
	sty := DefaultStyles(true)
	sty.ToolDetail = lipgloss.NewStyle()

	design := ApprovalOf(gate(spec.StartBackgroundTask), sty)
	want := "Task: Why 500s\nInvestigate: Error spike on checkout\nScope: service:checkout, env:prod\n" +
		"Time window: 2026-10-22 12:00 UTC to 2026-10-22 14:30 UTC\nProgress and findings will appear in this conversation."
	if design.Title != "Start a Bits Investigation?" || design.Render == nil || ansi.Strip(design.Render(80)) != want {
		t.Fatalf("investigation approval = %+v", design)
	}
	if other := ApprovalOf(gate("deleteMonitor"), sty); other.Title != "" || other.Render != nil {
		t.Fatalf("another gated tool has the background task approval: %+v", other)
	}
	// The gate's row is the call it gates, not yet begun, and stays so once
	// the decision drops the prompt.
	decided := func(status agent.ToolStatus, title, output string) *agent.ToolBlock {
		tool := gate(spec.StartBackgroundTask)
		tool.Status, tool.Approval, tool.Title, tool.Output = status, nil, title, output
		return tool
	}
	for tool, want := range map[*agent.ToolBlock]string{
		gate(spec.StartBackgroundTask): "Start background task Why 500s · awaiting approval",
		decided(agent.ToolDenied, "Permission denied", "the user denied this action"): "Start background task Why 500s · denied",
		// Approved is not started: the server has yet to run the call.
		decided(agent.ToolSuccess, "Approved", "the write was approved"): "• Start background task Why 500s",
		// A rejected request keeps its reason.
		decided(agent.ToolError, "Invalid approval request", "the server approval request was invalid"): "the server approval request was invalid",
	} {
		row := agent.Block{ID: agent.BlockID{Scope: agent.ScopeTool, Key: "call-1"}, Kind: assistant.KindToolCall, Tool: tool}
		if got := ansi.Strip(RenderBlock(row, 120, DefaultStyles(true), 0)); !strings.Contains(got, want) {
			t.Errorf("gate row = %q, want %q", got, want)
		}
	}

	call := agent.Block{
		ID: agent.BlockID{Scope: agent.ScopeTool, Key: "call-1"}, Kind: assistant.KindToolCall, Complete: true,
		Tool: &agent.ToolBlock{Name: spec.StartBackgroundTask, Input: args, HasFinalInput: true, Status: agent.ToolSuccess},
	}
	if got := ansi.Strip(RenderBlock(call, 80, DefaultStyles(true), 0)); !strings.Contains(got, "Started background task Why 500s") {
		t.Fatalf("start call = %q", got)
	}
}

func TestToolRowsStayWithinWidth(t *testing.T) {
	blocks := []agent.Block{
		toolBlockOf(agent.ToolSuccess),
		{Kind: assistant.KindToolResult, Tool: &agent.ToolBlock{Name: spec.ExecCommand, Input: `{"cmd":"a very long command with many arguments","workdir":"a/long/workdir"}`, Output: `{"status":"success","stdout":"a very long output line that must wrap safely","stderr":""}`, Status: agent.ToolSuccess, IsClientSide: true}},
		{Kind: assistant.KindToolResult, Tool: &agent.ToolBlock{Name: spec.ExecCommand, Input: `{"cmd":"first line\nsecond very long command line with many arguments\nlast line"}`, Status: agent.ToolSuccess, IsClientSide: true}},
		{Kind: assistant.KindToolResult, Tool: &agent.ToolBlock{Name: "execute_code", Input: `{"code":"const logs = await listLogs({ query: \"service:checkout\" });\nreturn logs;","telemetry":{"intent":"List checkout logs"}}`, Output: `{"outcome":"success","value":{"message":"a very long value that must wrap safely"},"console":["[log] a long console line"]}`, Status: agent.ToolSuccess}},
	}
	for _, width := range []int{12, 24} {
		for _, block := range blocks {
			for _, row := range strings.Split(RenderBlock(block, width, DefaultStyles(true), 0), "\n") {
				if got := ansi.StringWidth(row); got > width {
					t.Errorf("row width = %d, want <= %d: %q", got, width, ansi.Strip(row))
				}
			}
		}
	}
}

func TestOnlyRunningToolAnimationDependsOnFrame(t *testing.T) {
	sty := DefaultStyles(true)
	running := toolBlockOf(agent.ToolRunning)
	if RenderBlock(running, 80, sty, 0) == RenderBlock(running, 80, sty, 4) {
		t.Fatal("running tool did not animate")
	}
	for _, status := range []agent.ToolStatus{agent.ToolAwaitingApproval, agent.ToolSuccess, agent.ToolError} {
		block := toolBlockOf(status)
		if RenderBlock(block, 80, sty, 0) != RenderBlock(block, 80, sty, 17) {
			t.Errorf("status %v changed with frame", status)
		}
	}
	flat := StylesFor(styles.Default(true).WithoutMotion())
	if RenderBlock(running, 80, flat, 0) != RenderBlock(running, 80, flat, 17) {
		t.Fatal("motion-disabled running tool changed with frame")
	}
}

func TestDeniedAndCancelledRenderDistinctOutcomes(t *testing.T) {
	for _, test := range []struct {
		name string
		set  func(*agent.ToolBlock)
		want string
	}{
		{"denied", func(tool *agent.ToolBlock) { tool.Status = agent.ToolDenied }, "• datadog.search_logs({\"query\":\"timeout\"}) · denied"},
		{"cancelled", func(tool *agent.ToolBlock) { tool.Status = agent.ToolCancelled }, "• datadog.search_logs({\"query\":\"timeout\"}) · stopped"},
	} {
		t.Run(test.name, func(t *testing.T) {
			block := toolBlockOf(agent.ToolError)
			test.set(block.Tool)
			got := ansi.Strip(RenderBlock(block, 100, DefaultStyles(true), 0))
			if !strings.Contains(got, test.want) || strings.Contains(got, "ok: 4 results") {
				t.Fatalf("rendering = %q, want %q without result body", got, test.want)
			}
		})
	}
}

func TestExecApprovalNeutralizesBidiReorderedCommand(t *testing.T) {
	input, err := json.Marshal(spec.ExecCommandInput{Cmd: "echo safe\u202E;rm -rf x"})
	if err != nil {
		t.Fatal(err)
	}
	tool := &agent.ToolBlock{
		Name:         spec.ExecCommand,
		Input:        string(input),
		Status:       agent.ToolAwaitingApproval,
		IsClientSide: true,
	}
	sty := DefaultStyles(true)
	sty.ToolArgument = lipgloss.NewStyle()
	sty.ToolDetail = lipgloss.NewStyle()

	rendered, ok := approvalBody(tool, sty)
	if !ok {
		t.Fatal("exec_command did not select its approval renderer")
	}
	plain := ansi.Strip(rendered)
	if !strings.Contains(plain, `echo safe\u202E;rm -rf x`) {
		t.Fatalf("bidi control was not neutralized in the approval rendering:\n%q", plain)
	}
	if strings.ContainsRune(plain, '\u202E') {
		t.Fatalf("approval rendering exposed a raw bidi control: %q", plain)
	}
}

func TestQuestionTranscriptRestoresAnswersWithoutLocalState(t *testing.T) {
	output, err := json.Marshal(spec.AskUserQuestionOutput{Success: true, Message: "Q: One?\nA: A\n\nQ: Two?\nA: Custom\n\nQ: Three?\nA: Last answer"})
	if err != nil {
		t.Fatal(err)
	}
	block := agent.Block{Kind: assistant.KindToolResult, Complete: true, Tool: &agent.ToolBlock{
		Name: spec.AskUserQuestion, IsClientSide: true, Status: agent.ToolSuccess,
		Input:  `{"questions":[{"question":"One?","options":[{"label":"A","description":""}]}]}`,
		Output: string(output),
	}}
	view := ansi.Strip(RenderBlock(block, 80, DefaultStyles(true), 0))
	for _, want := range []string{"One?", "Two?", "Three?", "Custom", "Last answer"} {
		if !strings.Contains(view, want) {
			t.Fatalf("restored transcript missing %q:\n%s", want, view)
		}
	}
	if strings.Contains(view, "awaiting approval") {
		t.Fatal("question displayed as permission approval")
	}
}

func TestUserPromptShowsItsContextAsChipsAbovePromptText(t *testing.T) {
	block := agent.Block{
		ID:       agent.BlockID{Scope: agent.ScopeLocal, Key: "1"},
		Role:     assistant.RoleUser,
		Kind:     assistant.KindText,
		Markdown: &assistant.MarkdownPayload{Content: "why is it spiking?"},
		Context: []assistant.ContextEntity{
			{Type: assistant.EntityService, ID: "checkout-api", Label: "checkout\x1b]52;c;Y2xpcA==\a\napi"},
			{Type: assistant.EntityImageURL, ID: "data:image/png;base64,AAAA"},
		},
	}
	rendered := RenderBlock(block, 80, DefaultStyles(true), 0)
	if strings.Contains(rendered, "\x1b]52") || strings.Contains(rendered, "\a") {
		t.Fatalf("chip rendered a terminal control: %q", rendered)
	}
	if strings.Contains(rendered, "data:image") {
		t.Fatalf("an image chip showed its data URL: %q", rendered)
	}
	lines := strings.Split(ansi.Strip(rendered), "\n")
	chips := slices.IndexFunc(lines, func(line string) bool {
		return strings.Contains(line, "checkout api service") && strings.Contains(line, "image")
	})
	prompt := slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, "› why is it spiking?") })
	if chips < 0 || prompt != chips+2 || strings.TrimSpace(lines[chips+1]) != "" {
		t.Fatalf("chips should sit one blank row above the prompt: %q", lines)
	}
	if strings.Contains(lines[chips], "×") {
		t.Fatalf("transcript chips are removable: %q", lines[chips])
	}
}

func TestManyContextChipsTakeOneTranscriptRow(t *testing.T) {
	var refs []assistant.ContextEntity
	for _, name := range []string{"checkout-api", "payments-api", "inventory", "shipping"} {
		refs = append(refs, assistant.ContextEntity{Type: assistant.EntityService, ID: name})
	}
	block := agent.Block{
		ID:       agent.BlockID{Scope: agent.ScopeLocal, Key: "1"},
		Role:     assistant.RoleUser,
		Kind:     assistant.KindText,
		Markdown: &assistant.MarkdownPayload{Content: "compare"},
		Context:  refs,
	}
	lines := strings.Split(ansi.Strip(RenderBlock(block, 50, DefaultStyles(true), 0)), "\n")
	prompt := slices.IndexFunc(lines, func(line string) bool { return strings.Contains(line, "› compare") })
	if prompt < 2 || !strings.Contains(lines[prompt-2], "more") || strings.Contains(strings.Join(lines[:prompt-2], ""), "Service") {
		t.Fatalf("context should fit one row ending in +N more: %q", lines)
	}
}

func TestSubagentToolSummaries(t *testing.T) {
	for _, test := range []struct {
		name, input, want string
		status            agent.ToolStatus
	}{
		{"spawn_agent", `{"prompt":"Investigate checkout errors"}`, "Starting subagent Investigate checkout errors", agent.ToolRunning},
		{"spawn_agent", `{"prompt":"Investigate checkout errors"}`, "Started subagent Investigate checkout errors", agent.ToolSuccess},
		{"wait_for_agents", `{"agent_ids":["a","b"],"mode":"all"}`, "Waiting for 2 subagents", agent.ToolRunning},
		{"wait_for_agents", `{"agent_ids":["a","b"],"mode":"any"}`, "Waiting for any of 2 subagents", agent.ToolRunning},
		{"send_agent_message", `{"agent_id":"a","message":"Check the logs"}`, "Sending message Check the logs", agent.ToolRunning},
	} {
		t.Run(test.want, func(t *testing.T) {
			block := agent.Block{Kind: assistant.KindToolCall, Tool: &agent.ToolBlock{Name: test.name, Input: test.input, Status: test.status}}
			got := ansi.Strip(RenderBlock(block, 100, DefaultStyles(true), 0))
			if !strings.Contains(got, test.want) || strings.Contains(got, test.input) {
				t.Fatalf("rendered %q, want readable summary %q", got, test.want)
			}
		})
	}
}

func TestHandoffToolSummary(t *testing.T) {
	for _, test := range []struct {
		input, want string
	}{
		{`{"reason":"Applying this fix needs your local repository."}`, "Continued in terminal Reason: Applying this fix needs your local repository."},
		{`{}`, "Continued in terminal"},
	} {
		block := agent.Block{Kind: assistant.KindToolCall, Tool: &agent.ToolBlock{Name: "bits_cli_handoff", IsClientSide: true, Input: test.input, Status: agent.ToolSuccess}}
		got := ansi.Strip(RenderBlock(block, 100, DefaultStyles(true), 0))
		if !strings.Contains(got, test.want) || strings.Contains(got, "bits_cli_handoff") {
			t.Fatalf("rendered %q, want %q", got, test.want)
		}
	}
}

func TestSubagentDecorationRequiresExactServerIdentity(t *testing.T) {
	for _, tool := range []*agent.ToolBlock{
		{Name: "spawn_agent", IsClientSide: true},
		{Name: "spawn_agent", Namespace: new("custom")},
	} {
		tool.Input, tool.Status = `{"prompt":"task"}`, agent.ToolRunning
		block := agent.Block{Kind: assistant.KindToolCall, Tool: tool}
		got := ansi.Strip(RenderBlock(block, 80, DefaultStyles(true), 0))
		if strings.Contains(got, "Starting subagent") || !strings.Contains(got, "spawn_agent(") {
			t.Fatalf("unrelated tool received subagent decoration: %q", got)
		}
	}
}

func serverView(tool *agent.ToolBlock, width int, disclosure disclosure) string {
	return ansi.Strip(renderPresentedTool(tool, classifyTool(tool), renderContext{width: width, sty: DefaultStyles(true), disclosure: disclosure}))
}

func TestServerToolTitleAndExactIdentity(t *testing.T) {
	for _, tc := range []struct {
		name   string
		tool   agent.ToolBlock
		want   string
		absent string
	}{
		{name: "server title", tool: agent.ToolBlock{Name: "unknown", Title: "Fetched checkout", Input: `{"id":"checkout"}`, Status: agent.ToolSuccess}, want: "✓ Fetched checkout", absent: `{"id"`},
		{name: "backend title", tool: agent.ToolBlock{Name: "search_datadog_logs", Title: "Searching checkout logs", Input: `{"query":"checkout"}`, Status: agent.ToolRunning}, want: "Searching checkout logs", absent: `{"query"`},
		{name: "missing title", tool: agent.ToolBlock{Name: "new_backend_tool", Namespace: new("vendor"), Input: `{"id":"checkout"}`, Status: agent.ToolSuccess}, want: `vendor.new_backend_tool({"id":"checkout"})`},
		{name: "client collision", tool: agent.ToolBlock{Name: "search_datadog_logs", IsClientSide: true, Title: "Must not use", Input: `{}`, Status: agent.ToolSuccess}, want: "search_datadog_logs({})", absent: "Must not use"},
		{name: "partial input", tool: agent.ToolBlock{Name: "new_backend_tool", Title: "Searching logs", InputPartial: `{"query":"check`, Status: agent.ToolRunning}, want: "Searching logs", absent: "check"},
		{name: "approval", tool: agent.ToolBlock{Name: "unknown", Title: "Update monitor", Status: agent.ToolAwaitingApproval}, want: "Update monitor · awaiting approval"},
		{name: "stopped", tool: agent.ToolBlock{Name: "unknown", Title: "Search logs", Status: agent.ToolCancelled}, want: "Search logs · stopped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := serverView(&tc.tool, 160, compactView)
			if !strings.Contains(got, tc.want) || (tc.absent != "" && strings.Contains(got, tc.absent)) {
				t.Fatalf("rendered %q, want %q without %q", got, tc.want, tc.absent)
			}
		})
	}
}

func TestServerDisclosurePreservesInputOutputAndDetail(t *testing.T) {
	tool := &agent.ToolBlock{Name: "search_datadog_logs", Title: "Searched logs", Input: `{"query":"checkout","limit":24}`, HasFinalInput: true, Detail: "Found **24** matching logs.", Output: `{"content":[{"type":"text","text":"raw result"}],"extra":true}`, Status: agent.ToolSuccess}
	full := serverView(tool, 100, fullView)
	for _, want := range []string{`"query": "checkout"`, "Found **24** matching logs.", "Tool: search_datadog_logs", "Input:", `"limit": 24`, "Output:", `"extra": true`, "raw result"} {
		if !strings.Contains(full, want) {
			t.Errorf("missing %q in:\n%s", want, full)
		}
	}
	compact := serverView(tool, 100, compactView)
	if strings.Contains(compact, "\n") || strings.Contains(compact, "raw result") {
		t.Fatalf("compact output leaked: %s", compact)
	}
	tool.Detail = ""
	full = serverView(tool, 100, fullView)
	if !strings.Contains(full, "raw result\n") || !strings.Contains(full, `"content": [`) {
		t.Fatalf("missing readable or original MCP output:\n%s", full)
	}
}

func TestServerOutputFormatsAndErrors(t *testing.T) {
	for _, tc := range []struct{ output, want string }{
		{`{"content":[{"type":"text","text":"first"},{"type":"image","data":"retained"},{"type":"text","text":"second"}]}`, "first\n\nsecond"},
		{`[{"type":"text","text":"array text"}]`, "array text"},
		{`{"content":"not an envelope"}`, ""},
		{`{"content":[{"type":"text","text":42}]}`, ""},
		{`broken JSON`, ""},
	} {
		if got := serverMCPText(tc.output); got != tc.want {
			t.Errorf("unwrap %s = %q, want %q", tc.output, got, tc.want)
		}
	}
	tool := &agent.ToolBlock{Name: "unknown", Title: "Search failed", Status: agent.ToolError, Output: `{"content":[{"type":"text","text":"Query timed out\nTry again"}]}`}
	if got := serverView(tool, 80, compactView); !strings.Contains(got, "Query timed out Try again") || strings.Count(got, "\n") != 1 {
		t.Fatalf("collapsed error: %s", got)
	}
	tool.Status = agent.ToolSuccess
	tool.Output = ""
	if got := serverView(tool, 80, fullView); !strings.Contains(got, "(no output)") {
		t.Fatalf("missing empty output: %s", got)
	}
	tool.Status = agent.ToolRunning
	tool.InputPartial = `{"query":"part`
	tool.InputPreviewTruncated = true
	if got := serverView(tool, 80, fullView); !strings.Contains(got, "Input (partial, truncated):") || strings.Contains(got, "(no output)") {
		t.Fatalf("streaming input: %s", got)
	}
	tool.HasFinalInput = true
	tool.Input = ""
	if got := serverView(tool, 80, fullView); strings.Contains(got, "partial") || !strings.Contains(got, "(no input)") {
		t.Fatalf("final empty input: %s", got)
	}
}

func TestServerRenderingSafeAtNarrowWidths(t *testing.T) {
	tool := &agent.ToolBlock{Name: "unknown", Title: "Hello\x1b[2J\nworld", Input: "\x1b[2Jinput", Detail: "detail\x1b[2J", Output: "output\x1b[2J", Status: agent.ToolError}
	for _, width := range []int{1, 4, 8, 20, 80} {
		for _, mode := range []disclosure{compactView, fullView} {
			got := serverView(tool, width, mode)
			if strings.Contains(got, "\x1b") {
				t.Fatalf("terminal control leaked: %q", got)
			}
			for _, line := range strings.Split(got, "\n") {
				if ansi.StringWidth(line) > width {
					t.Fatalf("width %d exceeded: %q", width, line)
				}
			}
		}
	}
}

func TestServerDisclosureDoesNotRepeatIdenticalDetail(t *testing.T) {
	tool := &agent.ToolBlock{Name: "unknown", Detail: "same result", Output: "same result", Status: agent.ToolSuccess}
	got := serverView(tool, 80, fullView)
	if strings.Count(got, "same result") != 1 || !strings.Contains(got, "Output:") {
		t.Fatalf("result should appear once, under Output:\n%s", got)
	}
	tool.Detail = "A useful explanation"
	got = serverView(tool, 80, fullView)
	if !strings.Contains(got, tool.Detail) || !strings.Contains(got, tool.Output) {
		t.Fatalf("distinct detail and output must remain available:\n%s", got)
	}
}

func TestCodeToolsShowScriptAndResult(t *testing.T) {
	const input = `{"code":"const total = await count();\nconsole.log(total);\nreturn { total };","telemetry":{"intent":"Count errors"}}`
	const result = `{"outcome":"success","success":true,"value":{"total":245},"console":["[log] 245"],"duration":"651ms","diagnostics":{"api_calls":{"total":1,"succeeded":1,"failed":0},"console_truncated":false}}`
	long := `{"code":"` + strings.Repeat(`const line = 1;\n`, 20) + `return \"last line\";"}`
	for _, tc := range []struct {
		name       string
		tool       agent.ToolBlock
		disclosure disclosure
		want       []string
		absent     []string
		maxRows    int
	}{
		{
			name:    "collapsed",
			tool:    agent.ToolBlock{Name: "execute_code", Input: input, Output: result, Status: agent.ToolSuccess},
			want:    []string{"✓ Ran code · Count errors"},
			maxRows: 1,
		},
		{
			name:       "expanded",
			tool:       agent.ToolBlock{Name: "execute_code", Input: input, Detail: "```javascript\nignored\n```", Output: result, Status: agent.ToolSuccess},
			disclosure: fullView,
			want:       []string{"│ const total = await count();", "│ return { total };", "└ [log] 245", `"total": 245`},
			// The server's Markdown detail and the result envelope stay out.
			absent: []string{"```", "ignored", `"outcome"`, "duration", "failed API"},
		},
		{
			name:       "expanded long script",
			tool:       agent.ToolBlock{Name: "execute_code", Input: long, Status: agent.ToolRunning},
			disclosure: fullView,
			want:       []string{"Running code", `│ return "last line";`},
			absent:     []string{"… +"},
			maxRows:    22,
		},
		{
			name:    "collapsed failed api calls",
			tool:    agent.ToolBlock{Name: "execute_code", Input: input, Output: `{"outcome":"partial","value":{"total":null},"diagnostics":{"api_calls":{"total":3,"succeeded":1,"failed":2}}}`, Status: agent.ToolSuccess},
			want:    []string{"Ran code · Count errors · 2 failed API calls"},
			maxRows: 1,
		},
		{
			// The server sets both flags when it caps the console; the value
			// is whole.
			name:       "console truncation",
			tool:       agent.ToolBlock{Name: "execute_code", Input: input, Output: `{"outcome":"success","value":{"total":1},"truncated":true,"diagnostics":{"console_truncated":true}}`, Status: agent.ToolSuccess},
			disclosure: fullView,
			want:       []string{`"total": 1`, "… console truncated"},
			absent:     []string{"result truncated", "result and"},
		},
		{
			name:       "sampled data",
			tool:       agent.ToolBlock{Name: "execute_code", Input: input, Output: `{"outcome":"success","value":{"error_rate":0.4},"diagnostics":{"sampled":{"operations":["v2.SpansApi.aggregateSpans"],"note":"These operations read indexed spans only."}}}`, Status: agent.ToolSuccess},
			disclosure: fullView,
			want:       []string{`"error_rate": 0.4`, "These operations read indexed spans only."},
			absent:     []string{"aggregateSpans"},
		},
		{
			name:    "collapsed script error",
			tool:    agent.ToolBlock{Name: "execute_code", Input: input, Output: `{"outcome":"failure","failure_code":"script_error","success":false,"error":"Error: boom"}`, Status: agent.ToolError},
			want:    []string{"✗ Code failed · Count errors"},
			maxRows: 1,
		},
		{
			name:       "script error",
			tool:       agent.ToolBlock{Name: "execute_code", Input: input, Output: `{"outcome":"failure","failure_code":"script_error","success":false,"error":"Error: boom\n    at script.js:1:7"}`, Status: agent.ToolError},
			disclosure: fullView,
			want:       []string{"└ Error: boom", "at script.js:1:7"},
		},
		{
			name:       "backend error text",
			tool:       agent.ToolBlock{Name: "execute_code", Input: input, Output: `{"description": "The tool raised an unknown error:\n''MCP server:datadog error''"}`, Status: agent.ToolError},
			disclosure: fullView,
			want:       []string{`└ {"description": "The tool raised an unknown error:`, "error''\"}"},
		},
		{
			// The multi-agent endpoint answers with no result.
			name:       "no result",
			tool:       agent.ToolBlock{Name: "execute_code", Input: input, Detail: "Tool call failed.", Status: agent.ToolError},
			disclosure: fullView,
			want:       []string{"✗ Code failed · Count errors", "│ return { total };"},
			absent:     []string{"(no output)", "Tool call failed."},
		},
		{
			name:       "streaming input",
			tool:       agent.ToolBlock{Name: "execute_code", Title: "Ran code", InputPartial: `{"code":"const total`, Status: agent.ToolRunning},
			disclosure: fullView,
			want:       []string{"Running code"},
			absent:     []string{"│", "const total"},
		},
		{
			name:       "catalog search",
			tool:       agent.ToolBlock{Name: "search_datadog_sdk", Input: `{"code":"return sdk.operations.length;"}`, Output: "412", Status: agent.ToolSuccess},
			disclosure: fullView,
			want:       []string{"✓ Searched Datadog SDK", "│ return sdk.operations.length;", "└ 412"},
		},
		{
			// A failed search answers with the backend's error text, which
			// must not render as the script's value.
			name:       "catalog search error",
			tool:       agent.ToolBlock{Name: "search_datadog_sdk", Input: `{"code":"return catalog;"}`, Output: `{"description": "The tool raised an unknown error: 'Code is required'"}`, Status: agent.ToolError},
			disclosure: fullView,
			want:       []string{"Datadog SDK search failed", `└ {"description": "The tool raised an unknown error: 'Code is required'"}`},
			absent:     []string{"└ {\n"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := serverView(&tc.tool, 80, tc.disclosure)
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("missing %q in:\n%s", want, got)
				}
			}
			for _, absent := range tc.absent {
				if strings.Contains(got, absent) {
					t.Errorf("unexpected %q in:\n%s", absent, got)
				}
			}
			if rows := strings.Count(got, "\n") + 1; tc.maxRows > 0 && rows > tc.maxRows {
				t.Errorf("rendered %d rows, want <= %d:\n%s", rows, tc.maxRows, got)
			}
		})
	}
}
