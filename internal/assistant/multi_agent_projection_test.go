package assistant_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/assistant"
)

func TestMultiAgentProjectionPreservesTranscriptPayloads(t *testing.T) {
	const localOutput = `{"success":true,"answers":["yes"],"message":"Answered"}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Assistant-Multi-Agent-Run-ID", "run")
		w.Header().Set("X-Assistant-Conversation-ID", "conversation")
		w.Header().Set("X-Assistant-Multi-Agent-Root-Agent-ID", "root")
		w.Header().Set("Content-Type", "text/event-stream")
		for i, event := range []struct{ kind, body string }{
			{"model.response_started", `{}`},
			{"content.fragment_received", `{"fragment":"before "}`},
			{"tool.call_requested", `{"tool_call_id":"question","tool_name":"ask_user_question","tool_input":"{}","is_client_side":true}`},
			{"client_tool.batch_ready", `{"generation":1,"tool_call_ids":["question"]}`},
			{"tool.call_completed", `{"tool_call_id":"question","tool_name":"ask_user_question","status":"success","display_content":"Answered"}`},
			{"content.dashboard_generated", `{"dashboard_content":{"title":"first"}}`},
			{"content.dashboard_generated", `{"dashboard_content":{"title":"second"}}`},
			{"content.widget_generated", `{"widget_type":"timeseries","widget_content":{"type":"timeseries","title":"CPU"}}`},
			{"content.widget_generated", `{"widget_type":"toplist","widget_content":{"type":"toplist","title":"Errors"}}`},
			{"content.fragment_received", `{"fragment":"after"}`},
			{"run.terminal", `{"outcome":"completed"}`},
		} {
			_, _ = fmt.Fprintf(w, "data: {\"conversation_id\":\"conversation\",\"run_id\":\"run\",\"agent_id\":\"root\",\"sequence\":%d,\"type\":%q,\"event\":%s}\n\n", i+1, event.kind, event.body)
		}
	}))
	defer server.Close()
	transcript := agent.NewTranscript()
	backend := assistant.NewMultiAgentClient(&assistant.Client{BaseURL: server.URL, HTTPClient: server.Client()})
	err := backend.Stream(context.Background(), "question", assistant.SendOptions{}, func(response assistant.AssistantResponse) error {
		message := response.Data.Attributes.StructuredMessage
		transcript.AppendMessage(message)
		if message.Content.Type == assistant.ContentClientToolCall {
			transcript.MarkToolExecuted(message.Content.Tool.ToolCallID, agent.ToolResult{Output: localOutput, Display: "Answered"})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var dashboards []string
	var text string
	blocks := transcript.Blocks()
	for _, block := range blocks {
		if block.Tool != nil && (block.Tool.Output != localOutput || block.Tool.Detail != "Answered" || !block.Tool.IsClientSide) {
			t.Errorf("local result changed: %+v", block.Tool)
		}
		if block.Dashboard != nil {
			dashboards = append(dashboards, block.Dashboard.Title)
		}
		if block.Markdown != nil {
			text += block.Markdown.Content
		}
	}
	// Expect 1 text block + 1 tool block + 2 dashboard blocks; widget_generated events are ignored.
	if len(blocks) != 4 {
		t.Errorf("block count = %d, want 4: %+v", len(blocks), blocks)
	}
	if fmt.Sprint(dashboards) != "[first second]" {
		t.Errorf("dashboards lost: %v", dashboards)
	}
	if text != "before after" {
		t.Errorf("streamed text = %q", text)
	}
}
