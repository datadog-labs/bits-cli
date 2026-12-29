package spec

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// Tools the server defines and runs. The client only presents them or acts on
// their results, so each payload keeps just the fields the client reads.

const (
	Skill               = "Skill"
	StartBackgroundTask = "startBackgroundTask"
	// ApprovalRequest is the client call the server injects to gate a backend
	// write. It is never advertised in client_tools; the client answers it
	// from its own approval policy.
	ApprovalRequest = "approval_request"
	// MCPToolError is the client call the server injects when an MCP tool
	// fails with an actionable error (such as user OAuth). It is never
	// advertised in client_tools; answering success asks the server to retry.
	MCPToolError = "mcp_tool_error"
)

var (
	ClientMCPToolError     = Identity{ClientSide: true, Name: MCPToolError}
	ServerSkill            = Identity{Name: Skill}
	ServerSpawnAgent       = Identity{Name: "spawn_agent"}
	ServerSendAgentMessage = Identity{Name: "send_agent_message"}
	ServerWaitForAgents    = Identity{Name: "wait_for_agents"}
	// ServerStartBackgroundTask starts server work that reports into the
	// conversation after the turn; its result names the task.
	ServerStartBackgroundTask = Identity{Name: StartBackgroundTask}
	// ServerExecuteCode runs a JavaScript script against the Datadog API on
	// the Datadog MCP server; ServerSearchDatadogSDK runs one against its API
	// catalog.
	ServerExecuteCode      = Identity{Name: "execute_code"}
	ServerSearchDatadogSDK = Identity{Name: "search_datadog_sdk"}
	// ServerSuggestFollowUps offers prompts the user may send next. It
	// returns nothing the client reads; its input is the suggestions.
	ServerSuggestFollowUps = Identity{Name: "suggest_follow_ups"}
)

// ApprovalRequestInput names the server call an approval_request asks to
// approve.
type ApprovalRequestInput struct {
	ToolName        string         `json:"tool_name"`
	ToolArgs        map[string]any `json:"tool_args"`
	ToolCallID      string         `json:"tool_call_id"`
	ApprovalMessage string         `json:"approval_message"`
}

type SkillInput struct {
	SkillName string `json:"skill_name"`
}

type SpawnAgentInput struct {
	Prompt string `json:"prompt"`
}

type SendAgentMessageInput struct {
	Message string `json:"message"`
}

// WaitForAgentsInput lists the subagents a call waits for. Mode is "any" when
// the first of them to finish ends the wait.
type WaitForAgentsInput struct {
	AgentIDs []string `json:"agent_ids"`
	Mode     string   `json:"mode"`
}

// StartBackgroundTaskInput is the task a startBackgroundTask call asks to
// start. Payload holds the fields an investigation may carry; times are Unix
// milliseconds.
type StartBackgroundTaskInput struct {
	Task struct {
		AgentID  string `json:"agent_id"`
		TaskName string `json:"task_name"`
		Payload  struct {
			Description      string   `json:"description"`
			Tags             []string `json:"tags"`
			MonitorID        *int64   `json:"monitor_id"`
			EventID          string   `json:"event_id"`
			EventTS          *int64   `json:"event_ts"`
			IncidentPublicID *int64   `json:"incident_public_id"`
			StartTime        *int64   `json:"start_time"`
			EndTime          *int64   `json:"end_time"`
		} `json:"payload"`
	} `json:"task"`
}

type StartBackgroundTaskOutput struct {
	TaskID string `json:"task_id"`
}

// CodeInput is the script an execute_code or search_datadog_sdk call runs.
// Telemetry is missing from the server's schema, but real calls carry it.
type CodeInput struct {
	Code      string `json:"code"`
	Telemetry struct {
		Intent string `json:"intent"`
	} `json:"telemetry"`
}

// ExecuteCodeOutput is an execute_code result. A search_datadog_sdk call
// answers with the script's value alone.
type ExecuteCodeOutput struct {
	Outcome string          `json:"outcome"`
	Value   json.RawMessage `json:"value"`
	Console []string        `json:"console"`
	Error   string          `json:"error"`
	// Truncated says the console was capped: the server fails a value too
	// large to return rather than cutting it.
	Truncated   bool `json:"truncated"`
	Diagnostics struct {
		APICalls struct {
			Failed int64 `json:"failed"`
		} `json:"api_calls"`
		// Sampled explains that the script read a retained subset of the
		// data, which its counts and ratios do not say.
		Sampled *struct {
			Note string `json:"note"`
		} `json:"sampled"`
	} `json:"diagnostics"`
}

type SuggestFollowUpsInput struct {
	Prompts []string `json:"prompts"`
}

// ParseFollowUps returns the prompts a suggest_follow_ups call offers,
// trimmed, without blank ones. Malformed input offers none.
func ParseFollowUps(raw string) []string {
	var in SuggestFollowUpsInput
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		return nil
	}
	prompts := in.Prompts[:0]
	for _, prompt := range in.Prompts {
		if prompt = strings.TrimSpace(prompt); prompt != "" {
			prompts = append(prompts, prompt)
		}
	}
	return prompts
}

// MCPActionDecision is the user's response to an mcp_tool_error prompt.
type MCPActionDecision string

const (
	MCPActionRetry  MCPActionDecision = "retry"
	MCPActionCancel MCPActionDecision = "cancel"
)

