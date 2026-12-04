package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/datadog-labs/bits-cli/internal/assistant"
)

// ownerLookupTimeout bounds the optional check of who owns a loaded
// conversation.
const ownerLookupTimeout = 5 * time.Second

var (
	ErrConversationListUnsupported = errors.New("backend does not support listing conversations")
	ErrInvalidConversationID       = errors.New("conversation id is invalid")
	ErrMalformedConversationList   = errors.New("conversation list response is malformed")
	ErrMalformedHistory            = errors.New("conversation history response is malformed")
)

// ConversationListBackend is the optional Assistant API list capability.
type ConversationListBackend interface {
	UserConversations(ctx context.Context, in assistant.UserConversationsInput) (*assistant.UserConversationsResponse, error)
}

type ConversationListResult struct {
	Conversations []assistant.ConversationSummary
	Omitted       int
	Err           error
}

// Conversation is a validated history ready to install. Loading it does not
// read or change the engine's current conversation. Install transfers ownership
// to the engine; a Conversation must only be installed once.
type Conversation struct {
	id           string
	title        string
	sharedUntil  *time.Time
	readOnly     bool
	fork         ForkBoundary
	forkPoints   []ForkPoint
	forkSource   *assistant.ForkedFrom
	transcript   *Transcript
	tasks        []*task
	continuation []assistant.Content
}

// ListConversations reads and validates summaries without taking the engine's
// operation gate. A positive limit asks for only the newest limit
// conversations; zero asks for the backend's default. The returned slice does
// not alias backend storage.
func (e *Engine) ListConversations(ctx context.Context, limit int) ConversationListResult {
	backend, ok := e.backend.(ConversationListBackend)
	if !ok {
		return ConversationListResult{Err: ErrConversationListUnsupported}
	}
	response, err := backend.UserConversations(ctx, assistant.UserConversationsInput{PageSize: limit})
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		return ConversationListResult{Err: err}
	}
	if response == nil {
		return ConversationListResult{Err: ErrMalformedConversationList}
	}
	if response.Data.Type != "user-conversations-response" {
		return ConversationListResult{Err: fmt.Errorf("%w: unexpected response type %q",
			ErrMalformedConversationList, response.Data.Type)}
	}
	conversations := make([]assistant.ConversationSummary, 0, len(response.Data.Attributes.Conversations))
	omitted := 0
	for _, summary := range response.Data.Attributes.Conversations {
		id := strings.TrimSpace(summary.ConversationID)
		if !ValidConversationID(id) || id != summary.ConversationID || summary.ID != summary.ConversationID {
			omitted++
			continue
		}
		conversations = append(conversations, summary)
	}
	return ConversationListResult{Conversations: conversations, Omitted: omitted}
}

