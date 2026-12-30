package agent

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tools/spec"
)

// maxToolInputPreviewBytes bounds the raw streamed argument retained in a
// transcript. The final tool-call metadata remains authoritative and is not
// subject to this preview-only limit.
const maxToolInputPreviewBytes = 256 << 10

// Transcript is the ordered set of aggregated conversation blocks with an id
// index for O(1) patching. It is the engine's headless, surface-agnostic view
// of a conversation: it folds streamed wire messages into blocks. Not safe for
// concurrent use; the engine serializes access.
type Transcript struct {
	blocks        []Block
	index         map[BlockID]int // id -> position in blocks
	accumulatorID BlockID
	accumulator   *strings.Builder // pointer-owned: Builder must not be copied after use
	userSeq       int              // monotonic id source for local user messages
	// openStream tracks the currently streaming (incomplete) text/reasoning
	openStream BlockID
	hasOpen    bool
	// run is the run changing the transcript, stamped on what it changes; 0
	// outside any run.
	run RunID
	// revFloor is the monotonic revision high-water mark carried across
	// supersede calls so a block omitted in one replay and reintroduced in a
	// later replay never reuses a revision a render cache already saw.
	revFloor int
	// inputPreviews are keyed by wire tool-call id because input deltas for
	// multiple calls can be interleaved. Builders are transcript-owned and are
	// never published through a Block snapshot.
	inputPreviews map[string]*toolInputPreview
}

type toolInputPreview struct {
	value     strings.Builder
	truncated bool
}

// NewTranscript returns an empty transcript.
func NewTranscript() *Transcript {
	return &Transcript{
		index:         map[BlockID]int{},
		inputPreviews: map[string]*toolInputPreview{},
	}
}

// Blocks returns the underlying slice. Callers must treat it as read-only.
func (t *Transcript) Blocks() []Block { return t.blocks }

func (t *Transcript) MarkAwaitingApproval(id string, prompt ApprovalPrompt) (Block, bool) {
	p := prompt
	return t.markTool(id, func(tool *ToolBlock) {
		tool.Status = ToolAwaitingApproval
		tool.Approval = &p
	})
}

func (t *Transcript) MarkToolRunning(id string) (Block, bool) {
	return t.markTool(id, func(tool *ToolBlock) {
		tool.Status = ToolRunning
		tool.Approval = nil
	})
}

// MarkToolClientSide records client identity inferred from the registered tool
// set when a provider omitted it from a streamed start event.
func (t *Transcript) MarkToolClientSide(id string) (Block, bool) {
	return t.markTool(id, func(tool *ToolBlock) {
		tool.IsClientSide = true
	})
}

// SetToolRenderState replaces the opaque local state carried by a tool block.
// markTool copies the ToolBlock before swapping it, preserving snapshots held
// by event consumers.
func (t *Transcript) SetToolRenderState(id string, state any) (Block, bool) {
	return t.markTool(id, func(tool *ToolBlock) {
		tool.RenderState = state
	})
}

func (t *Transcript) MarkToolExecuted(id string, result ToolResult) (Block, bool) {
	return t.markTool(id, func(tool *ToolBlock) {
		tool.Approval = nil
		switch {
		case result.Denied:
			tool.Status = ToolDenied
		case result.Cancelled:
			tool.Status = ToolCancelled
		case result.IsError:
			tool.Status = ToolError
		default:
			tool.Status = ToolSuccess
		}
		if result.Title != "" {
			tool.Title = result.Title
		}
		if result.Output != "" {
			tool.Output = result.Output
		}
		if result.Display != "" {
			tool.Detail = result.Display
		}
		if result.RenderState != nil {
			tool.RenderState = result.RenderState.State
		}
	})
}

func (t *Transcript) markTool(id string, mutate func(*ToolBlock)) (Block, bool) {
	i, ok := t.index[BlockID{Scope: ScopeTool, Key: id}]
	if !ok || t.blocks[i].Tool == nil {
		return Block{}, false
	}
	tool := *t.blocks[i].Tool
	mutate(&tool)
	t.blocks[i].Tool = &tool
	t.revise(i)
	return t.blocks[i], true
}

