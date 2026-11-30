package tui

import (
	"cmp"
	"testing"
	"time"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/tui/chat"
)

var lostAt = time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)

// The row stays silent for a short drop, then says Bits is reconnecting with
// moving dots, or still ones without motion.
func TestConnectionStatus(t *testing.T) {
	for _, test := range []struct {
		name     string
		after    time.Duration
		restored bool
		frame    int
		still    bool
		want     string
	}{
		{name: "short drop", after: 10*time.Second - time.Millisecond},
		{name: "one dot", after: 10 * time.Second, want: "Reconnecting."},
		{name: "two dots", after: 11 * time.Second, frame: 8, want: "Reconnecting.."},
		{name: "three dots", after: 11 * time.Second, frame: 16, want: "Reconnecting..."},
		{name: "one dot again", after: 11 * time.Second, frame: 24, want: "Reconnecting."},
		{name: "no motion", after: 11 * time.Second, frame: 8, still: true, want: "Reconnecting…"},
		{name: "restored", after: 30 * time.Second, restored: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := newSizedChatModel(t)
			m.state.Connection = agent.Connection{Lost: lostAt}
			if test.restored {
				m.state.Connection.Restored = lostAt.Add(20 * time.Second)
			}
			m.animActivity.frame = test.frame
			m.styles.Chat.Motion = !test.still
			if got := m.connectionStatus(lostAt.Add(test.after)).Text; got != test.want {
				t.Fatalf("status = %q, want %q", got, test.want)
			}
		})
	}
}

// One notice follows each outage long enough to have shown, right after the
// block it began after, and none follows a short drop or a turn given up on.
func TestObserveConnectionAnnouncesARestoreOnce(t *testing.T) {
	answer := agent.BlockID{Scope: agent.ScopeMessage, Key: "m1"}
	renamed := agent.BlockID{Scope: agent.ScopeMessage, Key: "m1-saved"}
	later := lostAt.Add(time.Minute)
	outage := func(lost time.Time, lasted time.Duration) agent.Connection {
		return agent.Connection{Lost: lost, Restored: lost.Add(lasted), After: answer}
	}
	replayed := outage(lostAt, 12*time.Second)
	replayed.After = renamed
	for _, test := range []struct {
		name   string
		states []agent.Connection
		want   int
		after  agent.BlockID // where the notices are, answer when zero
	}{
		{name: "short drop", states: []agent.Connection{{Lost: lostAt, After: answer}, outage(lostAt, 3*time.Second)}},
		{name: "long outage", states: []agent.Connection{{Lost: lostAt, After: answer}, outage(lostAt, 12*time.Second), outage(lostAt, 12*time.Second)}, want: 1},
		{name: "given up", states: []agent.Connection{{Lost: lostAt, After: answer}, {}}},
		{name: "two outages", states: []agent.Connection{outage(lostAt, 12*time.Second), {Lost: later, After: answer}, outage(later, 15*time.Second)}, want: 2},
		{name: "anchor renamed by a later replay", states: []agent.Connection{{Lost: lostAt, After: answer}, outage(lostAt, 12*time.Second), replayed}, want: 1, after: renamed},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := newSizedChatModel(t)
			for _, c := range test.states {
				m.state.Connection = c
				m.observeConnection(c.Lost.Add(time.Second))
			}
			got := 0
			for _, n := range m.notices {
				if n.Notice.Text != "Connection restored." {
					continue
				}
				got++
				if after := cmp.Or(test.after, answer); n.After != after || n.Notice.Level != chat.NoticeInfo {
					t.Errorf("notice = %+v, want info after %s", n, after)
				}
			}
			if got != test.want {
				t.Fatalf("restored notices = %d, want %d", got, test.want)
			}
		})
	}
}

// A drop wakes the transcript when the reconnecting row is due.
func TestObserveConnectionWakesWhenTheRowIsDue(t *testing.T) {
	m := newSizedChatModel(t)
	m.state.Connection = agent.Connection{Lost: lostAt}
	if m.observeConnection(lostAt.Add(time.Second)) == nil {
		t.Fatal("no wake-up for the reconnecting row")
	}
	if m.observeConnection(lostAt.Add(reconnectingDelay)) != nil {
		t.Fatal("a wake-up once the row already shows")
	}
}