// LoadConversation fetches and folds history without claiming engine state.
// Callers may drop a stale result without any cleanup or rollback.
func (e *Engine) LoadConversation(ctx context.Context, conversationID string) (*Conversation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	conversationID = strings.TrimSpace(conversationID)
	if !ValidConversationID(conversationID) {
		return nil, ErrInvalidConversationID
	}
	backend, ok := e.backend.(HistoryBackend)
	if !ok {
		return nil, ErrHistoryUnsupported
	}
	response, err := backend.ConversationHistory(ctx, assistant.ConversationHistoryInput{ConversationID: conversationID})
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	if response == nil {
		return nil, ErrMalformedHistory
	}
	if response.Data.Type != "conversation-history-response" {
		return nil, fmt.Errorf("%w: unexpected response type %q", ErrMalformedHistory, response.Data.Type)
	}
	for i, message := range response.Data.Attributes.Messages {
		if err := validateHistoryMessage(message); err != nil {
			return nil, fmt.Errorf("%w: message %d: %w", ErrMalformedHistory, i, err)
		}
	}
	conversation := conversationFromHistory(response.Data.Attributes.ForkedFrom, response.Data.Attributes.Messages)
	conversation.id = conversationID
	conversation.title = response.Data.Attributes.Title
	conversation.sharedUntil = unixMilli(response.Data.Attributes.SharedExpires)
	if owner := response.Data.Attributes.OwnerUserUUID; owner != "" {
		// The identity is a convenience: credentials may read the history but
		// not the profile, and the server refuses other people's turns anyway.
		// So a conversation whose owner is unknown opens writable, and a slow
		// lookup must not spend the deadline the history load shares.
		identityCtx, cancel := context.WithTimeout(ctx, ownerLookupTimeout)
		user, err := e.CurrentUser(identityCtx)
		cancel()
		if err == nil {
			conversation.readOnly = owner != user.ID
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return conversation, nil
}

// InstallConversation replaces the current conversation while idle. The caller
// must first check that the load still belongs to its current request.
func (e *Engine) InstallConversation(ctx context.Context, conversation *Conversation) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return e.idle(func() error {
		e.installConversation(conversation)
		e.publish()
		return nil
	})
}

// installConversation runs on the actor, while idle or restoring.
func (e *Engine) installConversation(conversation *Conversation) {
	e.stopWatch()
	e.opts.ConversationID = conversation.id
	e.confirmed, e.watchRefused, e.loadPending = true, false, true
	e.title = conversation.title
	e.sharedUntil = conversation.sharedUntil
	e.readOnly = conversation.readOnly
	e.fork, e.forkSource = conversation.fork, conversation.forkSource
	clear(e.settled)
	e.rejected = nil
	e.opts.MessageHistory = nil
	e.resetContext()
	e.transcript = conversation.transcript
	e.usage = nil
	e.outages = nil
	e.continuation = conversation.continuation
	e.queue = nil
	e.setTasks(conversation.tasks)
}

// State returns the conversation's current state, which every change also
// publishes. During an operation it may be ahead of the events consumed so
// far; once the operation's terminal event is read it is its final state.
func (e *Engine) State() State {
	return get(e, e.state)
}

func (e *Engine) OperationActive() bool { return get(e, func() bool { return e.busy }) }

// ValidConversationID reports the canonical lowercase UUID spelling emitted
// by the backend's uuid.UUID route/model, without adding another dependency.
func ValidConversationID(id string) bool {
	if len(id) != 36 || id[8] != '-' || id[13] != '-' || id[18] != '-' || id[23] != '-' || id != strings.ToLower(id) {
		return false
	}
	for i, r := range id {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			continue
		}
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

func validateHistoryMessage(message assistant.Message) error {
	if strings.TrimSpace(message.Content.Type) == "" {
		// History can include bookkeeping-only records (for example usage) with
		// no renderable content. Transcript.fold discards these no-ops, matching
		// startup restore behavior.
		return nil
	}
	if strings.TrimSpace(message.MessageID) == "" {
		return errors.New("missing message id")
	}
	switch message.Role {
	case "user", "assistant", "system":
	default:
		return fmt.Errorf("unknown role %q", message.Role)
	}
	switch message.Content.Kind() {
	case assistant.KindText:
		if message.Content.Markdown == nil {
			return errors.New("text content has no payload")
		}
	case assistant.KindReasoning:
		if message.Content.Thinking == nil {
			return errors.New("reasoning content has no payload")
		}
	case assistant.KindToolCall, assistant.KindToolResult:
		if message.Content.Tool == nil {
			return errors.New("tool content has no payload")
		}
	case assistant.KindDashboard:
		if message.Content.Dashboard == nil {
			return errors.New("dashboard content has no payload")
		}
	case assistant.KindWidget:
		if message.Content.Widget == nil {
			return errors.New("widget content has no payload")
		}
	case assistant.KindApp:
		if message.Content.App == nil {
			return errors.New("app content has no payload")
		}
	case assistant.KindProgress:
		if message.Content.Progress == nil {
			return errors.New("progress content has no payload")
		}
	case assistant.KindMemory:
		if message.Content.Memory == nil {
			return errors.New("memory content has no payload")
		}
	case assistant.KindTurnMarker:
		if message.Content.TurnStatus == nil {
			return errors.New("turn marker has no payload")
		}
	case assistant.KindStop:
		if message.Content.Stop == nil {
			return errors.New("stop marker has no payload")
		}
	case assistant.KindInternal:
		if message.Content.Compaction == nil {
			return errors.New("internal content has no payload")
		}
	case assistant.KindUnknown:
		// Future discriminators are valid history; Transcript.fold drops them.
	}
	return nil
}

// ConversationForkBackend is the optional capability to copy saved conversations.
type ConversationForkBackend interface {
	ForkConversation(ctx context.Context, conversationID, messageID string) (*assistant.ConversationSummary, error)
}

// ForkPoint is a prompt a saved conversation can be forked after.
type ForkPoint struct {
	Prompt string
	// MessageID is the last answer to Prompt that history marks forkable, or
	// "" when the turn has none, such as one stopped during a tool call.
	MessageID string
}

// ForkPoints lists the conversation's prompts, oldest first.
func (c *Conversation) ForkPoints() []ForkPoint { return c.forkPoints }

// forkPointsOf finds the prompts in history: each user text message is one,
// since the server joins a message's text. Background task messages answer
// no prompt.
func forkPointsOf(messages []assistant.Message) []ForkPoint {
	var points []ForkPoint
	for _, message := range messages {
		switch {
		case taskIDOf(message) != "":
		case message.Role == "user" && message.Content.Kind() == assistant.KindText:
			points = append(points, ForkPoint{Prompt: strings.TrimSpace(message.Content.Markdown.Content)})
		case message.Forkable && len(points) > 0:
			points[len(points)-1].MessageID = message.MessageID
		}
	}
	return points
}

// ForkConversation creates a saved copy without changing the current
// conversation: up to the answer messageID, or all of it when messageID is
// empty. A successful creation is returned even if cancellation prevents
// loading it.
func (e *Engine) ForkConversation(ctx context.Context, sourceID, messageID string) (*assistant.ConversationSummary, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !ValidConversationID(sourceID) {
		return nil, ErrInvalidConversationID
	}
	backend, ok := e.backend.(ConversationForkBackend)
	if !ok {
		return nil, errors.New("backend does not support forking conversations")
	}
	if _, ok := e.backend.(HistoryBackend); !ok {
		return nil, ErrHistoryUnsupported
	}
	summary, err := backend.ForkConversation(ctx, sourceID, messageID)
	if err != nil {
		return nil, err
	}
	if summary == nil || !ValidConversationID(summary.ConversationID) || summary.ID != summary.ConversationID || summary.ConversationID == sourceID {
		return nil, errors.New("conversation fork response is malformed")
	}
	return summary, ctx.Err()
}

// ConversationRenameBackend is the optional capability to retitle saved conversations.
type ConversationRenameBackend interface {
	RenameConversation(context.Context, assistant.RenameConversationInput) error
}

// RenameConversation sets the title of a saved conversation, and the state's
// title when it is the current one.
func (e *Engine) RenameConversation(ctx context.Context, conversationID, title string) error {
	if !ValidConversationID(conversationID) {
		return ErrInvalidConversationID
	}
	backend, ok := e.backend.(ConversationRenameBackend)
	if !ok {
		return errors.New("backend does not support renaming conversations")
	}
	if err := backend.RenameConversation(ctx, assistant.RenameConversationInput{ConversationID: conversationID, Title: title}); err != nil {
		return err
	}
	e.do(func() {
		if conversationID == e.opts.ConversationID && title != e.title {
			e.title = title
			e.publish()
		}
	})
	return nil
}

// ConversationShareBackend is the optional capability to share saved
// conversations with the organization.
type ConversationShareBackend interface {
	ShareConversation(context.Context, assistant.ShareConversationInput) (*assistant.ConversationSummary, error)
}

// ShareConversation shares a saved conversation with its organization, or
// makes it private, and returns when the share expires: nil once private. It
// updates the state's share when it is the current conversation.
func (e *Engine) ShareConversation(ctx context.Context, in assistant.ShareConversationInput) (*time.Time, error) {
	if !ValidConversationID(in.ConversationID) {
		return nil, ErrInvalidConversationID
	}
	backend, ok := e.backend.(ConversationShareBackend)
	if !ok {
		return nil, errors.New("backend does not support sharing conversations")
	}
	summary, err := backend.ShareConversation(ctx, in)
	if err != nil {
		return nil, err
	}
	until := unixMilli(summary.SharedExpires)
	e.do(func() {
		if in.ConversationID == e.opts.ConversationID {
			e.sharedUntil = until
			e.publish()
		}
	})
	return until, nil
}

// unixMilli converts the API's optional Unix milliseconds.
func unixMilli(ms *int64) *time.Time {
	if ms == nil {
		return nil
	}
	t := time.UnixMilli(*ms)
	return &t
}

// ForkBoundary anchors server provenance to the CLI's folded transcript.
// A zero After means there is no known boundary to display.
type ForkBoundary struct {
	After       BlockID
	SourceID    string
	SourceTitle string
}

// forkSplit returns the index of the first message belonging to the fork, or 0
// when messages have no valid fork boundary matching source.
func forkSplit(source *assistant.ForkedFrom, messages []assistant.Message) int {
	if source == nil || source.ForkMessageID == "" || !ValidConversationID(source.ConversationID) {
		return 0
	}
	for i, message := range messages {
		if message.MessageID == source.ForkMessageID {
			return i + 1
		}
	}
	return 0
}

// conversationFromHistory folds the copied prefix separately so subsequent
// results cannot mutate it or pull new task output above the fork boundary.
func conversationFromHistory(source *assistant.ForkedFrom, messages []assistant.Message) *Conversation {
	split := forkSplit(source, messages)
	transcript, tasks := historyTasks(messages[split:])
	conversation := &Conversation{forkPoints: forkPointsOf(messages), transcript: transcript, tasks: tasks, continuation: continuationFromHistory(messages[split:])}
	if split == 0 {
		return conversation
	}
	forkSource := *source
	conversation.forkSource = &forkSource

	copied, copiedTasks := historyTasks(messages[:split])
	copied.settleTools(nil)
	views := make([]Task, 0, len(copiedTasks))
	for _, task := range copiedTasks {
		task.transcript.settleTools(nil)
		views = append(views, Task{Blocks: task.transcript.Blocks(), Places: task.Places})
	}
	// Copied task IDs still belong to the source, even if later history contains
	// additional messages for them. Only tasks started in the fork are observed.
	for _, task := range tasks {
		if findTask(copiedTasks, task.ID) != nil {
			task.Status = TaskHistorical
			task.transcript.settleTools(nil)
		}
	}
	combined := NewTranscript()
	for _, block := range BlocksWithTasks(copied.Blocks(), views) {
		block.ID = BlockID{Scope: ScopeCopied, Key: block.ID.String()}
		combined.push(block)
		conversation.fork.After = block.ID
	}
	for _, block := range transcript.Blocks() {
		combined.push(block)
	}
	conversation.transcript = combined
	conversation.fork.SourceID, conversation.fork.SourceTitle = source.ConversationID, source.SourceTitle
	return conversation
}