// AppendUser adds a user message with a locally generated unique id and returns
// the created block. User blocks are complete on creation (never streamed).
// Context is retained without copying; callers must not mutate its slice or
// any nested data after this call.
func (t *Transcript) AppendUser(text string, context []assistant.ContextEntity) Block {
	t.userSeq++
	b := Block{
		ID:       BlockID{Scope: ScopeLocal, Key: strconv.Itoa(t.userSeq)},
		Role:     assistant.RoleUser,
		Kind:     assistant.KindText,
		Markdown: &assistant.MarkdownPayload{Content: text},
		Complete: true,
		Context:  context,
	}
	b = t.push(b)
	t.closePrior(b)
	return b
}

// AppendMessage folds a wire message into the transcript and returns the block
// it created or updated, plus whether one was produced.
func (t *Transcript) AppendMessage(msg assistant.Message) (Block, bool) {
	b, ok := t.fold(msg)
	if ok {
		t.closePrior(b)
	}
	return b, ok
}

// fold routes a wire message to the mutator for its kind.
func (t *Transcript) fold(msg assistant.Message) (Block, bool) {
	switch kind := msg.Content.Kind(); kind {
	case assistant.KindText:
		if msg.IsError {
			return t.appendError(msg)
		}
		return t.appendMarkdown(msg)
	case assistant.KindReasoning:
		return t.appendReasoning(msg)
	case assistant.KindToolCall, assistant.KindToolResult:
		return t.upsertTool(msg)
	case assistant.KindDashboard:
		return t.appendPassthrough(msg, kind, func(b *Block) { b.Dashboard = msg.Content.Dashboard })
	case assistant.KindWidget:
		return t.appendPassthrough(msg, kind, func(b *Block) { b.Widget = msg.Content.Widget })
	case assistant.KindApp:
		// execute_code already renders natively as a tool block; its dataviz
		// MCP App wraps execution details in a web accordion that does not fit
		// the terminal.
		if msg.Content.App == nil || msg.Content.App.ToolName == spec.ServerExecuteCode.Name {
			return Block{}, false
		}
		return t.appendPassthrough(msg, kind, func(b *Block) { b.App = msg.Content.App })
	case assistant.KindProgress:
		return t.appendPassthrough(msg, kind, func(b *Block) { b.Progress = msg.Content.Progress })
	case assistant.KindMemory:
		if msg.Content.Memory == nil || len(msg.Content.Memory.Memories) == 0 {
			return Block{}, false
		}
		return t.appendPassthrough(msg, kind, func(b *Block) { b.Memory = msg.Content.Memory })
	case assistant.KindTurnMarker, assistant.KindStop, assistant.KindInternal, assistant.KindUnknown:
		// Control metadata, metadata-only history records, and content types
		// this client does not know are not conversation content it can show. A
		// bare label for a future type would only be noise until it is supported.
		return Block{}, false
	}
	return Block{}, false
}

// appendError folds a message reporting that the turn failed into a block of
// its own, apart from the answer.
func (t *Transcript) appendError(msg assistant.Message) (Block, bool) {
	if _, ok := t.index[BlockIDOf(msg)]; !ok && (msg.Content.Markdown == nil || msg.Content.Markdown.Content == "") {
		// An error without text still shows that the turn failed.
		msg.Content.Markdown = &assistant.MarkdownPayload{Content: msg.Err().Error()}
	}
	return t.appendMarkdown(msg)
}

// appendMarkdown appends a streamed answer-text fragment. Fragments sharing an
// id are concatenated into one block; the first creates an incomplete
// (streaming) block capturing the message's context.
func (t *Transcript) appendMarkdown(msg assistant.Message) (Block, bool) {
	p := msg.Content.Markdown
	if p == nil || p.Content == "" {
		return Block{}, false
	}
	id := BlockIDOf(msg)
	if i, ok := t.index[id]; ok {
		acc := t.accumulatorFor(id, t.blocks[i].Markdown.Content)
		_, _ = acc.WriteString(p.Content)
		t.blocks[i].Markdown = &assistant.MarkdownPayload{Content: acc.String()}
		t.blocks[i].Complete = false
		t.revise(i)
		return t.blocks[i], true
	}
	acc := t.accumulatorFor(id, "")
	_, _ = acc.WriteString(p.Content)
	b := Block{
		ID:        id,
		Role:      assistant.RoleOf(msg.Role),
		Kind:      assistant.KindText,
		MessageID: msg.MessageID,
		AgentID:   msg.AgentID,
		CreatedAt: msg.CreatedAt,
		Error:     msg.IsError,
		Markdown:  &assistant.MarkdownPayload{Content: acc.String()},
	}
	if b.Role == assistant.RoleUser {
		var sent []assistant.ContextEntity
		if json.Unmarshal(msg.ContextEntities, &sent) == nil {
			b.Context = sent
		}
	}
	return t.push(b), true
}

