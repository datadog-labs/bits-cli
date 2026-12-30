package agent

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"time"
	"uuid"

	"github.com/datadog-labs/bits-cli/internal/assistant"
)

// DuplexBackend keeps the response stream open while independently accepting
// completed local tools. Callbacks carry execution-ready calls with unique IDs;
// Stream returns only on a terminal event, cancellation, or transport failure.
type DuplexBackend interface {
	Stream(context.Context, string, assistant.SendOptions, func(assistant.AssistantResponse) error) error
	SubmitToolResults(context.Context, []assistant.ClientToolResponse) error
}

// exchange handles one turn's traffic with the backend. run emits events in
// order and returns the last conversation ID and terminal error. emit returns
// false when the turn stops listening, and is safe for concurrent use. answer
// submits an executed call's result without blocking; it is called only after
// run emits that call. final reports whether ending the exchange makes every
// streamed tool terminal. stop reports that the turn is stopping, so later
// requests only release the backend.
type exchange interface {
	run(ctx context.Context, emit func(exchangeEvent) bool) (conversation string, err error)
	answer(assistant.ClientToolResponse)
	final() bool
	stop()
}

// exchangeEvent is one backend fact, applied field by field. Only execute
// makes a client call run: content alone, whatever its type, never does.
type exchangeEvent struct {
	// round starts this backend send, 1-based. Every send is announced
	// before it is made, so a turn cancelled earlier stays outside any round.
	round        int
	conversation string // the conversation's ID, minted or reported by the backend
	title        string // the conversation's newly saved title
	message      *assistant.Message
	execute      []ToolCall // a batch, dispatched at once
	// offered marks the execute batch as seen only after the connection
	// dropped: its calls never run without an explicit approval.
	offered bool
	// accepted reports that the backend took the request even though its
	// response stream broke, perhaps before any message.
	accepted bool
	// lost reports that the response stream broke, so an outage begins
	// unless one is under way.
	lost bool
	// replay replaces the followed turn's blocks with a completed replay's.
	replay *turnReplay
	// err fails the turn at once, before run returns: the exchange cannot
	// continue, so its running calls must stop rather than await transport
	// cleanup.
	err error
}

// backendError marks a failure at the Assistant backend boundary.
type backendError struct{ error }

func (e backendError) Unwrap() error { return e.error }

// roundsExchange sends one request per round: the user message, then the
// answers to each round's client calls, which the backend pauses on.
type roundsExchange struct {
	backend Backend
	message any
	opts    assistant.SendOptions
	resumed []ToolCall // answered in the first round, instead of sending message
	// follower follows a round whose response stream broke; nil fails it.
	follower TaskBackend

	mu       sync.Mutex
	answered []assistant.ClientToolResponse
	stopped  bool
	ready    chan struct{}
}

func newRoundsExchange(backend Backend, message any, opts assistant.SendOptions, resumed []ToolCall) *roundsExchange {
	return &roundsExchange{backend: backend, message: message, opts: opts, resumed: resumed, ready: make(chan struct{}, 1)}
}

func (x *roundsExchange) run(ctx context.Context, emit func(exchangeEvent) bool) (string, error) {
	message, opts, calls := x.message, x.opts, x.resumed
	// A turn is sent to its conversation's endpoint, so a new conversation
	// takes its id now: a random version 4 UUID, as the Datadog web client
	// creates. It is reported before the first round, so no surface
	// mistakes it for the backend's answer, and every surface has a handle to
	// the conversation even if the send fails.
	if opts.ConversationID == "" {
		opts.ConversationID = uuid.NewV4().String()
		if !emit(exchangeEvent{conversation: opts.ConversationID}) {
			return opts.ConversationID, ctx.Err()
		}
	}
	offered := false
	for round := 1; round <= maxTurns; round++ {
		if !emit(exchangeEvent{round: round}) {
			return opts.ConversationID, ctx.Err()
		}
		if calls == nil {
			x.mu.Lock()
			if x.stopped {
				// The pending context waits for a request whose reply is shown.
				opts.Context, opts.CustomUserContext = nil, ""
			}
			x.mu.Unlock()
			var err error
			if calls, offered, err = x.send(ctx, message, &opts, emit); err != nil || len(calls) == 0 {
				return opts.ConversationID, err
			}
			// Only the turn's first request carries its context.
			opts.Context, opts.CustomUserContext = nil, ""
		}
		answers, err := x.collect(ctx, calls, offered, emit)
		if err != nil {
			return opts.ConversationID, err
		}
		message, calls, offered = answers, nil, false
	}
	return opts.ConversationID, ErrMaxTurns
}

