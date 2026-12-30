package agent

import (
	"reflect"

	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tools/spec"
)

// BlockScope namespaces a BlockID so ids drawn from different sources can never
// collide.
type BlockScope int

const (
	ScopeLocal   BlockScope = iota // client-minted: user messages, which have no wire id
	ScopeMessage                   // keyed by Message.MessageID
	ScopeTool                      // keyed by ToolPayload.ToolCallID
	ScopeCopied                    // frozen block from the source conversation, keyed by its original BlockID.String()
)

// ToolStatus is the lifecycle state of a tool block.
type ToolStatus int

const (
	ToolUnknown ToolStatus = iota
	ToolRunning
	ToolAwaitingApproval
	ToolSuccess
	ToolError
	ToolCancelled
	ToolDenied
)

// IsTerminal reports whether the call has finished.
func (s ToolStatus) IsTerminal() bool {
	switch s {
	case ToolSuccess, ToolError, ToolCancelled, ToolDenied:
		return true
	case ToolUnknown, ToolRunning, ToolAwaitingApproval:
		return false
	}
	return false
}

// ToolStatusOf maps a wire tool_response status ("success" / "error", or
// "running") to a ToolStatus.
func ToolStatusOf(s string) ToolStatus {
	switch s {
	case "running":
		return ToolRunning
	case "success":
		return ToolSuccess
	case "error":
		return ToolError
	default:
		return ToolUnknown
	}
}

// ToolBlock is the aggregated state of a tool call and its result.
// Keep ToolBlock.equal updated when adding fields.
type ToolBlock struct {
	Name string
	// Namespace is the wire namespace. Together with Name and IsClientSide it
	// forms the exact identity used by presentation-only tool classification.
	// A nil namespace means the wire event did not provide one; a pointer to an
	// empty string explicitly clears a namespace from an earlier event.
	Namespace *string
	// Input is the authoritative, final tool argument. HasFinalInput indicates
	// that a final tool-call payload supplied it, including an intentionally
	// empty argument.
	Input         string
	HasFinalInput bool
	// InputPartial is the bounded prefix assembled from streamed input deltas.
	// It is kept separate from Input because the latter must remain complete for
	// tool execution while streamed previews must not retain unbounded data.
	InputPartial          string
	InputPreviewTruncated bool
	Output                string
	Status                ToolStatus
	Title                 string
	Detail                string
	// RenderState is opaque, process-local state for a presentation layer. It
	// is never sent to the backend or persisted in history.
	RenderState  any
	IsClientSide bool
	Approval     *ApprovalPrompt
	// invocation counts client_tool_call messages seen under this tool_call_id
	// so reconnect replay matches local terminal results to the exact invocation.
	invocation int
}

// Identity is the call's exact tool identity, which presentation keys on: a
// server tool that shares a client tool's name is not that tool.
func (t *ToolBlock) Identity() spec.Identity {
	namespace := ""
	if t.Namespace != nil {
		namespace = *t.Namespace
	}
	return spec.Identity{ClientSide: t.IsClientSide, Namespace: namespace, Name: t.Name}
}

// ToolBlockOf builds the aggregated view of a tool content block.
func ToolBlockOf(tp *assistant.ToolPayload) ToolBlock {
	if tp == nil {
		return ToolBlock{}
	}
	tc := ToolBlock{
		Status:       ToolStatusOf(tp.Status),
		Title:        tp.Title,
		IsClientSide: tp.IsClientSide,
	}
	if tp.Metadata != nil {
		tc.Name, tc.Input, tc.Output = tp.Metadata.Name, tp.Metadata.Input, tp.Metadata.Output
		tc.Namespace = tp.Metadata.Namespace
	}
	if tp.Detail != nil {
		tc.Detail = tp.Detail.Content
	}
	// tool_call_started arrives before any input and names the tool separately.
	if tc.Name == "" {
		tc.Name = tp.ToolName
	}
	return tc
}

// Block is one aggregated conversation block: the surface-agnostic result of
// coalescing streamed deltas by id (text/reasoning concatenation, call+result
// merge). Keep Block.contentEqual updated when adding fields.
type Block struct {
	ID        BlockID
	Role      assistant.Role
	Kind      assistant.ContentKind
	MessageID string // originating wire message id (empty for client-minted blocks)
	AgentID   string // sub-agent that produced it
	CreatedAt int64
	Complete  bool
	Rev       int
	// Run is the run that last changed the block: 0 if none did, as for
	// restored history. It tells a run's changes apart wherever they sit.
	Run RunID
	// Error marks a text block that reports the turn failed, rather than
	// answering.
	Error bool

	Markdown  *assistant.MarkdownPayload      // KindText: assistant answer or user prompt
	Thinking  *assistant.ThinkingPayload      // KindReasoning: model thinking
	Tool      *ToolBlock                      // KindToolCall/KindToolResult: merged call+result, replaced, never changed
	Dashboard *assistant.DashboardPayload     // KindDashboard
	Widget    *assistant.LegacyWidget         // KindWidget
	App       *assistant.AppPayload           // KindApp
	Progress  *assistant.ProgressPayload      // KindProgress
	Memory    *assistant.MemoryContextPayload // KindMemory

	// Context is the entities a user prompt was sent with, as sent: an image's
	// ID is its whole data URL. The slice and all nested data, including
	// definition values, are shared and must remain immutable.
	Context []assistant.ContextEntity
}

