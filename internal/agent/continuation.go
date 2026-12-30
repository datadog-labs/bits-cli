package agent

import (
	"context"
	"strings"

	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tools/spec"
)

// CanResumeTools requires every unanswered call to opt into replay. A mixed
// batch must not silently re-execute a file write, command, or approval gate.
func (e *Engine) CanResumeTools(tools *ToolSet) bool {
	return get(e, func() bool { return e.canResumeTools(tools) })
}

func (e *Engine) canResumeTools(tools *ToolSet) bool {
	if len(e.continuation) == 0 || tools == nil {
		return false
	}
	for _, call := range e.continuation {
		if call.Tool == nil || call.Tool.Metadata == nil || !tools.tools[call.Tool.Metadata.Name].resumable {
			return false
		}
	}
	return true
}

// SettleRestoredTools marks unfinished calls that cannot resume as cancelled
// in the local transcript, leaving conversation history unchanged, and
// publishes the state if a block changed. Unanswered server approval_request
// gates still in continuation are marked ToolAwaitingApproval with Approval nil
// (browser-only) instead of Interrupted. It does nothing while an operation is
// active.
func (e *Engine) SettleRestoredTools(tools *ToolSet) {
	_ = e.idle(func() error {
		if e.settleRestoredTools(tools) {
			e.publish()
		}
		return nil
	})
}

func (e *Engine) settleRestoredTools(tools *ToolSet) bool {
	resuming := map[string]bool{}
	if e.canResumeTools(tools) {
		for _, call := range e.continuation {
			resuming[call.Tool.ToolCallID] = true
		}
	}
	pendingCalls := map[string]bool{}
	for _, call := range e.continuation {
		if call.Tool != nil && call.Tool.ToolCallID != "" {
			pendingCalls[call.Tool.ToolCallID] = true
		}
	}
	changed := false
	for _, block := range e.transcript.Blocks() {
		if block.Tool == nil || block.Tool.Name != spec.ApprovalRequest || block.Tool.Status.IsTerminal() || !pendingCalls[block.ID.Key] {
			continue
		}
		resuming[block.ID.Key] = true
		if block.Tool.Status != ToolAwaitingApproval {
			if _, updated := e.transcript.markTool(block.ID.Key, func(tool *ToolBlock) {
				tool.Status = ToolAwaitingApproval
				tool.Approval = nil
			}); updated {
				changed = true
			}
		}
	}
	if e.transcript.settleTools(resuming) {
		changed = true
	}
	return changed
}

// settleTools interrupts unfinished tools except those selected for replay.
func (t *Transcript) settleTools(resuming map[string]bool) bool {
	changed := false
	for _, block := range t.Blocks() {
		tool := block.Tool
		if tool == nil || resuming[block.ID.Key] || tool.Status.IsTerminal() {
			continue
		}
		if _, updated := t.MarkToolExecuted(block.ID.Key, interruptedResult()); updated {
			changed = true
		}
	}
	return changed
}

const (
	interruptedToolTitle  = "Interrupted"
	interruptedToolOutput = "the session ended before this call was answered"
)

// interruptedResult answers a call nobody ran or decided on.
func interruptedResult() ToolResult {
	return ToolResult{Title: interruptedToolTitle, Output: interruptedToolOutput, IsError: true, Cancelled: true}
}

func isSyntheticInterrupt(tool *ToolBlock) bool {
	return tool != nil && tool.Status == ToolCancelled && tool.Title == interruptedToolTitle && tool.Output == interruptedToolOutput
}

// ResumePendingTools starts a run that restores safe handlers and sends their
// responses on the original conversation, as StartTurn does for a new turn.
func (e *Engine) ResumePendingTools(ctx context.Context, in TurnInput) (RunID, error) {
	return e.startTurn(ctx, in, true)
}

// continuationFromHistory returns the client tool calls left unanswered by the
// last user turn.
func continuationFromHistory(messages []assistant.Message) []assistant.Content {
	var pending []assistant.Content
	for _, message := range messages {
		if taskIDOf(message) != "" {
			// A background task's messages are its own: they neither answer
			// nor end the conversation's pending calls.
			continue
		}
		content := message.Content
		kind := content.Kind()
		if kind == assistant.KindTurnMarker || kind == assistant.KindInternal || strings.TrimSpace(content.Type) == "" {
			continue
		}
		if kind == assistant.KindStop {
			pending = nil
			continue
		}
		if message.Role == "user" && kind != assistant.KindToolResult {
			pending = nil
		}
		if content.Tool == nil || content.Tool.ToolCallID == "" {
			continue
		}
		switch content.Type {
		case assistant.ContentClientToolCall:
			// A repeated final call updates the same pending entry.
			found := false
			for i, call := range pending {
				if call.Tool.ToolCallID == content.Tool.ToolCallID {
					pending[i], found = content, true
					break
				}
			}
			if !found {
				pending = append(pending, content)
			}
		case assistant.ContentClientToolResponse, assistant.ContentToolResponse:
			for i, call := range pending {
				if call.Tool.ToolCallID == content.Tool.ToolCallID {
					pending = append(pending[:i], pending[i+1:]...)
					break
				}
			}
		}
	}
	return pending
}
