package tui

import (
	"context"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tools"
	"github.com/datadog-labs/bits-cli/internal/tools/spec"
)

const mcpActionCallInput = `{"tool_name":"atlassian__create_jira_issue","tool_args":{"summary":"Bug"},"tool_call_id":"action-0","error_content":[{"type":"text","text":"{\"api_error\":{\"type\":\"user_access\",\"login_url\":\"https://auth.atlassian.com/authorize\",\"message\":\"Sign in to Atlassian\"}}"}]}`

type mcpActionBackend struct {
	t           *testing.T
	input       string
	detail      string
	reissueOnce bool
	calls       int
	responses   []assistant.ClientToolResponse
	definitions []assistant.ClientTool
}

func (b *mcpActionBackend) Send(_ context.Context, message any, opts assistant.SendOptions, emit func(assistant.AssistantResponse) error) (string, error) {
	b.calls++
	if b.calls == 1 || (b.reissueOnce && b.calls == 2) {
		if b.calls == 1 {
			b.definitions = opts.ClientTools
		}
		in := b.input
		if in == "" {
			in = mcpActionCallInput
		}
		content := assistant.ToolCallContent("action-0", spec.MCPToolError, in)
		content.Type = assistant.ContentClientToolCall
		content.Tool.Title = "Action Required"
		if b.detail != "" {
			content.Tool.Detail = &assistant.MarkdownPayload{Content: b.detail}
		}
		var response assistant.AssistantResponse
		response.Data.Attributes.StructuredMessage = assistant.AssistantMessage("msg-0", content)
		return "conversation-1", emit(response)
	}
	var ok bool
	b.responses, ok = message.([]assistant.ClientToolResponse)
	if !ok {
		b.t.Errorf("follow-up has type %T", message)
	}
	var response assistant.AssistantResponse
	response.Data.Attributes.StructuredMessage = assistant.AssistantMessage("answer", assistant.TextContent("Done."))
	return "conversation-1", emit(response)
}

func TestMCPActionPromptOpensBrowserAndRetriesEvenInSkipPermissions(t *testing.T) {
	backend := &mcpActionBackend{t: t}
	host := tools.NewUI()
	set, err := agent.NewToolSet(tools.NewMCPToolErrorTool(host, ""))
	if err != nil {
		t.Fatal(err)
	}
	var openedURLs []string
	m := New(Config{
		Engine: agent.New(backend, agent.Config{PermissionsMode: agent.ModeSkipPermissions}),
		Tools:  set,
		ToolUI: host,
		OpenURL: func(_ context.Context, target string) error {
			openedURLs = append(openedURLs, target)
			return nil
		},
	})
	m.Update(tea.WindowSizeMsg{Width: 90, Height: 28})
	setConversationInput(m, "Create a Jira issue")
	_, _ = m.submit()
	t.Cleanup(func() {
		if m.op.run != 0 {
			m.cancelOperation()
			drainConversationRemote(t, m)
		}
	})

	for m.shown == nil {
		pumpToolUI(t, m)
	}
	view := ansi.Strip(m.View().Content)
	for _, want := range []string{"Action Required", "atlassian__create_jira_issue", "Sign in to Atlassian", "Open in browser", "Retry", "Cancel"} {
		if !strings.Contains(view, want) {
			t.Fatalf("view missing %q:\n%s", want, view)
		}
	}

	// First Enter activates "Open in browser" and moves focus to "Retry".
	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("Open in browser returned nil tea.Cmd")
	}
	msg := cmd()
	m.Update(msg)
	if len(openedURLs) != 1 || openedURLs[0] != "https://auth.atlassian.com/authorize" {
		t.Fatalf("openedURLs = %q, want login_url", openedURLs)
	}
	if m.shown == nil {
		t.Fatal("prompt closed after Open in browser; expected it to remain open for Retry")
	}

	// Second Enter activates "Retry" and completes the tool call with status=success.
	_, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	drainConversationRemote(t, m)

	if len(backend.definitions) != 0 {
		t.Fatalf("mcp_tool_error leaked into client_tools: %+v", backend.definitions)
	}
	if len(backend.responses) != 1 {
		t.Fatalf("responses = %+v, want 1", backend.responses)
	}
	if got := backend.responses[0]; got.Status != assistant.ToolStatusSuccess || got.Title != "Action Completed" || got.Metadata.Output != "{}" {
		t.Fatalf("response = %+v, want success Action Completed", got)
	}
}

func TestMCPActionPromptEscCancels(t *testing.T) {
	backend := &mcpActionBackend{t: t}
	host := tools.NewUI()
	set, err := agent.NewToolSet(tools.NewMCPToolErrorTool(host, ""))
	if err != nil {
		t.Fatal(err)
	}
	m := New(Config{
		Engine: agent.New(backend, agent.Config{PermissionsMode: agent.ModeManual}),
		Tools:  set,
		ToolUI: host,
	})
	m.Update(tea.WindowSizeMsg{Width: 90, Height: 28})
	setConversationInput(m, "Create a Jira issue")
	_, _ = m.submit()
	t.Cleanup(func() {
		if m.op.run != 0 {
			m.cancelOperation()
			drainConversationRemote(t, m)
		}
	})

	for m.shown == nil {
		pumpToolUI(t, m)
	}
	_, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	drainConversationRemote(t, m)

	if len(backend.responses) != 1 {
		t.Fatalf("responses = %+v, want 1", backend.responses)
	}
	if got := backend.responses[0]; got.Status != assistant.ToolStatusError || got.Title != "Action Failed" {
		t.Fatalf("response = %+v, want error Action Failed", got)
	}
}

