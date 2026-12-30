package agent

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/auth"
)

// Connection is one outage of a turn whose response stream broke, and its
// recovery once a replay brought the turn back. The zero value means no outage.
type Connection struct {
	Lost     time.Time // when the outage began; zero if none
	Restored time.Time // when a replay brought the turn back; zero while reconnecting
	After    BlockID   // the block that was last when the outage began
}

// Reconnecting reports whether an outage is under way.
func (c Connection) Reconnecting() bool { return !c.Lost.IsZero() && c.Restored.IsZero() }

func (e *Engine) reconnecting() bool {
	return len(e.outages) > 0 && e.outages[len(e.outages)-1].Reconnecting()
}

// Retries wait reconnectBase, doubling up to reconnectMax.
const (
	reconnectBase = time.Second
	reconnectMax  = 30 * time.Second
)

var (
	errTurnOver = errors.New("the followed turn is over")
	errConfirm  = errors.New("the followed turn may have ended")
)

// turnReplay is a completed replay of the followed turn: its messages after
// its prompt.
type turnReplay struct{ messages []assistant.Message }

// follow recovers a round whose response stream broke after the server
// accepted it. The turn runs on there, so it is followed through the
// conversation's subscription. Each replay is a complete snapshot of the
// turn and replaces its blocks. Turn state is read only from a completed
// replay's markers: a live end marker only asks for a fresh snapshot, which
// decides, unless the turn reported an error, which ended it. The calls the
// turn waits on are returned as offered: they never run without an explicit
// approval.
func (x *roundsExchange) follow(ctx context.Context, conversation string, emit func(exchangeEvent) bool) ([]ToolCall, bool, error) {
	failures, replayed, confirm, reconnecting := 0, false, false, false
	refresher, ok := x.follower.(credentialRefresher)
	refreshes := ok && refresher.RefreshesCredentials()
	// failure is the error the turn ended with. History drops its flag, so a
	// later replay would show it as an answer and the turn as a success.
	var failure error
	lost := func() bool {
		if reconnecting {
			return true
		}
		reconnecting = true
		return emit(exchangeEvent{lost: true})
	}
	if !lost() {
		return nil, false, ctx.Err()
	}
	for {
		var turn []assistant.Message
		live := false
		err := x.follower.Subscribe(ctx, conversation, assistant.SubscribeOptions{CloseAfterReplay: confirm}, func(msg assistant.Message) error {
			switch {
			case taskIDOf(msg) != "":
				// A background task's messages are its own.
			case !live && msg.Content.Type == assistant.ContentReplayComplete:
				live, replayed, reconnecting = true, true, false
				turn = currentTurn(turn)
				for _, msg := range turn {
					failure = cmp.Or(failure, msg.Err())
				}
				if !emit(exchangeEvent{replay: &turnReplay{messages: turn}}) {
					return ctx.Err()
				}
				if !turnRunning(turn) {
					return errTurnOver
				}
			case !live:
				turn = append(turn, msg)
			case msg.Content.Kind() == assistant.KindStop,
				msg.Content.TurnStatus != nil && msg.Content.TurnStatus.Status != "started":
				return errConfirm
			default:
				failure = cmp.Or(failure, msg.Err())
				if !emit(exchangeEvent{message: &msg}) {
					return ctx.Err()
				}
			}
			return nil
		})
		if !live {
			turn = currentTurn(turn)
			for _, msg := range turn {
				failure = cmp.Or(failure, msg.Err())
			}
			if failure != nil && ctx.Err() == nil && !emit(exchangeEvent{replay: &turnReplay{messages: turn}}) {
				return nil, false, ctx.Err()
			}
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, false, ctxErr
		}
		if failure != nil {
			return nil, false, failure
		}
		var delay time.Duration
		switch {
		case errors.Is(err, errTurnOver):
			return turnCalls(turn), true, nil
		case errors.Is(err, errConfirm), confirm && live && err == nil:
			// Confirm a possible end with a snapshot at once, and follow a
			// turn the snapshot shows running at once.
			confirm, failures = errors.Is(err, errConfirm), 0
			continue
		case live && err == nil:
			// The server closes a quiet stream; follow it again soon.
			failures, delay = 0, reconnectBase
		default:
			failures++
			var retry bool
			if delay, retry = reconnectDelay(err, failures, replayed, refreshes); !retry {
				return nil, false, backendError{err}
			}
			if !lost() {
				return nil, false, ctx.Err()
			}
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, false, ctx.Err()
		case <-timer.C:
		}
	}
}

// credentialRefresher is a follower that may replace credentials the server
// rejected.
type credentialRefresher interface{ RefreshesCredentials() bool }

var _ credentialRefresher = (*assistant.Client)(nil)

// reconnectDelay is the wait before the next attempt after err, the
// failures-th failure in a row, or false when retrying cannot help. Rejected
// credentials are retried only when refreshes says new ones can replace them.
func reconnectDelay(err error, failures int, replayed, refreshes bool) (time.Duration, bool) {
	backoff := min(reconnectBase<<min(failures-1, 16), reconnectMax)
	if errors.Is(err, auth.ErrReauthRequired) || errors.Is(err, auth.ErrSessionReplaced) || errors.Is(err, assistant.ErrStreamRejected) {
		return 0, false // the login cannot be refreshed, only a restart uses the new one, or the response failed the client's policy
	}
	apiErr, answered := errors.AsType[*assistant.APIError](err)
	switch {
	case !answered:
		return backoff, true // nothing answered, as when the network is down
	case apiErr.StatusCode == http.StatusBadRequest, apiErr.StatusCode == http.StatusForbidden,
		apiErr.StatusCode == http.StatusUnauthorized && !refreshes,
		apiErr.StatusCode == http.StatusNotFound && replayed:
		return 0, false
	}
	// A server asking for a pause gets at least that long. A rejected login
	// is refreshed for the next attempt; a conversation not found before any
	// replay may not be saved yet.
	return max(backoff, apiErr.RetryAfter), true
}