// appendReasoning appends a streamed thinking fragment. Like answer text the
// body is concatenated across fragments sharing an id, but reasoning keeps its
// own payload so the wire's Redacted flag and provider signature survive the
// fold rather than being flattened into plain text.
func (t *Transcript) appendReasoning(msg assistant.Message) (Block, bool) {
	p := msg.Content.Thinking
	if p == nil || (p.Content == "" && !p.Redacted) {
		return Block{}, false
	}
	id := BlockIDOf(msg)
	if i, ok := t.index[id]; ok {
		prev := t.blocks[i].Thinking
		acc := t.accumulatorFor(id, prev.Content)
		_, _ = acc.WriteString(p.Content)
		next := &assistant.ThinkingPayload{
			Content:          acc.String(),
			EncryptedContent: prev.EncryptedContent,
			Redacted:         prev.Redacted || p.Redacted,
		}
		if p.EncryptedContent != "" {
			next.EncryptedContent = p.EncryptedContent
		}
		t.blocks[i].Thinking = next
		t.blocks[i].Complete = false
		t.revise(i)
		return t.blocks[i], true
	}
	acc := t.accumulatorFor(id, "")
	_, _ = acc.WriteString(p.Content)
	b := Block{
		ID:        id,
		Role:      assistant.RoleOf(msg.Role),
		Kind:      assistant.KindReasoning,
		MessageID: msg.MessageID,
		AgentID:   msg.AgentID,
		CreatedAt: msg.CreatedAt,
		Thinking: &assistant.ThinkingPayload{
			Content:          acc.String(),
			EncryptedContent: p.EncryptedContent,
			Redacted:         p.Redacted,
		},
	}
	return t.push(b), true
}

