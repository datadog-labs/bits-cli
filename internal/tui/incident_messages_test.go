package tui

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/agent/fake"
	"github.com/datadog-labs/bits-cli/internal/assistant"
)

const incidentOrigin = "https://acme.us3.datadoghq.com"

// openIncident opens the card of the fake's incident from a link, in a
// terminal of height rows.
func openIncident(t *testing.T, height int) *Model {
	t.Helper()
	backend := originFake{Fake: &fake.Fake{ContinueDir: t.TempDir(), BundledFixtures: true}, origin: incidentOrigin}
	m := New(Config{
		Engine: agent.New(backend, agent.Config{}), Catalog: backend,
		OpenURL: func(context.Context, string) error { return nil },
	})
	m.Update(tea.WindowSizeMsg{Width: 100, Height: height})
	setConversationInput(m, `say("See [incident 42](/incidents/42), and more.")`)
	_, _ = m.submit()
	drainConversationRemote(t, m)
	m.View()
	m.selection.clicks.reset()
	p := labelAt(t, m, "incident 42,")
	m.Update(clickAt(p))
	_, cmd := m.Update(tea.MouseReleaseMsg(tea.Mouse{X: p.X, Y: p.Y, Button: tea.MouseLeft}))
	m.Update(msgOf[entityCardMsg](t, cmd))
	m.View()
	return m
}

// The incident card shows the incident's messages in its place, from the
// latest, scrolls them, and goes back to the card.
func TestIncidentMessages(t *testing.T) {
	const first, latest = "I'll take IC. Alex has the page for checkout.", "Rolling back to v2.13, 3 pods at a time."
	// Days ago, so the time shows with its day whenever the test runs.
	at := time.Now().Add(-72 * time.Hour)
	day := at.Format("Jan 2 15:04")
	// reply answers the read with messages.
	reply := func(t *testing.T, m *Model, read tea.Cmd, messages ...assistant.IncidentMessage) {
		t.Helper()
		msg := msgOf[incidentMessagesMsg](t, read)
		msg.messages = messages
		m.Update(msg)
	}
	for _, tc := range []struct {
		name string
		// unread leaves the read running.
		unread bool
		then   func(t *testing.T, m *Model, read tea.Cmd)
		shows  []string
		hides  []string
		closed bool
	}{
		{
			name: "while reading", unread: true,
			shows: []string{"Checkout errors incident:42  ● SEV-2 · active", "Reading messages…", " Back "},
			hides: []string{"Show messages"},
		},
		{name: "from the latest", then: func(t *testing.T, m *Model, _ tea.Cmd) {
			// A message's app link is a page of the org, as in the answer.
			if link := incidentOrigin + "/monitors/12345"; !strings.Contains(m.View().Content, link) {
				t.Errorf("no link to %s", link)
			}
		}, shows: []string{"Peter Caldwell · ", latest, "lines 6–11 of 11"}, hides: []string{first}},
		{name: "pgup scrolls back", then: func(_ *testing.T, m *Model, _ tea.Cmd) {
			m.Update(tea.KeyPressMsg{Code: tea.KeyPgUp})
		}, shows: []string{first, "lines 1–6 of 11"}, hides: []string{latest}},
		{name: "the wheel scrolls back", then: func(t *testing.T, m *Model, _ tea.Cmd) {
			p := labelAt(t, m, latest)
			for range 2 {
				m.Update(tea.MouseWheelMsg(tea.Mouse{X: p.X, Y: p.Y, Button: tea.MouseWheelUp}))
				m.View()
			}
		}, shows: []string{first}, hides: []string{latest}},
		{name: "a scroll while only the title shows keeps the latest", unread: true, then: func(t *testing.T, m *Model, read tea.Cmd) {
			m.Update(tea.WindowSizeMsg{Width: 100, Height: 12})
			m.Update(msgOf[incidentMessagesMsg](t, read))
			m.View()
			p := labelAt(t, m, "Checkout errors incident:42")
			for _, button := range []tea.MouseButton{tea.MouseWheelDown, tea.MouseWheelUp} {
				m.Update(tea.MouseWheelMsg(tea.Mouse{X: p.X, Y: p.Y, Button: button}))
			}
			m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
		}, shows: []string{latest}, hides: []string{first}},
		{name: "a message's markdown stays its own", unread: true, then: func(t *testing.T, m *Model, read tea.Cmd) {
			reply(t, m, read,
				assistant.IncidentMessage{Author: "Alice", At: at, Text: "logs:\n```\nsorry, too many clients"},
				assistant.IncidentMessage{Author: "Bob\nSmith", At: at, Text: "**rolled** back"})
		}, shows: []string{"Alice · " + day, "sorry, too many clients", "Bob Smith · " + day, "rolled back"}},
		{name: "a long name is cut before the time", unread: true, then: func(t *testing.T, m *Model, read tea.Cmd) {
			m.Update(tea.WindowSizeMsg{Width: 48, Height: 30})
			// Enough messages to scroll, so the panel counts the body's rows.
			reply(t, m, read, slices.Repeat([]assistant.IncidentMessage{
				{Author: "Alexandra Constantinople-Featherstonehaugh", At: at, Text: "on it"},
			}, 6)...)
		}, shows: []string{"… · " + day, " Back "}},
		{name: "esc shows the card", then: func(_ *testing.T, m *Model, _ tea.Cmd) {
			m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
		}, shows: []string{"Show messages", "service:checkout-api ›"}, hides: []string{latest}},
		{name: "back shows the card", then: func(t *testing.T, m *Model, _ tea.Cmd) {
			m.Update(clickAt(labelAt(t, m, " Back ")))
		}, shows: []string{"Show messages"}, hides: []string{latest}},
		{name: "a second esc closes the card", then: func(_ *testing.T, m *Model, _ tea.Cmd) {
			m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
			m.View()
			m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
		}, closed: true},
		{name: "a read for messages left is dropped", unread: true, then: func(t *testing.T, m *Model, read tea.Cmd) {
			m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
			m.View()
			m.Update(clickAt(labelAt(t, m, "Show messages")))
			m.Update(msgOf[incidentMessagesMsg](t, read))
		}, shows: []string{"Reading messages…"}, hides: []string{latest}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := openIncident(t, 30)
			_, read := m.Update(clickAt(labelAt(t, m, "Show messages")))
			if !tc.unread {
				m.Update(msgOf[incidentMessagesMsg](t, read))
			}
			m.View()
			if tc.then != nil {
				tc.then(t, m, read)
			}
			text := viewText(m)
			for _, want := range tc.shows {
				if !strings.Contains(text, want) {
					t.Errorf("%q not drawn in:\n%s", want, text)
				}
			}
			for _, unwanted := range tc.hides {
				if strings.Contains(text, unwanted) {
					t.Errorf("%q drawn in:\n%s", unwanted, text)
				}
			}
			if m.entityCard.open() == tc.closed {
				t.Errorf("card open = %v, want %v", m.entityCard.open(), !tc.closed)
			}
		})
	}
}
