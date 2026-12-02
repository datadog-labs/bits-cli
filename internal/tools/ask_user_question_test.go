package tools

import (
	"context"
	"strings"
	"testing"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/agent/env"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	exectool "github.com/datadog-labs/bits-cli/internal/tools/exec"
	"github.com/datadog-labs/bits-cli/internal/tools/spec"
	"github.com/datadog-labs/bits-cli/internal/workspace"
)

const validQuestion = `{"questions":[{"question":"Which?","options":[{"label":"A","description":"Option A"}]}]}`

type headlessQuestionBackend struct {
	t        *testing.T
	calls    int
	response assistant.ClientToolResponse
}

func (b *headlessQuestionBackend) Send(_ context.Context, message any, opts assistant.SendOptions, emit func(assistant.AssistantResponse) error) (string, error) {
	b.calls++
	for _, def := range opts.ClientTools {
		if def.Name == spec.AskUserQuestion {
			b.t.Error("headless advertised ask_user_question")
		}
	}
	if b.calls == 1 {
		content := assistant.ToolCallContent("question", spec.AskUserQuestion, validQuestion)
		content.Type = assistant.ContentClientToolCall
		var response assistant.AssistantResponse
		response.Data.Attributes.StructuredMessage = assistant.AssistantMessage("question", content)
		return "conversation", emit(response)
	}
	responses, ok := message.([]assistant.ClientToolResponse)
	if !ok || len(responses) != 1 {
		b.t.Errorf("unexpected responses: %v", message)
		return "conversation", nil
	}
	b.response = responses[0]
	return "conversation", nil
}

func TestHeadlessUnexpectedQuestionReturnsUnsupported(t *testing.T) {
	ws, err := workspace.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ws.Close() })
	set, err := agent.NewToolSet(NewClientTools(ws, exectool.NewExecService(ws.DefaultShellPath()))...)
	if err != nil {
		t.Fatal(err)
	}
	b := &headlessQuestionBackend{t: t}
	engine := agent.New(b, agent.Config{PermissionsMode: agent.ModeSkipPermissions})
	var last agent.Event
	for event := range startTurn(t, engine, t.Context(), agent.TurnInput{Message: "choose", Tools: set}) {
		last = event
	}
	if last.Kind != agent.EventDone {
		t.Fatalf("last event = %+v, want a completed turn", last)
	}
	if b.calls != 2 || b.response.Status != assistant.ToolStatusError || !strings.Contains(b.response.Metadata.Output, "no client tool named") {
		t.Fatalf("calls=%d response=%+v", b.calls, b.response)
	}
}

func TestQuestionMalformedArgumentsReturnErrorWithoutForm(t *testing.T) {
	// A nil UI panics if malformed arguments ever reach the form.
	tool := NewAskUserQuestionTool(nil)
	result, err := tool.Handler(t.Context(), agent.ToolCall{Name: spec.AskUserQuestion, Input: `{"questions":[]}`})
	if err != nil || !result.IsError || !strings.Contains(result.Output, "invalid ask_user_question arguments") {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

// A question restored from an earlier session is answered in this one, whose
// environment may differ: the answer carries this session's context, so a
// session without local access says so at once.
func TestRestoredQuestionAnswerCarriesThisSessionsContext(t *testing.T) {
	user := assistant.Message{MessageID: "user", Role: "user", Content: assistant.TextContent("pick one")}
	call := assistant.ToolCallContent("question-1", spec.AskUserQuestion, validQuestion)
	call.Type = assistant.ContentClientToolCall
	backend := &handoffBackend{history: []assistant.Message{user, assistant.AssistantMessage("call", call)}}
	ui := NewUI()
	set, err := agent.NewToolSet(NewAskUserQuestionTool(ui))
	if err != nil {
		t.Fatal(err)
	}
	engine := agent.New(backend, agent.Config{UserContext: env.UserContext(nil, "")})
	conversation, err := engine.LoadConversation(t.Context(), handoffConversation)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.InstallConversation(t.Context(), conversation); err != nil {
		t.Fatal(err)
	}
	go func() {
		request := <-ui.Requests()
		request.Respond(spec.QuestionAnswers{Answers: []string{"A"}}, nil)
	}()
	events, unsubscribe := engine.Subscribe()
	defer unsubscribe()
	run, err := engine.ResumePendingTools(t.Context(), agent.TurnInput{Tools: set, OnDeny: agent.DenyContinue})
	if err != nil {
		t.Fatal(err)
	}
	for ev := range agent.Follow(events, run) {
		if ev.Err != nil {
			t.Fatal(ev.Err)
		}
	}
	if len(backend.responses) != 1 || backend.responses[0].ToolCallID != "question-1" {
		t.Fatalf("responses = %+v", backend.responses)
	}
	if !strings.Contains(backend.context, "<local_access>off</local_access>") {
		t.Fatalf("answer context = %q, want this session's environment", backend.context)
	}
}
