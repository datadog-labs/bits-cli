package fake

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"syscall"
	"time"

	"go.starlark.net/starlark"

	"github.com/datadog-labs/bits-cli/internal/assistant"
)

// remote_turn() runs scripts, whose environment holds the built-ins, so it
// joins them at init time like push_conversation().
func init() {
	builtins["remote_turn"] = starlark.NewBuiltin("remote_turn", builtinRemoteTurn)
}

// liveRound is the round a conversation is running now. Its messages are
// replayed after a started marker, as a subscription shows a running turn.
type liveRound struct {
	start  int                // index in conversation.messages of its first message
	marker assistant.Message  // its turn_status started marker
	cancel context.CancelFunc // cancels the running round on Stop
}

// subscriber is one open conversation subscription. Its queue is guarded by
// Fake.mu, so a message recorded while it attaches is either in its replay or
// queued, never both and never neither.
type subscriber struct {
	queue []assistant.Message
	wake  chan struct{}
}

func (s *subscriber) pushLocked(msg assistant.Message) {
	s.queue = append(s.queue, msg)
	select {
	case s.wake <- struct{}{}:
	default: // a wake-up is already pending
	}
}

func (c *conversation) broadcastLocked(msg assistant.Message) {
	for s := range c.subs {
		s.pushLocked(msg)
	}
}

func turnStatus(id, status string) assistant.Message {
	return assistant.AssistantMessage(id, assistant.Content{
		Type: assistant.ContentTurnStatus, TurnStatus: &assistant.TurnStatusPayload{Status: status},
	})
}

// runRound runs one round as the conversation's live round: subscribers see
// it start, its messages as they are recorded, and its end.
func (f *Fake) runRound(c *conversation, out *emitter, opts assistant.SendOptions, turn scriptTurn) error {
	// Marker ids come from the round's position, not nextID, so a round's
	// content ids stay the same with or without markers.
	f.mu.Lock()
	id := "turn-" + strconv.Itoa(len(c.messages))
	round := &liveRound{start: len(c.messages), marker: turnStatus(id+"-started", "started"), cancel: out.cancel}
	c.live = round
	c.broadcastLocked(round.marker)
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if c.live == round {
			c.live = nil
		}
		c.broadcastLocked(turnStatus(id+"-ended", "ended"))
	}()
	return f.runScript(c, out, opts, turn)
}

// errConnectionReset is what a client reads when the response it streams
// breaks, wrapped the way the real client reports it.
var errConnectionReset = fmt.Errorf("%w: read stream: %w", assistant.ErrStreamBroken,
	&net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET})

// subscribeConversation follows a conversation as the server does: it
// replays the saved messages, then the running round after its started
// marker, marks the replay complete, and sends later messages as they are
// recorded. Saved messages drop is_error, as history does.
func (f *Fake) subscribeConversation(ctx context.Context, id string, opts assistant.SubscribeOptions,
	fn func(assistant.Message) error,
) error {
	f.mu.Lock()
	c, ok := f.convs[id]
	if !ok {
		f.mu.Unlock()
		return &assistant.APIError{StatusCode: http.StatusNotFound, Title: "Not Found"}
	}
	if time.Now().Before(c.outageUntil) {
		f.mu.Unlock()
		return &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: network is unreachable")}
	}
	if c.refuse != 0 {
		f.mu.Unlock()
		return &assistant.APIError{StatusCode: c.refuse, Title: http.StatusText(c.refuse)}
	}
	saved := len(c.messages)
	if c.live != nil {
		saved = c.live.start
	}
	replay := make([]assistant.Message, 0, len(c.messages)+1)
	for _, msg := range c.messages[:saved] {
		msg.IsError = false
		replay = append(replay, msg)
	}
	if c.live != nil {
		replay = append(replay, c.live.marker)
		replay = append(replay, c.messages[saved:]...)
	}
	var s *subscriber
	if !opts.CloseAfterReplay {
		s = &subscriber{wake: make(chan struct{}, 1)}
		if c.subs == nil {
			c.subs = make(map[*subscriber]struct{})
		}
		c.subs[s] = struct{}{}
		defer func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			delete(c.subs, s)
		}()
	}
	f.mu.Unlock()

	replay = append(replay, assistant.AssistantMessage(assistant.ContentReplayComplete,
		assistant.Content{Type: assistant.ContentReplayComplete}))
	if err := emitAll(fn, replay); err != nil || s == nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.wake:
		}
		f.mu.Lock()
		batch := s.queue
		s.queue = nil
		f.mu.Unlock()
		if err := emitAll(fn, batch); err != nil {
			return err
		}
	}
}