// upsertTool creates a tool block on the call and merges the result into it.
func (t *Transcript) upsertTool(msg assistant.Message) (Block, bool) {
	tp := msg.Content.Tool
	if tp == nil {
		return Block{}, false
	}

	// Streamed input events are updates to a call started earlier. They must not
	// manufacture a block for an unknown or missing id: doing so would merge
	// malformed deltas into a shared empty-id block.
	switch msg.Content.Type {
	case assistant.ContentToolCallStarted:
		if tp.ToolCallID == "" {
			return Block{}, false
		}
	case assistant.ContentToolCallInputDelta:
		if tp.ToolCallID == "" {
			return Block{}, false
		}
		if _, ok := t.index[BlockID{Scope: ScopeTool, Key: tp.ToolCallID}]; !ok {
			return Block{}, false
		}
		if _, ok := t.inputPreviews[tp.ToolCallID]; !ok {
			return Block{}, false
		}
	}

	id := BlockIDOf(msg)
	tc := ToolBlockOf(msg.Content.Tool)
	clientSide, sided := toolSide(msg)
	if sided {
		tc.IsClientSide = clientSide
	}
	if i, ok := t.index[id]; ok {
		// Merge into a copy of the current aggregate, then swap the pointer, so
		// a snapshot already sharing the old pointer is not mutated.
		merged := *t.blocks[i].Tool
		if tc.Name != "" {
			merged.Name = tc.Name
		}
		if tc.Namespace != nil {
			merged.Namespace = tc.Namespace
		}
		if hasFinalToolInput(msg) {
			merged.Input = tc.Input
			merged.HasFinalInput = true
			merged.InputPartial = ""
			merged.InputPreviewTruncated = false
		}
		if msg.Content.Type == assistant.ContentClientToolCall {
			// A fresh client_tool_call reusing an existing tool_call_id (such as
			// a reissued mcp_tool_error after Retry) starts pending with fresh
			// metadata rather than keeping a previous result's status or output.
			if merged.invocation == 0 || merged.Status.IsTerminal() {
				merged.invocation++
			}
			merged.Status = ToolRunning
			merged.Output = ""
			merged.Approval = nil
			merged.Title = tc.Title
			merged.Detail = tc.Detail
		} else {
			if tc.Output != "" {
				merged.Output = tc.Output
			}
			if tc.Title != "" {
				merged.Title = tc.Title
			}
			if tc.Detail != "" {
				merged.Detail = tc.Detail
			}
			switch merged.Status {
			case ToolDenied, ToolCancelled:
				// Wire statuses cannot represent these local outcomes. Preserve them
				// when an echoed response supplies only a generic error status.
			case ToolUnknown, ToolRunning, ToolAwaitingApproval, ToolSuccess, ToolError:
				if tc.Status != ToolUnknown {
					merged.Status = tc.Status
				}
			}
		}
		if sided {
			merged.IsClientSide = clientSide
		}
		if msg.Content.Type == assistant.ContentToolCallStarted {
			// A repeated started event resets no already-received input; it only
			// refreshes the identifying metadata.
			if preview := t.inputPreviews[tp.ToolCallID]; preview != nil {
				merged.InputPartial = preview.value.String()
				merged.InputPreviewTruncated = preview.truncated
			}
		}
		if msg.Content.Type == assistant.ContentToolCallInputDelta {
			t.inputToolPreview(&merged, tp.ToolCallID, tp.PartialJSON)
		}
		t.blocks[i].Tool = &merged
		t.revise(i)
		if hasFinalToolInput(msg) || msg.Content.Type == assistant.ContentToolResponse || msg.Content.Type == assistant.ContentClientToolResponse {
			delete(t.inputPreviews, tp.ToolCallID)
		}
		return t.blocks[i], true
	}

	// Only a started event initializes the per-call preview accumulator. A
	// normal final call can still create a block for backwards compatibility
	// with streams that do not advertise streamed input.
	if msg.Content.Type == assistant.ContentClientToolCall {
		tc.invocation = 1
	}
	if msg.Content.Type == assistant.ContentToolCallStarted {
		t.inputPreviews[tp.ToolCallID] = &toolInputPreview{}
	}
	if tc.Status == ToolUnknown {
		tc.Status = ToolRunning
	}
	if hasFinalToolInput(msg) {
		tc.HasFinalInput = true
	}
	if msg.Content.Type == assistant.ContentToolCallStarted {
		t.inputToolPreview(&tc, tp.ToolCallID, "")
	}
	b := Block{
		ID:        id,
		Role:      assistant.RoleAssistant,
		Kind:      assistant.KindToolCall,
		MessageID: msg.MessageID,
		AgentID:   msg.AgentID,
		CreatedAt: msg.CreatedAt,
		Tool:      &tc,
		Complete:  true,
	}
	b = t.push(b)
	if hasFinalToolInput(msg) {
		delete(t.inputPreviews, tp.ToolCallID)
	}
	return b, true
}

func hasFinalToolInput(msg assistant.Message) bool {
	if msg.Content.Tool == nil || msg.Content.Tool.Metadata == nil {
		return false
	}
	switch msg.Content.Type {
	case assistant.ContentToolCall, assistant.ContentClientToolCall:
		return true
	case assistant.ContentToolResponse, assistant.ContentClientToolResponse:
		// A result repeats its call's input, if any.
		return msg.Content.Tool.Metadata.Input != ""
	default:
		return false
	}
}

// toolSide reports whether msg says its call runs on the client, if it says.
// The latest call or result decides, since an approval_request gate shares its
// server call's id: the gate's messages are client-side, then the server's
// result makes the block the server call again. Only tool_call_started carries
// the wire is_client_side field; the other types imply it, which also covers
// replayed history, which never passes through the engine fold.
func toolSide(msg assistant.Message) (clientSide, ok bool) {
	switch msg.Content.Type {
	case assistant.ContentToolCall, assistant.ContentToolResponse:
		return false, true
	case assistant.ContentClientToolCall, assistant.ContentClientToolResponse:
		return true, true
	case assistant.ContentToolCallStarted:
		return msg.Content.Tool.IsClientSide, msg.Content.Tool.HasClientSide
	default:
		return false, false
	}
}