// BlockID is the stable transcript key for one block. It is comparable, so it is
// used directly as a map key rather than formatted into a string.
type BlockID struct {
	Scope BlockScope
	Key   string
	Kind  assistant.ContentKind
}

// Answer returns the text of an assistant answer block. A block reporting the
// turn's failure is not part of the answer.
func (b Block) Answer() (string, bool) {
	if b.Role != assistant.RoleAssistant || b.Kind != assistant.KindText || b.Error ||
		b.Markdown == nil || b.Markdown.Content == "" {
		return "", false
	}
	return b.Markdown.Content, true
}

func (b Block) ToolCallID() string {
	if b.ID.Scope == ScopeTool {
		return b.ID.Key
	}
	return ""
}

// contentEqual reports whether b and other represent the same block content and
// state, ignoring Rev and Run metadata.
func (b Block) contentEqual(other Block) bool {
	if b.ID != other.ID || b.Role != other.Role || b.Kind != other.Kind ||
		b.MessageID != other.MessageID || b.AgentID != other.AgentID ||
		b.CreatedAt != other.CreatedAt || b.Complete != other.Complete || b.Error != other.Error {
		return false
	}
	if (b.Markdown == nil) != (other.Markdown == nil) || (b.Markdown != nil && *b.Markdown != *other.Markdown) {
		return false
	}
	if (b.Thinking == nil) != (other.Thinking == nil) || (b.Thinking != nil && *b.Thinking != *other.Thinking) {
		return false
	}
	if !b.Tool.equal(other.Tool) {
		return false
	}
	if (b.Dashboard != nil || other.Dashboard != nil) && !reflect.DeepEqual(b.Dashboard, other.Dashboard) {
		return false
	}
	if (b.Widget != nil || other.Widget != nil) && !reflect.DeepEqual(b.Widget, other.Widget) {
		return false
	}
	if (b.App != nil || other.App != nil) && !reflect.DeepEqual(b.App, other.App) {
		return false
	}
	if (b.Progress != nil || other.Progress != nil) && !reflect.DeepEqual(b.Progress, other.Progress) {
		return false
	}
	if (b.Memory != nil || other.Memory != nil) && !reflect.DeepEqual(b.Memory, other.Memory) {
		return false
	}
	return equalContextEntities(b.Context, other.Context)
}

func (t *ToolBlock) equal(other *ToolBlock) bool {
	if t == other {
		return true
	}
	if t == nil || other == nil {
		return false
	}
	if t.Name != other.Name || t.Input != other.Input || t.HasFinalInput != other.HasFinalInput ||
		t.InputPartial != other.InputPartial || t.InputPreviewTruncated != other.InputPreviewTruncated ||
		t.Output != other.Output || t.Status != other.Status || t.Title != other.Title ||
		t.Detail != other.Detail || t.IsClientSide != other.IsClientSide {
		return false
	}
	if (t.Namespace == nil) != (other.Namespace == nil) || (t.Namespace != nil && *t.Namespace != *other.Namespace) {
		return false
	}
	if (t.Approval == nil) != (other.Approval == nil) || (t.Approval != nil && *t.Approval != *other.Approval) {
		return false
	}
	if (t.RenderState != nil || other.RenderState != nil) && !reflect.DeepEqual(t.RenderState, other.RenderState) {
		return false
	}
	return true
}

func equalContextEntities(a, b []assistant.ContextEntity) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Type != b[i].Type || a[i].ID != b[i].ID || a[i].Label != b[i].Label || a[i].URL != b[i].URL {
			return false
		}
		if (a[i].Definition == nil) != (b[i].Definition == nil) {
			return false
		}
		if (len(a[i].Definition) > 0 || len(b[i].Definition) > 0) && !reflect.DeepEqual(a[i].Definition, b[i].Definition) {
			return false
		}
	}
	return true
}

// BlockIDOf derives the transcript key for a streamed message: the shared
// ToolCallID for a tool call and its result, a (MessageID, kind) composite for
// everything else.
func BlockIDOf(msg assistant.Message) BlockID {
	kind := msg.Content.Kind()
	switch kind {
	case assistant.KindToolCall, assistant.KindToolResult:
		// Fall back to the message id when a call has no tool call id, so such
		// calls stay distinct instead of sharing the empty key.
		if msg.Content.Tool != nil && msg.Content.Tool.ToolCallID != "" {
			return BlockID{Scope: ScopeTool, Key: msg.Content.Tool.ToolCallID}
		}
		return BlockID{Scope: ScopeTool, Key: msg.MessageID}
	default:
		key := msg.MessageID
		if msg.IsError {
			// The server reuses the answer's id for its error, whose text
			// would otherwise read as part of the answer.
			key += "#error"
		}
		return BlockID{Scope: ScopeMessage, Key: key, Kind: kind}
	}
}

// String renders a BlockID for logs, tests, and panic messages.
func (id BlockID) String() string {
	switch id.Scope {
	case ScopeCopied:
		return "copied:" + id.Key
	case ScopeTool:
		return "tool:" + id.Key
	case ScopeMessage:
		return "msg:" + id.Key + "#" + id.Kind.String()
	default:
		return "local:" + id.Key
	}
}
