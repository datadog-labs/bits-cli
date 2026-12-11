package fake

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/datadog-labs/bits-cli/internal/assistant"
)

var errSeenEnd = errors.New("seen the round's end")

// tokens summarizes subscribed messages, merging consecutive answer
// fragments so a lost or repeated fragment shows in the text.
func tokens(messages []assistant.Message) []string {
	var out []string
	text := false
	for _, msg := range messages {
		switch {
		case msg.Role == "user":
			out, text = append(out, "user"), false
		case msg.Content.Type == assistant.ContentTurnStatus:
			out, text = append(out, msg.Content.TurnStatus.Status), false
		case msg.Content.Type == assistant.ContentReplayComplete:
			out, text = append(out, "replay"), false
		case msg.Results != nil:
			out, text = append(out, "usage"), false
		case msg.Content.Markdown != nil && text:
			out[len(out)-1] += msg.Content.Markdown.Content
		case msg.Content.Markdown != nil:
			out, text = append(out, msg.Content.Markdown.Content), true
		}
	}
	return out
}

// subscribe collects a subscription until it closes or the round ends.
func subscribe(f *Fake, id string, opts assistant.SubscribeOptions) ([]string, error) {
	var got []assistant.Message
	err := f.Subscribe(context.Background(), id, opts, func(msg assistant.Message) error {
		got = append(got, msg)
		if msg.Content.TurnStatus != nil && msg.Content.TurnStatus.Status == "ended" {
			return errSeenEnd
		}
		return nil
	})
	return tokens(got), err
}

// A drop breaks the response after the output so far, and a subscription
// shows the rest: the running round after its started marker, then live
// messages until its end, each exactly once.
func TestDropLeavesTheTurnRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &Fake{Delay: time.Second}
		var streamed []assistant.Message
		id, err := f.Send(context.Background(), `say("First part. "); drop(); say("Second part.")`, assistant.SendOptions{},
			func(ar assistant.AssistantResponse) error {
				streamed = append(streamed, ar.Data.Attributes.StructuredMessage)
				return nil
			})
		if !errors.Is(err, assistant.ErrStreamBroken) {
			t.Fatalf("Send = %v, want a broken stream", err)
		}
		if got := tokens(streamed); !slices.Equal(got, []string{"First part. "}) {
			t.Fatalf("streamed = %q, want only the output before the drop", got)
		}

		snapshot, err := subscribe(f, id, assistant.SubscribeOptions{CloseAfterReplay: true})
		if want := []string{"user", "started", "First part. ", "replay"}; err != nil || !slices.Equal(snapshot, want) {
			t.Fatalf("snapshot = %q (%v), want %q", snapshot, err, want)
		}
		followed, err := subscribe(f, id, assistant.SubscribeOptions{})
		want := []string{"user", "started", "First part. ", "replay", "Second part.", "usage", "ended"}
		if !errors.Is(err, errSeenEnd) || !slices.Equal(followed, want) {
			t.Fatalf("followed = %q (%v), want %q", followed, err, want)
		}

		// Once the round is over, its messages replay as saved, unmarked.
		snapshot, err = subscribe(f, id, assistant.SubscribeOptions{CloseAfterReplay: true})
		if want := []string{"user", "First part. Second part.", "usage", "replay"}; err != nil || !slices.Equal(snapshot, want) {
			t.Fatalf("snapshot after the round = %q (%v), want %q", snapshot, err, want)
		}
	})
}

// Before a drop, cancelling the request still stops the turn, as Esc does.
func TestCancelBeforeDropStopsTheTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &Fake{Delay: time.Second}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		id, err := f.Send(ctx, `say("First part. "); say("never sent"); drop()`, assistant.SendOptions{}, func(assistant.AssistantResponse) error {
			cancel()
			return nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Send = %v, want context.Canceled", err)
		}
		snapshot, err := subscribe(f, id, assistant.SubscribeOptions{CloseAfterReplay: true})
		if err != nil || slices.Contains(snapshot, "started") || slices.ContainsFunc(snapshot, func(s string) bool { return strings.Contains(s, "never") }) {
			t.Fatalf("snapshot = %q (%v), want a stopped round", snapshot, err)
		}
	})
}

// After a drop, a successful Stop cancels the detached round so no later
// output is recorded, while a failed Stop leaves the round running.
func TestStopAfterDropStopsTheTurn(t *testing.T) {
	for _, test := range []struct {
		name     string
		script   string
		wantFail bool
		want     []string
	}{
		{
			name:   "stop cancels the turn",
			script: `say("First part. "); drop(); say("never recorded")`,
			want:   []string{"user", "First part. ", "replay"},
		},
		{
			name:     "failed stop leaves the turn running",
			script:   `fail_stop(); say("First part. "); drop(); say("Second part.")`,
			wantFail: true,
			want:     []string{"user", "First part. Second part.", "usage", "replay"},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := &Fake{Delay: time.Second}
				id, err := f.Send(context.Background(), test.script, assistant.SendOptions{}, func(assistant.AssistantResponse) error {
					return nil
				})
				if !errors.Is(err, assistant.ErrStreamBroken) {
					t.Fatalf("Send = %v, want a broken stream", err)
				}
				stopErr := f.Stop(context.Background(), id)
				if (stopErr != nil) != test.wantFail {
					t.Fatalf("Stop = %v, want error %v", stopErr, test.wantFail)
				}
				if test.wantFail {
					if _, err := subscribe(f, id, assistant.SubscribeOptions{}); !errors.Is(err, errSeenEnd) {
						t.Fatalf("subscribe = %v, want the round to finish", err)
					}
				} else {
					synctest.Wait()
				}
				snapshot, err := subscribe(f, id, assistant.SubscribeOptions{CloseAfterReplay: true})
				if err != nil || !slices.Equal(snapshot, test.want) {
					t.Fatalf("snapshot = %q (%v), want %q", snapshot, err, test.want)
				}
			})
		})
	}
}