func TestMCPActionPromptStaysUsableWithLongURLAndNarrowWidth(t *testing.T) {
	longURL := "https://auth.atlassian.com/authorize?client_id=abc&state=" + strings.Repeat("x", 600)
	longInput := `{"tool_name":"atlassian__create_jira_issue","tool_args":{},"tool_call_id":"action-0","error_content":[{"type":"text","text":"{\"api_error\":{\"type\":\"user_access\",\"login_url\":\"` + longURL + `\",\"message\":\"Sign in to Atlassian\"}}"}]}`
	backend := &mcpActionBackend{t: t, input: longInput}
	host := tools.NewUI()
	set, err := agent.NewToolSet(tools.NewMCPToolErrorTool(host, ""))
	if err != nil {
		t.Fatal(err)
	}
	var opened []string
	m := New(Config{
		Engine: agent.New(backend, agent.Config{PermissionsMode: agent.ModeManual}),
		Tools:  set,
		ToolUI: host,
		OpenURL: func(_ context.Context, target string) error {
			opened = append(opened, target)
			return nil
		},
	})
	// Short 80x15 terminal with 600-char OAuth URL must stay interactive, not collapse.
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 15})
	setConversationInput(m, "Create a Jira issue")
	_, _ = m.submit()
	t.Cleanup(func() {
		if m.op.run != 0 {
			m.cancelOperation()
			drainConversationRemote(t, m)
		}
	})
	for m.shown == nil {
		pumpToolUI(t, m)
	}
	view80 := ansi.Strip(m.View().Content)
	if strings.Contains(view80, "Resize terminal to continue") {
		t.Fatalf("80x15 collapsed with long URL:\n%s", view80)
	}
	// At narrow 30-col width, buttons wrap onto two rows instead of dropping Open.
	m.Update(tea.WindowSizeMsg{Width: 30, Height: 20})
	view30 := ansi.Strip(m.View().Content)
	if strings.Contains(view30, "Resize terminal to continue") {
		t.Fatalf("30-col view collapsed even though wrapped buttons fit:\n%s", view30)
	}
	for _, want := range []string{"auth.atlassian.com", "Open", "Retry", "Cancel"} {
		if !strings.Contains(view30, want) {
			t.Fatalf("30-col view missing %q:\n%s", want, view30)
		}
	}
	// Enter opens the full untruncated OAuth URL, then Enter retries.
	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd == nil {
		t.Fatal("Open returned nil tea.Cmd")
	}
	m.Update(cmd())
	if len(opened) != 1 || opened[0] != longURL {
		t.Fatalf("opened = %q, want full 600-char URL", opened)
	}
	_, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	drainConversationRemote(t, m)
	if len(backend.responses) != 1 || backend.responses[0].Status != assistant.ToolStatusSuccess {
		t.Fatalf("responses = %+v, want success after retry", backend.responses)
	}
}

func TestMCPActionPromptShowsReasonAndResetsWhenReissued(t *testing.T) {
	codeInput := `{"tool_name":"code_sandbox__create_session","tool_args":{},"tool_call_id":"action-0","error_content":[{"type":"text","text":"{\"api_error\":{\"type\":\"USER_ACCESS\",\"error_data\":{\"code_name\":\"USER_NOT_CONNECTED\"}}}"}]}`
	backend := &mcpActionBackend{t: t, input: codeInput, detail: "Connect GitHub to access private repos.", reissueOnce: true}
	host := tools.NewUI()
	set, err := agent.NewToolSet(tools.NewMCPToolErrorTool(host, ""))
	if err != nil {
		t.Fatal(err)
	}
	m := New(Config{
		Engine: agent.New(backend, agent.Config{PermissionsMode: agent.ModeManual}),
		Tools:  set,
		ToolUI: host,
	})
	m.Update(tea.WindowSizeMsg{Width: 90, Height: 34})
	setConversationInput(m, "Open sandbox")
	_, _ = m.submit()
	t.Cleanup(func() {
		if m.op.run != 0 {
			m.cancelOperation()
			drainConversationRemote(t, m)
		}
	})

	for m.shown == nil {
		pumpToolUI(t, m)
	}
	view1 := ansi.Strip(m.View().Content)
	if !strings.Contains(view1, "Connect GitHub to access private repos.") {
		t.Fatalf("prompt missing server display_content bound to ToolCall:\n%s", view1)
	}
	// First Retry causes the backend to reissue mcp_tool_error with the same ID.
	_, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	pending := func() bool {
		for _, b := range m.state.Blocks {
			if b.Tool != nil && b.ToolCallID() == "action-0" {
				return b.Tool.Status == agent.ToolRunning && b.Tool.Output == ""
			}
		}
		return false
	}
	for m.shown == nil || !pending() {
		pumpToolUI(t, m)
	}
	view2 := ansi.Strip(m.View().Content)
	if strings.Contains(view2, "Action completed") {
		t.Fatalf("reissued mcp_tool_error still showed prior Action completed state:\n%s", view2)
	}
	if !strings.Contains(view2, "Action required code_sandbox__create_session") {
		t.Fatalf("reissued mcp_tool_error not shown as pending:\n%s", view2)
	}
	_, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	drainConversationRemote(t, m)
}