// MCPContentBlock is one content entry carried in an MCP tool error.
type MCPContentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// MCPToolErrorInput is the server-injected payload for an actionable MCP error.
type MCPToolErrorInput struct {
	ToolName     string            `json:"tool_name"`
	ToolArgs     map[string]any    `json:"tool_args"`
	ToolCallID   string            `json:"tool_call_id"`
	ErrorContent []MCPContentBlock `json:"error_content"`
}

// MCPToolErrorDetails holds the user-facing fields extracted from ErrorContent.
type MCPToolErrorDetails struct {
	ErrorType string
	Code      string
	LoginURL  string
	Message   string
}

// ParseMCPToolError decodes and validates an mcp_tool_error call input.
func ParseMCPToolError(raw string) (MCPToolErrorInput, error) {
	var in MCPToolErrorInput
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		return MCPToolErrorInput{}, fmt.Errorf("decode mcp_tool_error: %w", err)
	}
	if strings.TrimSpace(in.ToolName) == "" {
		return MCPToolErrorInput{}, errors.New("mcp_tool_error has no tool_name")
	}
	if strings.TrimSpace(in.ToolCallID) == "" {
		return MCPToolErrorInput{}, errors.New("mcp_tool_error has no tool_call_id")
	}
	return in, nil
}

// Details extracts the structured error type, safe HTTPS login URL, and
// human-readable message from ErrorContent.
func (in MCPToolErrorInput) Details() MCPToolErrorDetails {
	var details MCPToolErrorDetails
	var plain []string
	for _, block := range in.ErrorContent {
		if block.Type != "text" {
			continue
		}
		text := strings.TrimSpace(block.Text)
		if text == "" {
			continue
		}
		var payload struct {
			APIError *struct {
				Type        string `json:"type"`
				LoginURL    string `json:"login_url"`
				Message     string `json:"message"`
				Description string `json:"description"`
				ErrorData   *struct {
					CodeName         string                   `json:"code_name"`
					GitHubDetails    *mcpProviderErrorDetails `json:"github_details"`
					GitLabDetails    *mcpProviderErrorDetails `json:"gitlab_details"`
					AzDevOpsDetails  *mcpProviderErrorDetails `json:"azdevops_details"`
					BitbucketDetails *mcpProviderErrorDetails `json:"bitbucket_details"`
				} `json:"error_data"`
			} `json:"api_error"`
			LoginURL string `json:"login_url"`
			Message  string `json:"message"`
			Error    string `json:"error"`
		}
		if err := json.Unmarshal([]byte(text), &payload); err == nil && (payload.APIError != nil || payload.LoginURL != "" || payload.Message != "" || payload.Error != "") {
			if payload.APIError != nil {
				details.ErrorType = cmp.Or(details.ErrorType, strings.ToLower(strings.TrimSpace(payload.APIError.Type)))
				if payload.APIError.ErrorData != nil {
					ed := payload.APIError.ErrorData
					details.Code = cmp.Or(details.Code, strings.TrimSpace(ed.CodeName))
					for _, provider := range []*mcpProviderErrorDetails{ed.GitHubDetails, ed.GitLabDetails, ed.AzDevOpsDetails, ed.BitbucketDetails} {
						if provider == nil {
							continue
						}
						details.Code = cmp.Or(details.Code, strings.TrimSpace(provider.Failure))
						if details.LoginURL == "" {
							details.LoginURL = safeLoginURL(provider.LoginURL)
						}
					}
				}
				if details.LoginURL == "" {
					details.LoginURL = safeLoginURL(payload.APIError.LoginURL)
				}
				details.Message = cmp.Or(details.Message, strings.TrimSpace(payload.APIError.Message), strings.TrimSpace(payload.APIError.Description))
			}
			if details.LoginURL == "" {
				details.LoginURL = safeLoginURL(payload.LoginURL)
			}
			details.Message = cmp.Or(details.Message, strings.TrimSpace(payload.Message), strings.TrimSpace(payload.Error))
			continue
		}
		plain = append(plain, text)
	}
	if details.Message == "" && len(plain) > 0 {
		details.Message = strings.Join(plain, "\n")
	}
	return details
}

type mcpProviderErrorDetails struct {
	Failure  string `json:"failure"`
	LoginURL string `json:"login_url"`
}

// ResolveLoginURL returns an openable HTTPS login URL, resolving a Datadog
// root-relative path against webOrigin when one is known.
func (d MCPToolErrorDetails) ResolveLoginURL(webOrigin string) string {
	if d.LoginURL == "" {
		return ""
	}
	if strings.HasPrefix(d.LoginURL, "/") {
		origin := safeHTTPSOrigin(webOrigin)
		if origin == "" {
			return ""
		}
		return origin + d.LoginURL
	}
	return safeHTTPSURL(d.LoginURL)
}

func safeLoginURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "/") {
		if strings.HasPrefix(raw, "//") || strings.ContainsAny(raw, "\r\n\t ") {
			return ""
		}
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "" || u.Host != "" || u.User != nil {
			return ""
		}
		return raw
	}
	return safeHTTPSURL(raw)
}

func safeHTTPSOrigin(raw string) string {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return ""
	}
	return raw
}

func safeHTTPSURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" || u.User != nil {
		return ""
	}
	return raw
}
