package tui

import (
	"errors"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/agent/fake"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tui/editor"
)

// searchMenu opens the @ menu on the fake's search results, highlighting the
// item down rows below the first, in a terminal width cells wide.
func searchMenu(t *testing.T, width, down int) *Model {
	t.Helper()
	f := &fake.Fake{ContinueDir: t.TempDir(), BundledFixtures: true}
	m := New(Config{Engine: agent.New(f, agent.Config{}), Catalog: f})
	m.Update(tea.WindowSizeMsg{Width: width, Height: 30})
	results, err := f.SearchEntities(t.Context(), assistant.SearchEntitiesInput{RawQuery: "c"})
	if err != nil {
		t.Fatal(err)
	}
	m.entitySearchCache.put("c", results, time.Now())
	m.editor.Focus()
	m.Update(tea.PasteMsg{Content: "@c"})
	for range down {
		m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	}
	return m
}

// move moves the highlight with key and returns what the preview arms.
func move(m *Model, key rune) tea.Cmd {
	m.editor.Update(tea.KeyPressMsg{Code: key})
	return m.syncEntityPreview()
}

// rest lets the highlight rest and returns the lookup it starts, if any.
func rest(m *Model) tea.Cmd {
	_, cmd := m.Update(entityPreviewRestMsg{gen: m.preview.task.gen})
	return cmd
}

// sideRow is the side's cells of the menu's first row: its title. The row
// ends with the side, the frame's padding, and its border.
func sideRow(m *Model) string {
	rows := strings.Split(ansi.Strip(m.editor.MenuView()), "\n")
	if len(rows) < 2 {
		return ""
	}
	row := []rune(rows[1])
	end := len(row) - 3
	return strings.TrimSpace(string(row[max(0, end-entityPreviewWidth):max(0, end)]))
}