func (t *Transcript) inputToolPreview(tool *ToolBlock, id, delta string) {
	preview := t.inputPreviews[id]
	if preview == nil {
		preview = &toolInputPreview{}
		t.inputPreviews[id] = preview
	}
	if !preview.truncated && delta != "" {
		remaining := maxToolInputPreviewBytes - preview.value.Len()
		if remaining <= 0 {
			preview.truncated = true
		} else if len(delta) > remaining {
			_, _ = preview.value.WriteString(delta[:remaining])
			preview.truncated = true
		} else {
			_, _ = preview.value.WriteString(delta)
		}
	}
	tool.InputPartial = preview.value.String()
	tool.InputPreviewTruncated = preview.truncated
}

// appendPassthrough upserts a non-streamed block whose payload the block layer
// carries verbatim from the wire (widget, dashboard, progress).
func (t *Transcript) appendPassthrough(msg assistant.Message, kind assistant.ContentKind, set func(*Block)) (Block, bool) {
	id := BlockIDOf(msg)
	if i, ok := t.index[id]; ok {
		set(&t.blocks[i])
		t.revise(i)
		return t.blocks[i], true
	}
	b := Block{
		ID:        id,
		Role:      assistant.RoleOf(msg.Role),
		Kind:      kind,
		MessageID: msg.MessageID,
		AgentID:   msg.AgentID,
		CreatedAt: msg.CreatedAt,
		Complete:  true,
	}
	set(&b)
	return t.push(b), true
}

// closePrior implements block-scoped completion. It optimistically assumes a
// streamed text/reasoning block is done once a fragment lands on a different
// block id.
//
// Assistant API does not forward thinking start/complete events.
func (t *Transcript) closePrior(b Block) {
	if t.hasOpen && t.openStream != b.ID {
		priorID := t.openStream
		if i, ok := t.index[priorID]; ok && !t.blocks[i].Complete {
			t.blocks[i].Complete = true
			t.revise(i)
		}
		t.releaseAccumulator(priorID)
		t.hasOpen = false
	}
	if !b.Complete {
		t.openStream = b.ID
		t.hasOpen = true
	}
}

// FinalizeAll marks every still-open block complete; called at turn end as the
// backstop for the last open block (typically the answer text, which has no
// status glyph). Mid-turn blocks are already closed incrementally by
// closePrior, so this normally only touches that trailing block. It reports
// whether the transcript changed.
func (t *Transcript) FinalizeAll() bool {
	finalized := false
	if t.hasOpen {
		id := t.openStream
		if i, ok := t.index[id]; ok && !t.blocks[i].Complete {
			t.blocks[i].Complete = true
			t.revise(i)
			finalized = true
		}
		t.releaseAccumulator(id)
	}
	t.hasOpen = false
	return finalized
}

func (t *Transcript) accumulatorFor(id BlockID, existing string) *strings.Builder {
	if t.accumulator != nil && t.accumulatorID == id {
		return t.accumulator
	}
	acc := &strings.Builder{}
	if existing != "" {
		_, _ = acc.WriteString(existing)
	}
	t.accumulatorID = id
	t.accumulator = acc
	return acc
}

func (t *Transcript) releaseAccumulator(id BlockID) {
	if t.accumulator != nil && t.accumulatorID == id {
		t.accumulatorID = BlockID{}
		t.accumulator = nil
	}
}

// adopt records that the current run takes over the tool call id, which it
// did not create, before changing it.
func (t *Transcript) adopt(id string) {
	if i, ok := t.index[BlockID{Scope: ScopeTool, Key: id}]; ok {
		t.revise(i)
	}
}

// supersede makes t, which replaces prev, newer than it: new or changed blocks
// start at revisions above prev's high-water mark, while unchanged blocks keep
// their prior revision so render caches keyed by block id and revision stay warm.
func (t *Transcript) supersede(prev *Transcript) {
	base := prev.revFloor
	for _, b := range prev.blocks {
		base = max(base, b.Rev+1)
	}
	t.revFloor = base
	for i := range t.blocks {
		if idx, ok := prev.index[t.blocks[i].ID]; ok && t.blocks[i].contentEqual(prev.blocks[idx]) {
			t.blocks[i].Rev = prev.blocks[idx].Rev
			continue
		}
		t.blocks[i].Rev += base
		t.revFloor = max(t.revFloor, t.blocks[i].Rev+1)
	}
}

