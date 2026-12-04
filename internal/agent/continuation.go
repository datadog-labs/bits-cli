package agent

import (
	"context"
	"strings"

	"github.com/datadog-labs/bits-cli/internal/assistant"
)

// canResumeTools requires every unanswered call to opt into replay. A mixed
// batch must not silently re-execute a file write, command, or approval gate.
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
// publishes the state if a block changed. It reports whether the loaded
// conversation has resumable pending calls; when not, idle watching starts
// if eligible. It does nothing while an operation is active.
func (e *Engine) SettleRestoredTools(tools *ToolSet) bool {
	return get(e, func() bool {
		if e.busy {
			return false
		}
		resumable := !e.readOnly && e.canResumeTools(tools)
		if e.settleRestoredTools(tools) {
			e.publish()
		}
		if !resumable && e.loadPending {
			e.loadPending = false
			e.startWatch()
		}
		return resumable
	})
}

func (e *Engine) settleRestoredTools(tools *ToolSet) bool {
	resuming := map[string]bool{}
	if e.canResumeTools(tools) {
		for _, call := range e.continuation {
			resuming[call.Tool.ToolCallID] = true
		}
	}
	settled := e.transcript.settleTools(resuming)
	for _, id := range settled {
		e.settled[id] = true
	}
	return len(settled) > 0
}

// settleTools interrupts unfinished tools except those selected for replay.
func (t *Transcript) settleTools(resuming map[string]bool) []BlockID {
	var settled []BlockID
	for _, block := range t.Blocks() {
		tool := block.Tool
		if tool == nil || resuming[block.ID.Key] || tool.Status.IsTerminal() {
			continue
		}
		if _, updated := t.MarkToolExecuted(block.ID.Key, interruptedResult()); updated {
			settled = append(settled, block.ID)
		}
	}
	return settled
}

// interruptedResult answers a call nobody ran or decided on.
func interruptedResult() ToolResult {
	return ToolResult{Title: "Interrupted", Output: "the session ended before this call was answered", IsError: true, Cancelled: true}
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
