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
	ErrConversationMismatch        = errors.New("conversation does not match active conversation")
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

type unsentPrompt struct {
	after          BlockID
	block          Block
	maybePersisted bool
}

// Conversation is a validated history ready to install. Loading it does not
// read or change the engine's current conversation. Install transfers ownership
// to the engine; a Conversation must only be installed once.
type Conversation struct {
	id           string
	title        string
	sharedUntil  *time.Time
	readOnly     bool
	ownerChecked bool
	fork         ForkBoundary
	forkPoints   []ForkPoint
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
		var userID string
		ch := make(chan string, 1)
		if e.doCtx(ctx, func() { ch <- e.currentUserID }) {
			userID = <-ch
		} else if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if userID == "" {
			// The identity is a convenience: credentials may read the history but
			// not the profile, and the server refuses other people's turns anyway.
			// So a conversation whose owner is unknown opens writable, and a slow
			// lookup must not spend the deadline the history load shares.
			identityCtx, cancel := context.WithTimeout(ctx, ownerLookupTimeout)
			user, err := e.CurrentUser(identityCtx)
			cancel()
			if err == nil {
				userID = user.ID
			}
		}
		if userID != "" {
			conversation.readOnly = owner != userID
			conversation.ownerChecked = true
		}
	} else {
		conversation.ownerChecked = true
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

// RefreshConversation updates the active conversation's transcript and metadata
// in place while idle, preserving queued prompts, grants, usage, and context.
// It returns the map of replaced local block IDs (user prompts, error blocks,
// and deduplicated send-failed prompts) to their persisted history IDs so UI
// callers can rebase session-only notice anchors.
//
// NOTE: RefreshConversation reflects persisted server history (matching
// /resume), so any follow-up text the backend saved after StopTools becomes
// visible on refresh just as it does after reopening the conversation.
func (e *Engine) RefreshConversation(ctx context.Context, conversation *Conversation) (map[BlockID]BlockID, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if conversation == nil {
		return nil, ErrInvalidConversationID
	}
	var localRemap map[BlockID]BlockID
	err := e.idle(func() error {
		if e.opts.ConversationID != conversation.id {
			return ErrConversationMismatch
		}
		e.title = conversation.title
		e.sharedUntil = conversation.sharedUntil
		if conversation.ownerChecked {
			e.readOnly = conversation.readOnly
			e.ownerUnknown = false
		}
		e.fork = conversation.fork
		var resolvedTools map[string]bool
		localRemap = map[BlockID]BlockID{}
		if e.transcript != nil {
			var unsentIDs map[BlockID]bool
			if len(e.unsentPrompts) > 0 {
				unsentIDs = make(map[BlockID]bool, len(e.unsentPrompts))
				for _, u := range e.unsentPrompts {
					unsentIDs[u.block.ID] = true
				}
			}
			localRemap = matchLocalUserBlocks(e.transcript.blocks, conversation.transcript.blocks, unsentIDs)
			resolvedTools = conversation.transcript.preserveLocalOutcomes(e.transcript, localRemap)
			conversation.transcript.supersede(e.transcript)
			conversation.transcript.userSeq = max(conversation.transcript.userSeq, e.transcript.userSeq)
		}
		claimed := make(map[BlockID]bool, len(localRemap))
		if e.transcript != nil {
			for _, b := range e.transcript.blocks {
				if b.Role == assistant.RoleUser && b.ID.Scope != ScopeLocal {
					claimed[b.ID] = true
				}
			}
		}
		for _, to := range localRemap {
			claimed[to] = true
		}
		remaining := e.unsentPrompts[:0]
		for _, unsent := range e.unsentPrompts {
			if to, ok := localRemap[unsent.after]; ok {
				unsent.after = to
			}
			if unsent.maybePersisted {
				if persistedID, matched := conversation.transcript.matchPersistedUserAfter(unsent.after, unsent.block, claimed); matched {
					localRemap[unsent.block.ID] = persistedID
					continue
				}
			}
			conversation.transcript.insertAfter(unsent.after, unsent.block)
			remaining = append(remaining, unsent)
		}
		e.unsentPrompts = remaining
		for i := range e.outages {
			if to, ok := localRemap[e.outages[i].After]; ok {
				e.outages[i].After = to
			}
		}
		e.transcript = conversation.transcript
		e.continuation = filterResolvedContinuation(conversation.continuation, resolvedTools)
		e.reconcileTasks(conversation.tasks, localRemap)
		e.publish()
		return nil
	})
	return localRemap, err
}

func filterResolvedContinuation(pending []assistant.Content, resolved map[string]bool) []assistant.Content {
	if len(pending) == 0 || len(resolved) == 0 {
		return pending
	}
	kept := make([]assistant.Content, 0, len(pending))
	for _, call := range pending {
		if call.Tool != nil && resolved[call.Tool.ToolCallID] {
			continue
		}
		kept = append(kept, call)
	}
	return kept
}

// reconcileTasks merges refreshed history tasks with live observed tasks so a
// history snapshot taken while an observer is streaming never rolls back live
// progress or kills an active observer unnecessarily.
func (e *Engine) reconcileTasks(incoming []*task, localRemap map[BlockID]BlockID) {
	prevByID := make(map[string]*task, len(e.tasks))
	for _, t := range e.tasks {
		prevByID[t.ID] = t
	}
	top := 0
	for _, next := range incoming {
		for _, p := range next.Places {
			top = max(top, p.Arrival)
		}
	}
	kept := make([]*task, 0, len(incoming))
	var toObserve []*task
	for _, next := range incoming {
		old, exists := prevByID[next.ID]
		if exists {
			delete(prevByID, next.ID)
			// Keep the live task whenever history still reports it running,
			// the local task has not failed, and the live observer is not behind
			// history's block count.
			if next.Status == TaskRunning && old.Status != TaskFailed && len(old.transcript.blocks) >= len(next.transcript.blocks) {
				// Adopt history's anchors and arrival ordering for blocks it
				// already has, then rebase and number any live tail past top.
				n := copy(old.Places, next.Places)
				for i := n; i < len(old.Places); i++ {
					if to, ok := localRemap[old.Places[i].After]; ok {
						old.Places[i].After = to
					}
					top++
					old.Places[i].Arrival = top
				}
				kept = append(kept, old)
				continue
			}
			old.stop()
			next.transcript.supersede(old.transcript)
		}
		kept = append(kept, next)
		toObserve = append(toObserve, next)
	}
	for _, stale := range prevByID {
		stale.stop()
	}
	e.tasks = kept
	backend, ok := e.backend.(TaskBackend)
	conversation := e.opts.ConversationID
	if !ok || conversation == "" || e.life.Err() != nil {
		return
	}
	for _, t := range toObserve {
		if t.Status == TaskRunning {
			var ctx context.Context
			ctx, t.stop = context.WithCancel(context.Background())
			e.workers.Add(1)
			e.work(ctx, func(ctx context.Context) { e.observe(ctx, backend, conversation, t) })
		}
	}
}

// installConversation runs on the actor, while idle or restoring.
func (e *Engine) installConversation(conversation *Conversation) {
	e.opts.ConversationID = conversation.id
	e.title = conversation.title
	e.sharedUntil = conversation.sharedUntil
	e.readOnly = conversation.readOnly
	e.ownerUnknown = conversation.id != "" && !conversation.ownerChecked
	e.fork = conversation.fork
	e.opts.MessageHistory = nil
	e.resetContext()
	e.transcript = conversation.transcript
	e.usage = nil
	e.outages = nil
	e.unsentPrompts = nil
	e.continuation = conversation.continuation
	e.queue = nil
	clear(e.gate.grants)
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

// conversationFromHistory folds the copied prefix separately so subsequent
// results cannot mutate it or pull new task output above the fork boundary.
func conversationFromHistory(source *assistant.ForkedFrom, messages []assistant.Message) *Conversation {
	split := 0
	if source != nil && source.ForkMessageID != "" && ValidConversationID(source.ConversationID) {
		for i, message := range messages {
			if message.MessageID == source.ForkMessageID {
				split = i + 1
				break
			}
		}
	}
	transcript, tasks := historyTasks(messages[split:])
	conversation := &Conversation{forkPoints: forkPointsOf(messages), transcript: transcript, tasks: tasks, continuation: continuationFromHistory(messages[split:])}
	if split == 0 {
		return conversation
	}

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
