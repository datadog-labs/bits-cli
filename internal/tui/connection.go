package tui

import (
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/datadog-labs/bits-cli/internal/tui/chat"
)

// reconnectingDelay is how long an outage must last before the transcript
// says so: shorter drops recover on their own and stay silent.
const reconnectingDelay = 10 * time.Second

// reconnectingDotStep is how long each of the reconnecting row's dots lasts.
const reconnectingDotStep = 400 * time.Millisecond

// connectionNotice links one outage to the restoration notice posted for it.
type connectionNotice struct {
	lost     time.Time
	noticeID uint64
}

// connectionView tells the user about each recovered outage once, next to what
// was last on screen when it began.
type connectionView struct {
	notices []connectionNotice
}

type reconnectingTickMsg struct{}

// connectionStatus is the transcript's live last row: it says the turn is
// reconnecting once the outage has lasted reconnectingDelay.
func (m *Model) connectionStatus(now time.Time) chat.Notice {
	if !m.reconnectingShown(now) {
		return chat.Notice{}
	}
	if !m.terminal.styles.Chat.Motion {
		return notice(chat.NoticeWarn, nil, "Reconnecting…")
	}
	// One, two, three dots, then one again as the activity frame advances.
	dots := 1 + int(time.Duration(m.animActivity.frame)*activityAnimInterval/reconnectingDotStep)%3
	return notice(chat.NoticeWarn, nil, "Reconnecting%s", strings.Repeat(".", dots))
}

// reconnectingShown reports whether the reconnecting row shows at now.
func (m *Model) reconnectingShown(now time.Time) bool {
	c := m.state.Connection()
	return c.Reconnecting() && now.Sub(c.Lost) >= reconnectingDelay
}

// reconnectingAnimationWanted moves the reconnecting row's dots while it
// shows, unless motion is off.
func (m *Model) reconnectingAnimationWanted(now time.Time) bool {
	return m.animationsVisible() && m.terminal.styles.Chat.Motion && m.reconnectingShown(now)
}

// observeConnection follows the state's outages at now: it wakes up when
// the reconnecting row is due, posts one notice where each outage long
// enough to show began once the turn is back, and keeps earlier notices
// anchored when later replays replace their blocks.
func (m *Model) observeConnection(now time.Time) tea.Cmd {
	var cmds []tea.Cmd
	synced := false
	for _, c := range m.state.Outages {
		switch {
		case c.Reconnecting():
			if wait := reconnectingDelay - now.Sub(c.Lost); wait > 0 {
				cmds = append(cmds, tea.Tick(wait, func(time.Time) tea.Msg { return reconnectingTickMsg{} }))
			}
		case !c.Restored.IsZero() && c.Restored.Sub(c.Lost) >= reconnectingDelay:
			var id uint64
			for _, seen := range m.conn.notices {
				if seen.lost.Equal(c.Lost) {
					id = seen.noticeID
					break
				}
			}
			if id == 0 {
				if cmd := m.postNoticeAfter(c.After, notice(chat.NoticeInfo, nil, "Connection restored.")); cmd != nil {
					cmds = append(cmds, cmd)
				}
				m.conn.notices = append(m.conn.notices, connectionNotice{lost: c.Lost, noticeID: m.nextNoticeID})
				synced = false
				continue
			}
			// Later replays in the same turn can replace earlier anchors too.
			for i, n := range m.notices {
				if n.ID == id {
					if n.After != c.After {
						m.notices[i].After = c.After
						synced = true
					}
					break
				}
			}
		}
	}
	if synced && m.list != nil {
		m.syncTranscript()
	}
	return tea.Batch(cmds...)
}