// send streams one request and returns the client calls it paused on, and
// whether they are only offered. A message flagged as an error is shown and
// fails the round once the stream ends, so its trailing usage and
// conversation ID still arrive and its calls never run. A stream that broke
// after the server accepted the request is followed when it can be.
func (x *roundsExchange) send(ctx context.Context, message any, opts *assistant.SendOptions, emit func(exchangeEvent) bool) ([]ToolCall, bool, error) {
	var calls []ToolCall
	var failure error
	id, err := x.backend.Send(ctx, message, *opts, func(response assistant.AssistantResponse) error {
		ev := exchangeEvent{title: response.Data.Attributes.ConversationTitle}
		if ev.title == "" {
			msg := response.Data.Attributes.StructuredMessage
			if msg.Content.Type == assistant.ContentClientToolCall {
				calls = append(calls, toolCallOf(msg.Content))
			}
			failure = cmp.Or(failure, msg.Err())
			ev.message = &msg
		}
		if !emit(ev) {
			return ctx.Err()
		}
		return nil
	})
	// Send reports the ID the backend confirmed, even after a later stream
	// failure or cancellation. Report it so every surface has a resumable
	// handle. A broken stream's request is reported as accepted even when no
	// message arrived, whether or not the turn can be followed.
	if id != "" {
		opts.ConversationID = id
	}
	broken := errors.Is(err, assistant.ErrStreamBroken)
	if (id != "" || broken) && !emit(exchangeEvent{conversation: id, accepted: broken}) && err == nil {
		err = ctx.Err()
	}
	if broken && x.follower != nil {
		if failure != nil {
			// The turn ended with it; a replay would show it as an answer.
			return nil, false, failure
		}
		// The replay decides which calls the turn waits on.
		return x.follow(ctx, opts.ConversationID, emit)
	}
	if err != nil {
		return nil, false, backendError{err}
	}
	// The backend answered, so the failure is the turn's, not the backend's.
	return calls, false, failure
}

// collect hands out a round's calls and waits until every one is answered,
// returning the answers in call order.
func (x *roundsExchange) collect(ctx context.Context, calls []ToolCall, offered bool, emit func(exchangeEvent) bool) ([]assistant.ClientToolResponse, error) {
	if !emit(exchangeEvent{execute: calls, offered: offered}) {
		return nil, ctx.Err()
	}
	answers := make([]assistant.ClientToolResponse, len(calls))
	for missing := len(calls); missing > 0; {
		select {
		case <-x.ready:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		x.mu.Lock()
		answered := x.answered
		x.answered = nil
		x.mu.Unlock()
		for _, answer := range answered {
			i := slices.IndexFunc(calls, func(call ToolCall) bool { return call.ID == answer.ToolCallID })
			if i >= 0 && answers[i].ToolCallID == "" {
				answers[i] = answer
				missing--
			}
		}
	}
	return answers, nil
}

// A server tool, such as one starting a background task, can outlive its
// request, so ending request rounds does not settle it.
func (x *roundsExchange) final() bool { return false }

func (x *roundsExchange) stop() {
	x.mu.Lock()
	x.stopped = true
	x.mu.Unlock()
}

func (x *roundsExchange) answer(response assistant.ClientToolResponse) {
	x.mu.Lock()
	x.answered = append(x.answered, response)
	x.mu.Unlock()
	select {
	case x.ready <- struct{}{}:
	default: // a wake-up is already pending
	}
}

// streamExchange keeps one multi-agent stream open and submits each answer
// independently, so a slow submission never delays sibling calls.
type streamExchange struct {
	backend DuplexBackend
	message string
	opts    assistant.SendOptions

	// Set by run before it emits any call, so before any answer.
	ctx  context.Context
	fail context.CancelCauseFunc
	emit func(exchangeEvent) bool
}

func (x *streamExchange) run(ctx context.Context, emit func(exchangeEvent) bool) (string, error) {
	ctx, x.fail = context.WithCancelCause(ctx)
	defer x.fail(nil)
	x.ctx, x.emit = ctx, emit
	conversation := x.opts.ConversationID
	if !emit(exchangeEvent{round: 1}) {
		return conversation, ctx.Err()
	}
	err := x.backend.Stream(ctx, x.message, x.opts, func(response assistant.AssistantResponse) error {
		msg := response.Data.Attributes.StructuredMessage
		ev := exchangeEvent{message: &msg}
		if id := response.Data.Attributes.ConversationID; id != "" && id != conversation {
			conversation, ev.conversation = id, id
		}
		if msg.Content.Type == assistant.ContentClientToolCall {
			ev.execute = []ToolCall{toolCallOf(msg.Content)}
		}
		if !emit(ev) {
			return ctx.Err()
		}
		return nil
	})
	if cause := context.Cause(ctx); errors.As(cause, new(backendError)) {
		return conversation, cause
	}
	if err != nil {
		return conversation, backendError{err}
	}
	return conversation, nil
}

// The stream ends with the run, so its unfinished tools cannot report again.
func (x *streamExchange) final() bool { return true }

// The stream's only request opened it, so a stop has no request to change.
func (x *streamExchange) stop() {}

func (x *streamExchange) answer(response assistant.ClientToolResponse) {
	go func() {
		err := x.backend.SubmitToolResults(x.ctx, []assistant.ClientToolResponse{response})
		if err == nil {
			return
		}
		if resultMayBeObsolete(err) {
			// Root completion can retire child batches before the server
			// finishes cleanup and emits its authoritative terminal event.
			// Bound this grace period so a real conflict still fails.
			timer := time.NewTimer(30 * time.Second)
			defer timer.Stop()
			select {
			case <-x.ctx.Done():
				return
			case <-timer.C:
			}
		}
		// Cancelling the stream can wait on the server's cancellation, so
		// also fail the turn now, which stops the sibling calls at once.
		cause := backendError{err}
		x.fail(cause)
		x.emit(exchangeEvent{err: cause})
	}()
}

func resultMayBeObsolete(err error) bool {
	var apiErr *assistant.APIError
	return errors.Is(err, assistant.ErrNoActiveMultiAgentRun) ||
		errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusConflict || apiErr.StatusCode == http.StatusNotFound)
}
