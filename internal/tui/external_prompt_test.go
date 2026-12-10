package tui

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/agent/fake"
	"github.com/datadog-labs/bits-cli/internal/assistant"
)

const (
	externalWarning = "Prompt from an external link"
	externalReview  = " · review before pressing Enter"
)

func newExternalPromptModel(t *testing.T, prompt string) *Model {
	t.Helper()
	logout := func(context.Context) (bool, error, error) {
		t.Error("an external draft logged out")
		return false, nil, nil
	}
	// A tool gives /permissions a picker to open.
	tools, err := agent.NewToolSet(newApprovalTool())
	if err != nil {
		t.Fatal(err)
	}
	m := New(Config{Engine: agent.New(fake.New(), agent.Config{PermissionsMode: agent.ModeManual}), Tools: tools, ExternalPrompt: prompt, Logout: logout})
	_, _ = m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	_ = m.initChat()
	return m
}

// typeText sends text through Update one key at a time, as the terminal does.
func typeText(m *Model, text string) {
	for _, r := range text {
		_, _ = m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
}

// The draft waits for chat to be laid out, then fills the composer without
// starting a turn.
func TestExternalPromptFillsAfterFirstResize(t *testing.T) {
	m := New(Config{Engine: agent.New(fake.New(), agent.Config{}), ExternalPrompt: "hello"})
	_, _ = m.Update(tea.FocusMsg{})
	if got := m.editor.Value(); got != "" {
		t.Fatalf("editor = %q before the first resize, want empty", got)
	}
	_, _ = m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	_ = m.initChat()
	if got := m.editor.Value(); got != "hello" || !strings.Contains(screen(m), externalWarning) {
		t.Fatalf("editor = %q after the resize, want the draft under the warning:\n%s", got, screen(m))
	}
	if m.op.busy() || m.initialPrompt != "" || len(userTexts(m)) != 0 {
		t.Fatalf("operation = %v, initial prompt = %q, sent = %q; want nothing sent", m.op.kind, m.initialPrompt, userTexts(m))
	}
}

// While the warning shows, Enter sends the draft as text, whatever it looks
// like; once the composer is empty, input is parsed as usual again.
func TestExternalPromptWarning(t *testing.T) {
	cases := []struct {
		name   string
		prompt string
		keys   func(*Model)
		// warning is the expected warning row text; "" means none shows.
		warning  string
		editor   string
		sent     []string
		settings bool // the /permissions picker is open
	}{
		{name: "shown", prompt: "hello", warning: externalWarning + externalReview, editor: "hello"},
		{name: "kept while editing", prompt: "hello", keys: func(m *Model) { typeText(m, " there") }, warning: externalWarning + externalReview, editor: "hello there"},
		{name: "cleared by ctrl+c", prompt: "hello", keys: func(m *Model) { _, _ = m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}) }},
		{
			name: "cleared by deleting the draft", prompt: "hi",
			keys: func(m *Model) { press(m, tea.KeyBackspace, tea.KeyBackspace); typeText(m, "x") }, editor: "x",
		},
		{name: "cleared on send", prompt: "hello", keys: func(m *Model) { press(m, tea.KeyEnter) }, sent: []string{"hello"}},
		{name: "full access is text", prompt: "/permissions skip-permissions", keys: func(m *Model) { press(m, tea.KeyEnter) }, sent: []string{"/permissions skip-permissions"}},
		{name: "logout is text", prompt: "/logout", keys: func(m *Model) { press(m, tea.KeyEnter) }, sent: []string{"/logout"}},
		{name: "exit word is text", prompt: "exit", keys: func(m *Model) { press(m, tea.KeyEnter) }, sent: []string{"exit"}},
		{name: "new is text", prompt: "/new", keys: func(m *Model) { press(m, tea.KeyEnter) }, sent: []string{"/new"}},
		{
			// A loaded menu without the skill would keep a skill invocation.
			name: "client skill is text", prompt: "/skill:deploy now",
			keys: func(m *Model) {
				m.skillMenu.skills = map[string]agent.SkillSummary{}
				press(m, tea.KeyEnter)
			},
			sent: []string{"/skill:deploy now"},
		},
		{name: "skills library is text", prompt: "/skills-library:deploy", keys: func(m *Model) { press(m, tea.KeyEnter) }, sent: []string{"/skills-library:deploy"}},
		{
			// Editing a command opens the completion menu, whose Enter would
			// otherwise run the selected command.
			name: "completed command is text", prompt: "/logou",
			keys: func(m *Model) {
				typeText(m, "t")
				if !m.editor.MenuOpen() {
					t.Fatal("editing the command did not open the menu")
				}
				press(m, tea.KeyEnter)
			},
			sent: []string{"/logout"},
		},
		{
			name: "mention completes on enter", prompt: "ask",
			keys: func(m *Model) {
				typeText(m, " @check")
				_ = m.syncEntitySearch()
				m.applyEntitySearchResult(entitySearchResultMsg{
					generation: m.entitySearchTask.gen,
					query:      "check",
					response: assistant.SearchEntitiesResponse{Entities: []assistant.SearchEntity{{
						CandidateID: "candidate-1", EntityID: "checkout-api", EntityType: "service", Name: "checkout-api",
					}}},
				})
				press(m, tea.KeyEnter)
			},
			warning: externalWarning + externalReview, editor: "ask @checkout-api ",
		},
		{
			name: "commands run once cleared", prompt: "/logout",
			keys: func(m *Model) {
				_, _ = m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
				typeText(m, "/permissions")
				press(m, tea.KeyEnter)
			},
			settings: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newExternalPromptModel(t, tc.prompt)
			if tc.keys != nil {
				tc.keys(m)
			}
			drainConversationRemote(t, m)
			view := screen(m)
			if row := warningRow(view); row != tc.warning {
				t.Fatalf("warning = %q, want %q:\n%s", row, tc.warning, view)
			}
			if got := m.editor.Value(); got != tc.editor {
				t.Fatalf("editor = %q, want %q", got, tc.editor)
			}
			if got := userTexts(m); !slices.Equal(got, tc.sent) {
				t.Fatalf("sent = %q, want %q", got, tc.sent)
			}
			if got := m.engine.PermissionsMode(); got != agent.ModeManual {
				t.Fatalf("permissions = %q, want manual", got)
			}
			if m.loggedOut || m.op.loggingOut() || m.exitCard.open || m.picker != nil {
				t.Fatalf("logged out = %t, exit card = %t, picker = %t; want the session as it was", m.loggedOut || m.op.loggingOut(), m.exitCard.open, m.picker != nil)
			}
			if (m.commandPrompt != nil) != tc.settings {
				t.Fatalf("command prompt open = %t, want %t", m.commandPrompt != nil, tc.settings)
			}
		})
	}
}

