package tui

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/assistant"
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
			c := agent.Connection{Lost: lostAt}
			if test.restored {
				c.Restored = lostAt.Add(20 * time.Second)
			}
			m.state.Outages = []agent.Connection{c}
			m.animActivity.frame = test.frame
			m.terminal.styles.Chat.Motion = !test.still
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
	second := agent.BlockID{Scope: agent.ScopeMessage, Key: "m2-saved"}
	later := lostAt.Add(time.Minute)
	outage := func(lost time.Time, lasted time.Duration, after agent.BlockID) agent.Connection {
		return agent.Connection{Lost: lost, Restored: lost.Add(lasted), After: after}
	}
	for _, test := range []struct {
		name   string
		states [][]agent.Connection
		want   []agent.BlockID
	}{
		{
			name: "short drop",
			states: [][]agent.Connection{
				{{Lost: lostAt, After: answer}},
				{outage(lostAt, 3*time.Second, answer)},
			},
		},
		{
			name: "long outage",
			states: [][]agent.Connection{
				{{Lost: lostAt, After: answer}},
				{outage(lostAt, 12*time.Second, answer)},
				{outage(lostAt, 12*time.Second, answer)},
			},
			want: []agent.BlockID{answer},
		},
		{
			name: "given up",
			states: [][]agent.Connection{
				{{Lost: lostAt, After: answer}},
				nil,
			},
		},
		{
			name: "two outages with earlier anchor remapped by second replay",
			states: [][]agent.Connection{
				{outage(lostAt, 12*time.Second, answer)},
				{outage(lostAt, 12*time.Second, answer), {Lost: later, After: second}},
				{outage(lostAt, 12*time.Second, renamed), outage(later, 15*time.Second, second)},
			},
			want: []agent.BlockID{renamed, second},
		},
		{
			name: "earlier long outage remapped by a later short drop",
			states: [][]agent.Connection{
				{outage(lostAt, 12*time.Second, answer)},
				{outage(lostAt, 12*time.Second, answer), {Lost: later, After: second}},
				{outage(lostAt, 12*time.Second, renamed), outage(later, 2*time.Second, second)},
			},
			want: []agent.BlockID{renamed},
		},
		{
			name: "anchor renamed by a later replay",
			states: [][]agent.Connection{
				{{Lost: lostAt, After: answer}},
				{outage(lostAt, 12*time.Second, answer)},
				{outage(lostAt, 12*time.Second, renamed)},
			},
			want: []agent.BlockID{renamed},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := newSizedChatModel(t)
			for _, outages := range test.states {
				m.state.Outages = outages
				now := lostAt.Add(time.Second)
				if len(outages) > 0 {
					now = outages[len(outages)-1].Lost.Add(time.Second)
				}
				m.observeConnection(now)
			}
			var got []agent.BlockID
			for _, n := range m.notices {
				if n.Notice.Text != "Connection restored." {
					continue
				}
				if n.Notice.Level != chat.NoticeInfo {
					t.Errorf("notice = %+v, want info level", n)
				}
				got = append(got, n.After)
			}
			if !slices.Equal(got, test.want) {
				t.Fatalf("restored notice anchors = %v, want %v", got, test.want)
			}
		})
	}
}

// When a second outage in the same turn replays and replaces the first outage's
// block id, the earlier restoration notice stays after the first part instead
// of dropping below the rest of the answer and subsequent prompts.
func TestObserveConnectionMultipleOutagesRenderInPlace(t *testing.T) {
	m := newSizedChatModel(t)
	block := func(id string, role assistant.Role, content string) agent.Block {
		return agent.Block{
			ID:       agent.BlockID{Scope: agent.ScopeMessage, Key: id},
			Role:     role,
			Kind:     assistant.KindText,
			Complete: true,
			Markdown: &assistant.MarkdownPayload{Content: content},
		}
	}
	t2 := lostAt.Add(time.Minute)

	// Outage 1 recovers on replay1-1.
	b1 := block("replay1-1", assistant.RoleAssistant, "FIRST PART")
	m.state.Blocks = []agent.Block{block("u1", assistant.RoleUser, "FIRST PROMPT"), b1}
	m.state.Outages = []agent.Connection{{Lost: lostAt, Restored: lostAt.Add(12 * time.Second), After: b1.ID}}
	m.syncTranscript()
	m.observeConnection(lostAt.Add(12 * time.Second))

	// Outage 2 replays the turn with new block IDs, followed by a second prompt.
	r1 := block("replay2-1", assistant.RoleAssistant, "FIRST PART")
	r2 := block("replay2-2", assistant.RoleAssistant, "SECOND PART")
	r3 := block("replay2-3", assistant.RoleAssistant, "FINAL PART")
	u2 := block("u2", assistant.RoleUser, "NEXT PROMPT")
	m.state.Blocks = []agent.Block{block("u1", assistant.RoleUser, "FIRST PROMPT"), r1, r2, r3, u2}
	m.state.Outages = []agent.Connection{
		{Lost: lostAt, Restored: lostAt.Add(12 * time.Second), After: r1.ID},
		{Lost: t2, Restored: t2.Add(15 * time.Second), After: r2.ID},
	}
	m.syncTranscript()
	m.observeConnection(t2.Add(15 * time.Second))

	doc := ansi.Strip(m.list.Document())
	order := []string{
		"FIRST PROMPT",
		"FIRST PART",
		"Connection restored.",
		"SECOND PART",
		"Connection restored.",
		"FINAL PART",
		"NEXT PROMPT",
	}
	pos := 0
	for _, want := range order {
		rel := strings.Index(doc[pos:], want)
		if rel < 0 {
			t.Fatalf("%q missing or out of order in transcript:\n%s", want, doc)
		}
		pos += rel + len(want)
	}
}

// A drop wakes the transcript when the reconnecting row is due.
func TestObserveConnectionWakesWhenTheRowIsDue(t *testing.T) {
	m := newSizedChatModel(t)
	m.state.Outages = []agent.Connection{{Lost: lostAt}}
	if m.observeConnection(lostAt.Add(time.Second)) == nil {
		t.Fatal("no wake-up for the reconnecting row")
	}
	if m.observeConnection(lostAt.Add(reconnectingDelay)) != nil {
		t.Fatal("a wake-up once the row already shows")
	}
}
