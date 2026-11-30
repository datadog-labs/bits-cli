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

// connectionView tells the user about a recovered outage once, next to what
// was last on screen when it began.
type connectionView struct {
	// announced identifies the outage whose restoration notice is noticeID.
	announced time.Time
	noticeID  uint64
}

type reconnectingTickMsg struct{}

// connectionStatus is the transcript's live last row: it says the turn is
// reconnecting once the outage has lasted reconnectingDelay.
func (m *Model) connectionStatus(now time.Time) chat.Notice {
	if !m.reconnectingShown(now) {
		return chat.Notice{}
	}
	if !m.styles.Chat.Motion {
		return notice(chat.NoticeWarn, nil, "Reconnecting…")
	}
	return notice(chat.NoticeWarn, nil, "Reconnecting%s", strings.Repeat(".", reconnectingDots(m.animActivity.frame)))
}

// reconnectingDots is how many dots the row shows at activity frame frame:
// one, two, three, then one again.
func reconnectingDots(frame int) int {
	return 1 + int(time.Duration(frame)*activityAnimInterval/reconnectingDotStep)%3
}

// reconnectingShown reports whether the reconnecting row shows at now.
func (m *Model) reconnectingShown(now time.Time) bool {
	c := m.state.Connection
	return c.Reconnecting() && now.Sub(c.Lost) >= reconnectingDelay
}

// reconnectingAnimationWanted moves the reconnecting row's dots while it
// shows, unless motion is off.
func (m *Model) reconnectingAnimationWanted(now time.Time) bool {
	return m.animationsVisible() && m.styles.Chat.Motion && m.reconnectingShown(now)
}

// observeConnection follows the state's connection at now: it wakes up when
// the reconnecting row is due, and posts one notice where an outage long
// enough to show began, once the turn is back.
func (m *Model) observeConnection(now time.Time) tea.Cmd {
	c := m.state.Connection
	switch {
	case c.Reconnecting():
		if wait := reconnectingDelay - now.Sub(c.Lost); wait > 0 {
			return tea.Tick(wait, func(time.Time) tea.Msg { return reconnectingTickMsg{} })
		}
	case !c.Restored.IsZero() && c.Restored.Sub(c.Lost) >= reconnectingDelay:
		if !c.Lost.Equal(m.conn.announced) {
			cmd := m.postNoticeAfter(c.After, notice(chat.NoticeInfo, nil, "Connection restored."))
			m.conn = connectionView{announced: c.Lost, noticeID: m.nextNoticeID}
			return cmd
		}
		// Confirmation can replace the anchor again after this notice is posted.
		for i, n := range m.notices {
			if n.ID == m.conn.noticeID {
				if n.After != c.After {
					m.notices[i].After = c.After
					if m.list != nil {
						m.syncTranscript()
					}
				}
				break
			}
		}
	}
	return nil
}