// The fake lists a monitor, then the checkout-api service, then an incident,
// a notebook, and a team.
func TestEntityPreview(t *testing.T) {
	const service = 1
	for _, tc := range []struct {
		name  string
		width int
		then  func(t *testing.T, m *Model)
		shows []string // in the menu
		side  string   // the side's first row holds it; "" for an empty side, "-" for none
	}{
		{name: "the title alone until the highlight rests", width: 110, side: "service:checkout-api"},
		{name: "moving onto an entity waits for the highlight to rest", width: 110, then: func(t *testing.T, m *Model) {
			if cmd := move(m, tea.KeyDown); !isTickCmd(cmd) {
				t.Error("moving onto the incident armed no rest")
			}
		}, side: "Checkout errors incident:42"},
		{name: "search results arriving get a preview", width: 110, then: func(t *testing.T, m *Model) {
			m.Update(tea.KeyPressMsg{Code: 'x', Text: "x"}) // "@cx": no results kept
			response := assistant.SearchEntitiesResponse{Entities: []assistant.SearchEntity{
				{CandidateID: "c1", EntityID: "42", EntityType: "incident", Title: "Checkout errors"},
			}}
			m.Update(entitySearchResultMsg{generation: m.entitySearchTask.gen, query: "cx", response: response})
		}, side: "Checkout errors incident:42"},
		{name: "looking up once it rests", width: 110, then: func(_ *testing.T, m *Model) { rest(m) }, side: "looking up…"},
		{name: "the card once found", width: 110, then: func(t *testing.T, m *Model) {
			m.Update(msgOf[entityPreviewMsg](t, rest(m)))
		}, shows: []string{"! 2 monitors alerting", "42.5 req/s"}, side: "Checkout API  ● critical"},
		{name: "an item without a card leaves the side empty", width: 110, then: func(_ *testing.T, m *Model) {
			m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
			m.Update(tea.KeyPressMsg{Code: tea.KeyDown}) // the notebook
		}},
		{name: "a found card shows again at once", width: 110, then: func(t *testing.T, m *Model) {
			m.Update(msgOf[entityPreviewMsg](t, rest(m)))
			move(m, tea.KeyDown)
			if cmd := move(m, tea.KeyUp); cmd != nil {
				t.Error("a found card waits for another rest")
			}
		}, side: "Checkout API  ● critical"},
		{name: "a reply for an item left is dropped", width: 110, then: func(t *testing.T, m *Model) {
			stale := msgOf[entityPreviewMsg](t, rest(m))
			m.Update(tea.KeyPressMsg{Code: tea.KeyDown}) // the incident
			rest(m)
			m.Update(stale)
			if !m.preview.task.running() {
				t.Error("the service's reply ended the incident's lookup")
			}
		}, side: "looking up…"},
		{name: "a failure shows but is not kept", width: 110, then: func(t *testing.T, m *Model) {
			failed := msgOf[entityPreviewMsg](t, rest(m))
			failed.err = errors.New("timeout")
			m.Update(failed)
			if sideRow(m) == "" || !strings.Contains(sideRow(m), "could not look up") {
				t.Errorf("side = %q, want the failure", sideRow(m))
			}
			move(m, tea.KeyDown)
			if cmd := move(m, tea.KeyUp); !isTickCmd(cmd) {
				t.Error("moving back onto the failed item armed no rest")
			}
			if cmd := rest(m); cmd == nil {
				t.Error("resting on the item again does not retry")
			}
		}, side: "looking up…"},
		{name: "a narrow terminal shows the menu alone and looks nothing up", width: 80, then: func(t *testing.T, m *Model) {
			if first := strings.Split(ansi.Strip(m.editor.MenuView()), "\n")[1]; strings.Contains(first, "service:checkout-api") {
				t.Errorf("first row = %q, want the monitor alone", first)
			}
			if cmd := move(m, tea.KeyDown); cmd != nil {
				t.Error("an entity the menu has no room to preview waits for a rest")
			}
		}, side: "-"},
		{name: "widening the terminal previews the highlighted entity", width: 80, then: func(t *testing.T, m *Model) {
			m.Update(tea.WindowSizeMsg{Width: 110, Height: 30})
			m.Update(msgOf[entityPreviewMsg](t, rest(m)))
		}, side: "Checkout API  ● critical"},
		{name: "a highlighted host shows its inventory card", width: 110, then: func(t *testing.T, m *Model) {
			m.Update(tea.KeyPressMsg{Code: 'x', Text: "x"}) // "@cx": no results kept
			response := assistant.SearchEntitiesResponse{Entities: []assistant.SearchEntity{
				{CandidateID: "c1", EntityID: "checkout-api", EntityType: "service", Name: "checkout-api"},
				{CandidateID: "c2", EntityID: "i-0a4f", EntityType: "host", Name: "i-0a4f"},
			}}
			m.Update(entitySearchResultMsg{generation: m.entitySearchTask.gen, query: "cx", response: response})
			move(m, tea.KeyDown)
			m.Update(msgOf[entityPreviewMsg](t, rest(m)))
		}, side: "host:i-0a4f  ● reporting"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := searchMenu(t, tc.width, service)
			height := lipgloss.Height(m.editor.MenuView())
			if tc.then != nil {
				tc.then(t, m)
			}
			menu := ansi.Strip(m.editor.MenuView())
			// The menu keeps its height whatever the highlight shows.
			if got := lipgloss.Height(menu); got != height && !strings.Contains(tc.name, "results arriving") && !strings.Contains(tc.name, "widening") && !strings.Contains(tc.name, "host") {
				t.Errorf("height = %d, want %d", got, height)
			}
			for _, want := range tc.shows {
				if !strings.Contains(menu, want) {
					t.Errorf("%q not drawn in:\n%s", want, menu)
				}
			}
			if side := sideRow(m); tc.side != "-" && (tc.side == "" && side != "" || !strings.Contains(side, tc.side)) {
				t.Errorf("side = %q, want %q in:\n%s", side, tc.side, menu)
			}
			// The side never changes the frame's width.
			m.editor.SetMenuSide(editor.MenuSide{})
			if got, want := lipgloss.Width(menu), lipgloss.Width(ansi.Strip(m.editor.MenuView())); got != want {
				t.Errorf("width = %d, want the plain menu's %d", got, want)
			}
		})
	}
}