// revise records a change to the block at i.
func (t *Transcript) revise(i int) {
	t.blocks[i].Rev = max(t.blocks[i].Rev+1, t.revFloor)
	t.blocks[i].Run = t.run
}

func (t *Transcript) push(b Block) Block {
	// Mutators upsert by id before reaching push, so a duplicate is a programmer
	// error, not bad input; fail loudly.
	if _, ok := t.index[b.ID]; ok {
		panic("agent: push of duplicate block id " + b.ID.String())
	}
	b.Run = t.run
	if b.Rev < t.revFloor {
		b.Rev = t.revFloor
	}
	t.index[b.ID] = len(t.blocks)
	t.blocks = append(t.blocks, b)
	return b
}

// preserveLocalOutcomes carries forward local-only transcript semantics when
// replacing a transcript from server history:
//   - Completed local tool executions whose wire response never reached the
//     server (when server history still shows the call as non-terminal).
//   - ToolDenied / ToolCancelled (wire responses only carry a generic error,
//     never overwriting an explicit persisted ToolSuccess).
//   - Live IsError turn error blocks (history does not carry the Error flag and
//     may omit unpersisted turn error messages).
//
// Returns the set of tool call IDs whose local terminal results were carried
// forward over an unanswered server call so the caller can drop them from
// pending continuation.
func (t *Transcript) preserveLocalOutcomes(prev *Transcript, localRemap map[BlockID]BlockID) map[string]bool {
	var resolved map[string]bool
	for i, prevBlock := range prev.blocks {
		if prevBlock.Error {
			if idx, ok := t.index[prevBlock.ID]; ok {
				t.blocks[idx].Error = true
			} else if idx, ok := t.findPersistedErrorCopy(prevBlock); ok {
				t.blocks[idx].Error = true
				if localRemap != nil {
					localRemap[prevBlock.ID] = t.blocks[idx].ID
				}
			} else {
				var after BlockID
				if i > 0 {
					after = prev.blocks[i-1].ID
					if to, remapped := localRemap[after]; remapped {
						after = to
					}
				}
				t.insertAfter(after, prevBlock)
			}
		}
		if prevBlock.Tool == nil {
			continue
		}
		idx, ok := t.index[prevBlock.ID]
		if !ok || t.blocks[idx].Tool == nil {
			continue
		}
		// Never carry restore-only synthetic cancellations over server history
		// (whether still unanswered or later answered/denied in the browser).
		if isSyntheticInterrupt(prevBlock.Tool) {
			continue
		}
		if prevBlock.Tool.Status.IsTerminal() && !t.blocks[idx].Tool.Status.IsTerminal() {
			tool := *prevBlock.Tool
			t.blocks[idx].Tool = &tool
			if resolved == nil {
				resolved = make(map[string]bool)
			}
			resolved[prevBlock.ID.Key] = true
			continue
		}
		status := prevBlock.Tool.Status
		keepStatus := prevBlock.Tool.IsClientSide && (status == ToolDenied || status == ToolCancelled) && t.blocks[idx].Tool.Status != ToolSuccess
		keepRender := prevBlock.Tool.RenderState != nil && t.blocks[idx].Tool.RenderState == nil
		if keepStatus || keepRender {
			tool := *t.blocks[idx].Tool
			if keepStatus {
				tool.Status = status
			}
			if keepRender {
				tool.RenderState = prevBlock.Tool.RenderState
			}
			t.blocks[idx].Tool = &tool
		}
	}
	return resolved
}

// findPersistedErrorCopy locates the history block corresponding to a live
// IsError block whose BlockIDOf carried the "#error" suffix while persisted
// history omitted IsError.
func (t *Transcript) findPersistedErrorCopy(prevBlock Block) (int, bool) {
	baseKey, hadSuffix := strings.CutSuffix(prevBlock.ID.Key, "#error")
	if !hadSuffix || prevBlock.Markdown == nil {
		return 0, false
	}
	idx, ok := t.index[BlockID{Scope: prevBlock.ID.Scope, Key: baseKey, Kind: prevBlock.ID.Kind}]
	if !ok || t.blocks[idx].Markdown == nil || t.blocks[idx].Markdown.Content != prevBlock.Markdown.Content {
		return 0, false
	}
	return idx, true
}