// currentTurn returns the replayed messages after the last user prompt.
func currentTurn(messages []assistant.Message) []assistant.Message {
	for i, msg := range slices.Backward(messages) {
		if msg.Role == "user" && msg.Content.Kind() == assistant.KindText {
			return messages[i+1:]
		}
	}
	return messages
}

// turnRunning reports whether a replayed turn is still running: it started,
// and neither ended nor was stopped since.
func turnRunning(turn []assistant.Message) bool {
	running := false
	for _, msg := range turn {
		switch {
		case msg.Content.TurnStatus != nil:
			running = msg.Content.TurnStatus.Status == "started"
		case msg.Content.Kind() == assistant.KindStop:
			running = false
		}
	}
	return running
}

// turnCalls returns the client calls an ended turn left unanswered.
func turnCalls(turn []assistant.Message) []ToolCall {
	pending := continuationFromHistory(turn)
	calls := make([]ToolCall, len(pending))
	for i, content := range pending {
		calls[i] = toolCallOf(content)
	}
	return calls
}

// replay replaces the turn's blocks after its prompt with a replay's, whose
// message ids may differ from the live ones, and publishes the result. What
// was placed after a replaced block, the outage and task updates, moves to
// the block at its position.
func (t *turn) replay(messages []assistant.Message) {
	e := t.e
	var usage *assistant.Usage
	moved := e.transcript.replaceTurn(func() {
		for _, msg := range messages {
			if u := t.foldQuietly(msg); u != nil {
				usage = u
			}
		}
	})
	for i := range e.outages {
		if after, ok := moved[e.outages[i].After]; ok {
			e.outages[i].After = after
		}
	}
	for _, task := range e.tasks {
		for i, place := range task.Places {
			if after, ok := moved[place.After]; ok {
				task.Places[i].After = after
			}
		}
	}
	if e.reconnecting() {
		e.outages[len(e.outages)-1].Restored = time.Now()
	}
	t.publish()
	if usage != nil {
		t.emit(Event{Kind: EventUsage, Usage: usage})
	}
}

// replaceTurn removes the blocks after the last user prompt, lets refold
// rebuild them, and maps each removed block the rebuild lacks to where it now
// is: the rebuilt block at its position, or the one before the turn when
// nothing was rebuilt. The rebuilt blocks are newer than the removed ones,
// and a call this run resolved keeps its local result and presentation only
// if it is still a client call in the replay.
func (t *Transcript) replaceTurn(refold func()) map[BlockID]BlockID {
	start := 0
	for i, b := range slices.Backward(t.blocks) {
		if b.Role == assistant.RoleUser && b.Kind == assistant.KindText {
			start = i + 1
			break
		}
	}
	removed := slices.Clone(t.blocks[start:])
	t.blocks = t.blocks[:start]
	for _, b := range removed {
		delete(t.index, b.ID)
		if id := b.ToolCallID(); id != "" {
			delete(t.inputPreviews, id)
		}
	}
	base := 0
	kept := make(map[BlockID]Block)
	for _, b := range removed {
		base = max(base, b.Rev+1)
		if b.Run == t.run && b.Tool != nil && b.Tool.IsClientSide && b.Tool.Status.IsTerminal() {
			kept[b.ID] = b
		}
	}
	t.revFloor = max(t.revFloor, base)
	t.hasOpen, t.accumulator, t.accumulatorID = false, nil, BlockID{}
	refold()

	for i := start; i < len(t.blocks); i++ {
		rebuilt := &t.blocks[i]
		// Preserve a local terminal result only when the replayed call is the
		// same client invocation (including a lagging replay before its response
		// persists), not when a newer reissued call reused the same ID.
		if b, ok := kept[rebuilt.ID]; ok && rebuilt.Tool != nil && rebuilt.Tool.IsClientSide && rebuilt.Tool.invocation == b.Tool.invocation {
			*rebuilt = b
			continue
		}
		rebuilt.Run = t.run
	}
	moved := make(map[BlockID]BlockID)
	for i, b := range removed {
		if _, rebuilt := t.index[b.ID]; rebuilt {
			continue
		}
		switch {
		case start < len(t.blocks):
			moved[b.ID] = t.blocks[min(start+i, len(t.blocks)-1)].ID
		case start > 0:
			moved[b.ID] = t.blocks[start-1].ID
		default:
			moved[b.ID] = BlockID{}
		}
	}
	return moved
}

// offer parks a call seen only after the connection dropped. It never runs
// without an explicit approval: outside manual mode, nobody is asked, so it
// is answered as interrupted.
func (t *turn) offer(c *clientCall) {
	if t.e.gate.mode != ModeManual {
		t.resolve(c, interruptedResult())
		return
	}
	requirement, gated := t.tools.Approval(c.call)
	if !gated {
		requirement = ApprovalRequirement{
			Key:    ApprovalKey{Tool: c.call.Name},
			Prompt: ApprovalPrompt{Title: "Run " + c.call.Name + "?", Detail: "The connection dropped before Bits ran this call."},
		}
	}
	c.gate, c.status = requirement, callAwaitingApproval
	if _, updated := t.e.transcript.MarkAwaitingApproval(c.call.ID, requirement.Prompt); updated {
		t.publish()
	}
}
