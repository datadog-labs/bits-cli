package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tools/spec"
)

// NewMCPToolErrorTool handles the server-injected mcp_tool_error call emitted
// when an MCP tool fails with an actionable error (such as user OAuth). It is
// hidden from client_tools and carries no approval policy: permission grants
// cannot complete an external authentication or consent flow for the user.
// When ui is nil (noninteractive runs), it fails with the extracted reason and
// resolved login URL so the model can surface them to the user.
func NewMCPToolErrorTool(ui *UI, webOrigin string) agent.Tool {
	return agent.Tool{
		Resumable:       true,
		ContextOnResume: true,
		Hidden:          true,
		PromptOnly:      ui != nil,
		Definition: assistant.ClientTool{
			Name:        spec.MCPToolError,
			Description: "Server-injected prompt for actionable MCP tool errors.",
			InputSchema: map[string]any{"type": "object"},
		},
		Handler: func(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
			return handleMCPToolError(ctx, call, ui, webOrigin)
		},
	}
}

func handleMCPToolError(ctx context.Context, call agent.ToolCall, ui *UI, webOrigin string) (agent.ToolResult, error) {
	input, err := spec.ParseMCPToolError(call.Input)
	if err != nil {
		return mcpActionErrorResult(err.Error(), spec.MCPToolErrorDetails{}), nil
	}
	if input.ToolCallID != call.ID {
		return mcpActionErrorResult(fmt.Sprintf("mcp_tool_error tool_call_id %q does not match outer call id %q", input.ToolCallID, call.ID), spec.MCPToolErrorDetails{}), nil
	}
	details := input.Details()
	if ui == nil {
		if resolved := details.ResolveLoginURL(webOrigin); resolved != "" {
			details.LoginURL = resolved
		}
		msg := cmp.Or(strings.TrimSpace(call.Detail), details.Message)
		if msg == "" {
			switch {
			case details.Code != "":
				msg = fmt.Sprintf("interactive action required for %s (%s), unavailable in non-interactive mode", input.ToolName, details.Code)
			case details.ErrorType != "":
				msg = fmt.Sprintf("interactive action required for %s (%s), unavailable in non-interactive mode", input.ToolName, details.ErrorType)
			default:
				msg = fmt.Sprintf("interactive action required for %s, unavailable in non-interactive mode", input.ToolName)
			}
		}
		return mcpActionErrorResult(msg, details), nil
	}
	decision, err := Interact[spec.MCPActionDecision](ctx, ui, call)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return agent.ToolResult{Title: "Cancelled", Output: mcpActionErrorJSON("Action cancelled by user", spec.MCPToolErrorDetails{}), Display: "Action cancelled by user", IsError: true, Cancelled: true}, nil
		}
		return mcpActionErrorResult(err.Error(), spec.MCPToolErrorDetails{}), nil
	}
	switch decision {
	case spec.MCPActionRetry:
		return agent.ToolResult{Title: "Action Completed", Output: "{}"}, nil
	case spec.MCPActionCancel:
		return mcpActionErrorResult("Action cancelled by user", spec.MCPToolErrorDetails{}), nil
	}
	return mcpActionErrorResult("Action failed", spec.MCPToolErrorDetails{}), nil
}

func mcpActionErrorResult(message string, details spec.MCPToolErrorDetails) agent.ToolResult {
	return agent.ToolResult{
		Title:   "Action Failed",
		Output:  mcpActionErrorJSON(message, details),
		Display: message,
		IsError: true,
	}
}

func mcpActionErrorJSON(message string, details spec.MCPToolErrorDetails) string {
	payload := struct {
		Error     string `json:"error"`
		ErrorType string `json:"error_type,omitempty"`
		Code      string `json:"code,omitempty"`
		LoginURL  string `json:"login_url,omitempty"`
	}{Error: message, ErrorType: details.ErrorType, Code: details.Code, LoginURL: details.LoginURL}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return `{"error":"Action failed"}`
	}
	return string(encoded)
}