// When an older dropped round finishes after a newer round has started on the
// same conversation, the older round still emits its ended marker without
// clearing the newer round as the live round.
func TestOlderDroppedRoundDoesNotClearNewerLiveRound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &Fake{Delay: time.Second}
		id, err := f.Send(context.Background(), `say("old "); drop(); sleep("2s"); say("tail")`, assistant.SendOptions{},
			func(assistant.AssistantResponse) error { return nil })
		if !errors.Is(err, assistant.ErrStreamBroken) {
			t.Fatalf("first Send = %v, want a broken stream", err)
		}
		if _, err := f.Send(context.Background(), `say("new "); drop(); sleep("10s"); say("never recorded")`, assistant.SendOptions{ConversationID: id},
			func(assistant.AssistantResponse) error { return nil }); !errors.Is(err, assistant.ErrStreamBroken) {
			t.Fatalf("second Send = %v, want a broken stream", err)
		}

		// Wait for the older round to finish and broadcast its ended marker.
		if _, err := subscribe(f, id, assistant.SubscribeOptions{}); !errors.Is(err, errSeenEnd) {
			t.Fatalf("subscribe = %v, want the older round to emit ended", err)
		}

		// The newer round is still live, so snapshots still include its started marker.
		snapshot, err := subscribe(f, id, assistant.SubscribeOptions{CloseAfterReplay: true})
		if err != nil || !slices.Contains(snapshot, "started") {
			t.Fatalf("snapshot while newer round runs = %q (%v), want started marker", snapshot, err)
		}

		// Stop must still cancel the newer round so its later output is never recorded.
		if err := f.Stop(context.Background(), id); err != nil {
			t.Fatalf("Stop = %v", err)
		}
		synctest.Wait()
		snapshot, err = subscribe(f, id, assistant.SubscribeOptions{CloseAfterReplay: true})
		if err != nil || slices.Contains(snapshot, "started") || slices.ContainsFunc(snapshot, func(s string) bool { return strings.Contains(s, "never") }) {
			t.Fatalf("snapshot after Stop = %q (%v), want the newer round stopped before later output", snapshot, err)
		}
	})
}

// remote_turn schedules a turn from another session on the open conversation:
// subscribers receive the reflected prompt, started marker, streamed output,
// and ended marker after the delay, and later snapshots replay it as saved.
func TestRemoteTurnBroadcastsToSubscribers(t *testing.T) {
	for _, test := range []struct {
		name     string
		script   string
		wantLive []string
		wantCall string
	}{
		{
			name:   "stream_answer",
			script: `load("remote.star", "stream_answer"); stream_answer(delay="1s")`,
			wantLive: []string{
				"user", "Waiting for a turn from another session.", "usage", "replay",
				"user", "started", "This turn started in another session and streamed live.", "usage", "ended",
			},
		},
		{
			name:   "remote_client_call",
			script: `load("remote.star", "remote_client_call"); remote_client_call(delay="1s")`,
			wantLive: []string{
				"user", "Waiting for a remote client tool call.", "usage", "replay",
				"user", "started", "Requesting a client tool from another session. ", "usage", "ended",
			},
			wantCall: "read_file",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := &Fake{BundledFixtures: true}
				id, err := f.Send(context.Background(), test.script, assistant.SendOptions{}, func(assistant.AssistantResponse) error {
					return nil
				})
				if err != nil {
					t.Fatalf("Send: %v", err)
				}
				var got []assistant.Message
				err = f.Subscribe(context.Background(), id, assistant.SubscribeOptions{}, func(msg assistant.Message) error {
					got = append(got, msg)
					if msg.Content.TurnStatus != nil && msg.Content.TurnStatus.Status == "ended" {
						return errSeenEnd
					}
					return nil
				})
				if !errors.Is(err, errSeenEnd) || !slices.Equal(tokens(got), test.wantLive) {
					t.Fatalf("live = %q (%v), want %q", tokens(got), err, test.wantLive)
				}
				if test.wantCall != "" {
					found := slices.ContainsFunc(got, func(m assistant.Message) bool {
						return m.Content.Type == assistant.ContentClientToolCall && m.Content.Tool != nil && m.Content.Tool.Metadata != nil && m.Content.Tool.Metadata.Name == test.wantCall
					})
					if !found {
						t.Fatalf("missing client tool call %q in remote turn", test.wantCall)
					}
				}
				snapshot, err := subscribe(f, id, assistant.SubscribeOptions{CloseAfterReplay: true})
				if err != nil || slices.Contains(snapshot, "started") || !slices.Contains(snapshot, test.wantLive[6]) {
					t.Fatalf("snapshot after remote turn = %q (%v)", snapshot, err)
				}
			})
		})
	}
}