// warningRow is the text of the external-link warning in view, or "".
func warningRow(view string) string {
	for line := range strings.SplitSeq(view, "\n") {
		if strings.Contains(line, externalWarning) {
			return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "!"))
		}
	}
	return ""
}

// The warning keeps saying where the draft came from at any chat width,
// dropping the hint and then the long wording before it truncates.
func TestExternalPromptWarningFitsWidth(t *testing.T) {
	for _, tc := range []struct {
		width int
		want  string
	}{
		{100, externalWarning + externalReview},
		{50, externalWarning},
		{20, "From a link"},
		{minimumChatWidth, "From a…"},
	} {
		m := newExternalPromptModel(t, "hello")
		_, _ = m.Update(tea.WindowSizeMsg{Width: tc.width, Height: 30})
		var row string
		for line := range strings.SplitSeq(screen(m), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "!  ") {
				row = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "!"))
			}
		}
		if row != tc.want {
			t.Errorf("width %d: warning = %q, want %q", tc.width, row, tc.want)
		}
	}
}

// A draft taller than the composer opens at its head, the text a reviewer
// reads first, with all of it still in the composer.
func TestExternalPromptOpensAtItsHead(t *testing.T) {
	lines := make([]string, 30)
	for i := range lines {
		lines[i] = "line " + strconv.Itoa(i)
	}
	draft := strings.Join(lines, "\n")
	m := newExternalPromptModel(t, draft)
	view := screen(m)
	if !strings.Contains(view, "line 0") || strings.Contains(view, "line 29") {
		t.Fatalf("view does not show the draft's head:\n%s", view)
	}
	if got := m.editor.Value(); got != draft {
		t.Fatalf("editor = %q, want the whole draft", got)
	}
}