// matchPersistedUserAfter returns the ID of the first unclaimed persisted user
// block after id after that matches candidate in both text and attached context
// entities, skipping intervening prompts from other clients. When after is
// non-zero and absent from t, it declines to match so an unanchored prompt is
// never falsely deduplicated against an earlier turn.
//
// NOTE: The backend has no client-generated prompt idempotency ID, so if a
// failed send is later matched by an unclaimed identical prompt (same text and
// context entities), history cannot distinguish it from a persisted copy of the
// failed attempt.
func (t *Transcript) matchPersistedUserAfter(after BlockID, candidate Block, claimed map[BlockID]bool) (BlockID, bool) {
	if candidate.Markdown == nil {
		return BlockID{}, false
	}
	start := 0
	if after != (BlockID{}) {
		idx, ok := t.index[after]
		if !ok {
			return BlockID{}, false
		}
		start = idx + 1
	}
	for _, b := range t.blocks[start:] {
		if b.Role != assistant.RoleUser || b.ID.Scope == ScopeLocal || claimed[b.ID] {
			continue
		}
		if b.Markdown != nil && b.Markdown.Content == candidate.Markdown.Content && equalContextEntities(b.Context, candidate.Context) {
			claimed[b.ID] = true
			return b.ID, true
		}
	}
	return BlockID{}, false
}

// matchLocalUserBlocks pairs each ScopeLocal user block in prev (skipping any
// ID in exclude) with the next unmatched persisted user block in next that has
// identical text and context entities. When next contains more matching copies
// of a prompt than prev (e.g., another client sent an identical prompt), those
// ambiguous copies are left unmapped rather than attaching notices to the wrong
// turn.
func matchLocalUserBlocks(prev, next []Block, exclude map[BlockID]bool) map[BlockID]BlockID {
	hasLocal := false
	for _, pb := range prev {
		if pb.Role == assistant.RoleUser && pb.ID.Scope == ScopeLocal && pb.Markdown != nil && !exclude[pb.ID] {
			hasLocal = true
			break
		}
	}
	if !hasLocal {
		return map[BlockID]BlockID{}
	}
	var prevUsers, nextUsers []Block
	for _, pb := range prev {
		if pb.Role == assistant.RoleUser && pb.Markdown != nil && !exclude[pb.ID] {
			prevUsers = append(prevUsers, pb)
		}
	}
	for _, nb := range next {
		if nb.Role == assistant.RoleUser && nb.Markdown != nil {
			nextUsers = append(nextUsers, nb)
		}
	}
	remap := map[BlockID]BlockID{}
	nextIdx := 0
	for _, pb := range prevUsers {
		prevCount := countMatchingUsers(prevUsers, pb)
		nextCount := countMatchingUsers(nextUsers, pb)
		for j := nextIdx; j < len(nextUsers); j++ {
			nb := nextUsers[j]
			if nb.Markdown.Content == pb.Markdown.Content && equalContextEntities(nb.Context, pb.Context) {
				if pb.ID.Scope == ScopeLocal && nb.ID != pb.ID && prevCount == nextCount {
					remap[pb.ID] = nb.ID
				}
				nextIdx = j + 1
				break
			}
		}
	}
	return remap
}

func countMatchingUsers(blocks []Block, target Block) int {
	n := 0
	for _, b := range blocks {
		if b.Markdown.Content == target.Markdown.Content && equalContextEntities(b.Context, target.Context) {
			n++
		}
	}
	return n
}

// insertAfter inserts b right after the block with id after (at index 0 when
// after is zero, or at the tail when after is absent), rebuilding the index.
func (t *Transcript) insertAfter(after BlockID, b Block) {
	if _, ok := t.index[b.ID]; ok {
		panic("agent: insert of duplicate block id " + b.ID.String())
	}
	pos := len(t.blocks)
	if after == (BlockID{}) {
		pos = 0
	} else if idx, ok := t.index[after]; ok {
		pos = idx + 1
	}
	b.Run = t.run
	t.blocks = append(t.blocks, Block{})
	copy(t.blocks[pos+1:], t.blocks[pos:])
	t.blocks[pos] = b
	for i := pos; i < len(t.blocks); i++ {
		t.index[t.blocks[i].ID] = i
	}
}
