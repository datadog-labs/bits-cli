package tools

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/tools/spec"
)

const testMCPActionInput = `{"tool_name":"atlassian__atlassian_user_info","tool_args":{},"tool_call_id":"call-1","error_content":[{"type":"text","text":"{\"api_error\":{\"type\":\"user_access\",\"login_url\":\"https://auth.atlassian.com/authorize\",\"message\":\"Connect Atlassian\"}}"}]}`

func TestMCPToolErrorToolIsHidden(t *testing.T) {
	set, err := agent.NewToolSet(NewMCPToolErrorTool(nil, ""))
	if err != nil {
		t.Fatal(err)
	}
	if defs := set.Definitions(); len(defs) != 0 {
		t.Fatalf("Definitions() = %+v, want hidden from client_tools", defs)
	}
	if !set.Has(spec.MCPToolError) {
		t.Fatal("tool set does not register mcp_tool_error")
	}
}

func TestMCPToolErrorHeadlessReportsDetails(t *testing.T) {
	set, err := agent.NewToolSet(NewMCPToolErrorTool(nil, "https://app.datadoghq.com"))
	if err != nil {
		t.Fatal(err)
	}
	result, err := set.Run(context.Background(), agent.ToolCall{
		ID:    "call-1",
		Name:  spec.MCPToolError,
		Input: testMCPActionInput,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.IsError || result.Title != "Action Failed" {
		t.Fatalf("result = %+v, want Action Failed error", result)
	}
	var payload struct {
		Error     string `json:"error"`
		ErrorType string `json:"error_type"`
		Code      string `json:"code"`
		LoginURL  string `json:"login_url"`
	}
	if err := json.Unmarshal([]byte(result.Output), &payload); err != nil {
		t.Fatalf("unmarshal output %q: %v", result.Output, err)
	}
	if payload.Error != "Connect Atlassian" || payload.ErrorType != "user_access" || payload.LoginURL != "https://auth.atlassian.com/authorize" {
		t.Fatalf("output payload = %+v, want message, error_type, and login_url", payload)
	}

	// Structured access code with server Detail and relative login_url preserves
	// both server instructions and the resolved Datadog URL.
	codeInput := `{"tool_name":"code_sandbox__create_session","tool_args":{},"tool_call_id":"call-2","error_content":[{"type":"text","text":"{\"api_error\":{\"type\":\"USER_ACCESS\",\"error_data\":{\"code_name\":\"USER_NOT_CONNECTED\",\"gitlab_details\":{\"login_url\":\"/integrations/gitlab/oauth/start\"}}}}"}]}`
	codeResult, err := set.Run(context.Background(), agent.ToolCall{
		ID:     "call-2",
		Name:   spec.MCPToolError,
		Input:  codeInput,
		Detail: "Connect GitLab to access private repositories.",
	})
	if err != nil {
		t.Fatal(err)
	}
	payload = struct {
		Error     string `json:"error"`
		ErrorType string `json:"error_type"`
		Code      string `json:"code"`
		LoginURL  string `json:"login_url"`
	}{}
	if err := json.Unmarshal([]byte(codeResult.Output), &payload); err != nil {
		t.Fatalf("unmarshal code output %q: %v", codeResult.Output, err)
	}
	if payload.Error != "Connect GitLab to access private repositories." || payload.Code != "USER_NOT_CONNECTED" || payload.ErrorType != "user_access" || payload.LoginURL != "https://app.datadoghq.com/integrations/gitlab/oauth/start" {
		t.Fatalf("code payload = %+v, want server detail, code, and resolved login_url", payload)
	}
}

func TestMCPToolErrorInteractiveDecisions(t *testing.T) {
	for _, tc := range []struct {
		name      string
		decision  spec.MCPActionDecision
		wantErr   bool
		wantTitle string
		wantOut   string
	}{
		{name: "retry", decision: spec.MCPActionRetry, wantErr: false, wantTitle: "Action Completed", wantOut: "{}"},
		{name: "cancel", decision: spec.MCPActionCancel, wantErr: true, wantTitle: "Action Failed", wantOut: `{"error":"Action cancelled by user"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ui := NewUI()
			set, err := agent.NewToolSet(NewMCPToolErrorTool(ui, ""))
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan agent.ToolResult, 1)
			go func() {
				res, runErr := set.Run(context.Background(), agent.ToolCall{
					ID:    "call-1",
					Name:  spec.MCPToolError,
					Input: testMCPActionInput,
				})
				if runErr != nil {
					t.Errorf("Run error = %v", runErr)
				}
				done <- res
			}()
			req := <-ui.Requests()
			req.Respond(tc.decision, nil)
			got := <-done
			if got.IsError != tc.wantErr || got.Title != tc.wantTitle || got.Output != tc.wantOut {
				t.Fatalf("result = %+v, want {IsError:%v Title:%q Output:%q}", got, tc.wantErr, tc.wantTitle, tc.wantOut)
			}
		})
	}
}

func TestMCPToolErrorRejectsMismatchedCallIDWithoutPrompting(t *testing.T) {
	ui := NewUI()
	set, err := agent.NewToolSet(NewMCPToolErrorTool(ui, ""))
	if err != nil {
		t.Fatal(err)
	}
	res, err := set.Run(context.Background(), agent.ToolCall{
		ID:    "different-id",
		Name:  spec.MCPToolError,
		Input: testMCPActionInput,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Fatalf("result = %+v, want error on mismatched tool_call_id", res)
	}
}