// builtinDrop breaks the response stream while the turn runs on: the
// request fails as a dropped connection, and the rest of the turn is only
// seen through a subscription. For outage, subscribing fails as if the
// network were down; refuse then answers every later subscription with that
// status. Before the live part of a round it does nothing, like sleep.
func builtinDrop(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	outage := "0s"
	var refuse starlark.Value = starlark.None
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "outage?", &outage, "refuse?", &refuse); err != nil {
		return nil, err
	}
	d, err := time.ParseDuration(outage)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", b.Name(), err)
	}
	status := 0
	if refuse != starlark.None {
		n, ok := refuse.(starlark.Int)
		code, exact := n.Int64()
		if !ok || !exact || code < 400 || code > 599 {
			return nil, fmt.Errorf("%s: refuse must be a status from 400 to 599", b.Name())
		}
		status = int(code)
	}
	r := runOf(thread)
	if err := r.sideEffectError(b.Name()); err != nil {
		return nil, err
	}
	if !r.live() {
		return starlark.None, nil
	}
	r.fake.mu.Lock()
	r.conv.outageUntil, r.conv.refuse = time.Now().Add(d), status
	r.fake.mu.Unlock()
	r.out.drop()
	return starlark.None, nil
}

func (f *Fake) runRemoteTurn(ctx context.Context, c *conversation, prompt string, fn starlark.Callable) error {
	turnCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	turn := f.startTurn(c, prompt, fn, nil)
	out := &emitter{
		ctx:    turnCtx,
		delay:  f.Delay,
		convID: c.id,
		record: func(m assistant.Message) { f.record(turnCtx, c, m) },
		nextID: f.nextID,
		cancel: cancel,
	}
	return f.runRound(c, out, assistant.SendOptions{ConversationID: c.id}, turn)
}

// builtinRemoteTurn schedules fn to run as a turn started from another session
// on the current conversation after delay.
func builtinRemoteTurn(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var fnVal starlark.Value
	delayStr := "0s"
	var prompt string
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "fn", &fnVal, "delay?", &delayStr, "prompt?", &prompt); err != nil {
		return nil, err
	}
	fn, ok := fnVal.(starlark.Callable)
	if !ok {
		return nil, fmt.Errorf("%s: fn is a %s, want a function", b.Name(), fnVal.Type())
	}
	delay, err := time.ParseDuration(delayStr)
	if err != nil {
		return nil, fmt.Errorf("%s: delay: %w", b.Name(), err)
	}
	if delay < 0 {
		return nil, fmt.Errorf("%s: delay must not be negative", b.Name())
	}
	r := runOf(thread)
	if err := r.sideEffectError(b.Name()); err != nil {
		return nil, err
	}
	if !r.live() {
		return starlark.None, nil
	}
	fn.Freeze()
	if function, ok := fn.(*starlark.Function); ok {
		function.Globals().Freeze()
	}
	if prompt == "" {
		prompt = fn.Name() + "()"
	}
	f, c := r.fake, r.conv
	go func() {
		if delay > 0 {
			timer := time.NewTimer(delay)
			<-timer.C
		}
		if err := f.runRemoteTurn(context.Background(), c, prompt, fn); err != nil {
			// Background remote turns have no local caller; errors end the turn.
			return
		}
	}()
	return starlark.None, nil
}
