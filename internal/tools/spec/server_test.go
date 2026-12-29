package spec

import (
	"slices"
	"testing"
)

func TestParseFollowUps(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want []string
	}{
		{raw: `{"prompts":["Summarize this dashboard","Check my monitors"]}`, want: []string{"Summarize this dashboard", "Check my monitors"}},
		{raw: `{"prompts":["  A  ","", " \n", "B"]}`, want: []string{"A", "B"}},
		// One malformed prompt makes the input malformed.
		{raw: `{"prompts":["A",1]}`},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			if got := ParseFollowUps(tc.raw); !slices.Equal(got, tc.want) {
				t.Fatalf("ParseFollowUps(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestParseMCPToolError(t *testing.T) {
	for _, tc := range []struct {
		name        string
		raw         string
		wantErr     bool
		wantTool    string
		wantType    string
		wantCode    string
		wantURL     string
		wantMessage string
	}{
		{
			name:        "api_error with oauth login url",
			raw:         `{"tool_name":"atlassian__create_jira_issue","tool_args":{"summary":"Test"},"tool_call_id":"call-1","error_content":[{"type":"text","text":"{\"api_error\":{\"type\":\"USER_ACCESS\",\"login_url\":\"https://auth.atlassian.com/authorize?client_id=1\",\"message\":\"Sign in to Atlassian\"}}"}]}`,
			wantTool:    "atlassian__create_jira_issue",
			wantType:    "user_access",
			wantURL:     "https://auth.atlassian.com/authorize?client_id=1",
			wantMessage: "Sign in to Atlassian",
		},
		{
			name:     "gitlab provider relative login url",
			raw:      `{"tool_name":"code_sandbox__create_session","tool_args":{},"tool_call_id":"call-gl","error_content":[{"type":"text","text":"{\"api_error\":{\"type\":\"USER_ACCESS\",\"error_data\":{\"code_name\":\"USER_NOT_CONNECTED\",\"gitlab_details\":{\"failure\":\"USER_NOT_CONNECTED\",\"login_url\":\"/integrations/gitlab/oauth/start?state=1\"}}}}"}]}`,
			wantTool: "code_sandbox__create_session",
			wantType: "user_access",
			wantCode: "USER_NOT_CONNECTED",
			wantURL:  "/integrations/gitlab/oauth/start?state=1",
		},
		{
			name:     "rejects protocol-relative login url",
			raw:      `{"tool_name":"code_sandbox__create_session","tool_args":{},"tool_call_id":"call-proto-rel","error_content":[{"type":"text","text":"{\"api_error\":{\"type\":\"USER_ACCESS\",\"error_data\":{\"gitlab_details\":{\"login_url\":\"//evil.example.com/auth\"}}}}"}]}`,
			wantTool: "code_sandbox__create_session",
			wantType: "user_access",
			wantURL:  "",
		},
		{
			name:        "rejects non-https login url",
			raw:         `{"tool_name":"create_session","tool_args":{},"tool_call_id":"call-2","error_content":[{"type":"text","text":"{\"api_error\":{\"type\":\"user_access\",\"login_url\":\"javascript:alert(1)\",\"message\":\"Connect GitHub\"}}"}]}`,
			wantTool:    "create_session",
			wantType:    "user_access",
			wantURL:     "",
			wantMessage: "Connect GitHub",
		},
		{
			name:     "rejects userinfo login url",
			raw:      `{"tool_name":"create_session","tool_args":{},"tool_call_id":"call-userinfo","error_content":[{"type":"text","text":"{\"api_error\":{\"type\":\"user_access\",\"login_url\":\"https://trusted.example.com@evil.example.com/auth\"}}"}]}`,
			wantTool: "create_session",
			wantType: "user_access",
			wantURL:  "",
		},
		{
			name:     "rejects http login url",
			raw:      `{"tool_name":"create_session","tool_args":{},"tool_call_id":"call-3","error_content":[{"type":"text","text":"{\"api_error\":{\"type\":\"user_access\",\"login_url\":\"http://example.com/login\"}}"}]}`,
			wantTool: "create_session",
			wantType: "user_access",
			wantURL:  "",
		},
		{
			name:        "plain text fallback",
			raw:         `{"tool_name":"create_session","tool_args":{},"tool_call_id":"call-4","error_content":[{"type":"text","text":"Authorize access"}]}`,
			wantTool:    "create_session",
			wantMessage: "Authorize access",
		},
		{
			name:    "missing tool_name",
			raw:     `{"tool_call_id":"call-5","error_content":[]}`,
			wantErr: true,
		},
		{
			name:    "missing tool_call_id",
			raw:     `{"tool_name":"create_session","error_content":[]}`,
			wantErr: true,
		},
		{
			name:    "invalid json",
			raw:     `{`,
			wantErr: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseMCPToolError(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseMCPToolError(%q) succeeded, want error", tc.raw)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseMCPToolError(%q) error = %v", tc.raw, err)
			}
			if got.ToolName != tc.wantTool {
				t.Errorf("ToolName = %q, want %q", got.ToolName, tc.wantTool)
			}
			details := got.Details()
			if details.ErrorType != tc.wantType || details.Code != tc.wantCode || details.LoginURL != tc.wantURL || details.Message != tc.wantMessage {
				t.Errorf("Details() = %+v, want {ErrorType:%q Code:%q LoginURL:%q Message:%q}", details, tc.wantType, tc.wantCode, tc.wantURL, tc.wantMessage)
			}
			if tc.name == "gitlab provider relative login url" {
				if resolved := details.ResolveLoginURL("https://app.datadoghq.com"); resolved != "https://app.datadoghq.com/integrations/gitlab/oauth/start?state=1" {
					t.Errorf("ResolveLoginURL() = %q, want resolved Datadog URL", resolved)
				}
				if resolved := details.ResolveLoginURL(""); resolved != "" {
					t.Errorf("ResolveLoginURL(empty) = %q, want empty", resolved)
				}
			}
		})
	}
}
