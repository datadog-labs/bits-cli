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
	"github.com/datadog-labs/bits-cli/internal/tui/chat"
	"github.com/datadog-labs/bits-cli/internal/tui/editor"
)

const (
	externalWarning = "Prompt from an external link"
	externalReview  = " · review before pressing Enter"
	externalShort   = "Link draft"
)

// numberedLines is n lines numbered from 1.
func numberedLines(n int) string {
	lines := make([]string, n)
	for i := range lines {
		lines[i] = "line " + strconv.Itoa(i+1)
	}
	return strings.Join(lines, "\n")
}

func newExternalPromptModel(t *testing.T, prompt string, width, height int) *Model {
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
	_, _ = m.Update(tea.WindowSizeMsg{Width: width, Height: height})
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
		width  int // 0 is 100 columns
		keys   func(*Model)
		// warning is the expected warning row text; "" means none shows.
		warning  string
		editor   string
		sent     []string
		settings bool // the /permissions picker is open
	}{
		{name: "shown", prompt: "hello", warning: externalWarning + externalReview, editor: "hello"},
		{name: "narrow keeps the source", prompt: "hello", width: 20, warning: externalShort, editor: "hello"},
		{name: "narrowest keeps the source", prompt: "hello", width: minimumChatWidth, warning: externalShort, editor: "hello"},
		// Eight of twenty lines show, from the first.
		{name: "long draft opens at its start", prompt: numberedLines(20), warning: externalWarning + " · ↓ 12 lines below" + externalReview, editor: numberedLines(20)},
		{name: "one more line", prompt: numberedLines(9), warning: externalWarning + " · ↓ 1 line below" + externalReview, editor: numberedLines(9)},
		{
			// At this width the advice does not fit beside both counts, so it
			// is dropped first.
			name: "counts follow the cursor", prompt: numberedLines(20), width: 90,
			keys:    func(m *Model) { press(m, slices.Repeat([]rune{tea.KeyDown}, 8)...) },
			warning: externalWarning + " · ↑ 1 line above · ↓ 11 lines below", editor: numberedLines(20),
		},
		{
			name: "only rows above at the end", prompt: numberedLines(20),
			keys:    func(m *Model) { press(m, slices.Repeat([]rune{tea.KeyDown}, 19)...) },
			warning: externalWarning + " · ↑ 12 lines above" + externalReview, editor: numberedLines(20),
		},
		{
			// The text sits under blank rows, out of view.
			name: "text below blank rows", prompt: strings.Repeat("\n", 15) + "hidden",
			warning: externalWarning + " · ↓ 8 lines below" + externalReview, editor: strings.Repeat("\n", 15) + "hidden",
		},
		{
			name: "blank rows above", prompt: strings.Repeat("\n", 15) + "hidden",
			keys:    func(m *Model) { press(m, slices.Repeat([]rune{tea.KeyDown}, 15)...) },
			warning: externalWarning + " · ↑ 8 lines above" + externalReview, editor: strings.Repeat("\n", 15) + "hidden",
		},
		{
			// Wrapped rows count, not logical lines: one line of 200 words
			// takes 11 rows of up to 19 at this width.
			name: "wrapped rows count", prompt: strings.TrimSpace(strings.Repeat("word ", 200)),
			warning: externalWarning + " · ↓ 3 lines below" + externalReview, editor: strings.TrimSpace(strings.Repeat("word ", 200)),
		},
		{name: "count before advice", prompt: numberedLines(20), width: 60, warning: externalWarning + " · ↓ 12 lines below", editor: numberedLines(20)},
		{
			name: "short counts", prompt: numberedLines(20), width: 36,
			keys:    func(m *Model) { press(m, slices.Repeat([]rune{tea.KeyDown}, 8)...) },
			warning: externalShort + " ↑1 ↓11", editor: numberedLines(20),
		},
		{name: "short label keeps the count", prompt: numberedLines(20), width: 36, warning: externalShort + " ↓12", editor: numberedLines(20)},
		{name: "narrow count keeps the source", prompt: numberedLines(20), width: 20, warning: externalShort + " ↓12", editor: numberedLines(20)},
		// The narrowest row trades the counts for an arrow in the indent.
		{name: "narrowest cue below", prompt: strings.Repeat("\n", 15) + "hidden", width: minimumChatWidth, warning: "↓ " + externalShort, editor: strings.Repeat("\n", 15) + "hidden"},
		{
			name: "narrowest cue both ways", prompt: strings.Repeat("\n", 15) + "hidden", width: minimumChatWidth,
			keys:    func(m *Model) { press(m, slices.Repeat([]rune{tea.KeyDown}, 10)...) },
			warning: "↕ " + externalShort, editor: strings.Repeat("\n", 15) + "hidden",
		},
		{
			name: "narrowest cue above", prompt: strings.Repeat("\n", 15) + "hidden", width: minimumChatWidth,
			keys:    func(m *Model) { press(m, slices.Repeat([]rune{tea.KeyDown}, 15)...) },
			warning: "↑ " + externalShort, editor: strings.Repeat("\n", 15) + "hidden",
		},
		{name: "no enter advice while a card has the keys", prompt: "hello", keys: func(m *Model) { _ = m.openEntityCard(chat.LinkHit{}) }, warning: externalWarning, editor: "hello"},
		{name: "opens at the start", prompt: "hello", keys: func(m *Model) { typeText(m, "say ") }, warning: externalWarning + externalReview, editor: "say hello"},
		{name: "kept while editing", prompt: "hello", keys: func(m *Model) { press(m, tea.KeyEnd); typeText(m, " there") }, warning: externalWarning + externalReview, editor: "hello there"},
		{name: "cleared by ctrl+c", prompt: "hello", keys: func(m *Model) { _, _ = m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}) }},
		{
			name: "cleared by deleting the draft", prompt: "hi",
			keys: func(m *Model) { press(m, tea.KeyEnd, tea.KeyBackspace, tea.KeyBackspace); typeText(m, "x") }, editor: "x",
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
				press(m, tea.KeyEnd)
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
				press(m, tea.KeyEnd)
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
			width := tc.width
			if width == 0 {
				width = 100
			}
			m := newExternalPromptModel(t, tc.prompt, width, 30)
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
		if strings.Contains(line, externalWarning) || strings.Contains(line, externalShort) {
			return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "!"))
		}
	}
	return ""
}

// On the shortest screen the warning's row comes out of the composer's, so
// every line of a draft scrolls into view and the frame fits the terminal.
func TestExternalPromptReachableOnShortScreen(t *testing.T) {
	m := newExternalPromptModel(t, numberedLines(5), 40, minimumChatHeight)
	for i := 1; i <= 5; i++ {
		if i > 1 {
			press(m, tea.KeyDown)
		}
		view := screen(m)
		if rows := strings.Count(view, "\n") + 1; rows != minimumChatHeight || !strings.Contains(view, "line "+strconv.Itoa(i)) || warningRow(view) == "" {
			t.Fatalf("at line %d, view is %d rows, want %d with the line and the warning:\n%s", i, rows, minimumChatHeight, view)
		}
	}
}

// Narrowing can wrap a loaded draft past the rows the composer loads; the
// count must still see the rows below, or text would hide unflagged.
func TestExternalPromptCountsPastTheLoadLimit(t *testing.T) {
	m := newExternalPromptModel(t, strings.Repeat("界", 5000), 200, 30)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 20, Height: 30})
	_, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnd, Mod: tea.ModCtrl})
	// 5,000 two-column runes take 556 rows of 9; 8 show.
	if row := warningRow(screen(m)); row != externalShort+" ↑548" {
		t.Fatalf("warning = %q at the end, want rows above and none below", row)
	}
	// Scrolled up a little from the end, the view is past the rows the
	// composer loads, with rows below it. Both counts no longer fit, so the
	// cue is an arrow beside the label.
	press(m, slices.Repeat([]rune{tea.KeyUp}, 20)...)
	if row := warningRow(screen(m)); row != "↕ "+externalShort {
		t.Fatalf("warning = %q, want rows above and below", row)
	}
}

// A draft the composer cannot hold whole is never loaded cut: it waits, under
// one notice, until the terminal is wide enough to hold it and the composer is
// empty, so it never replaces what the user typed or attached meanwhile, and
// only while the conversation the link opened is the active one.
func TestExternalPromptTooLongWaits(t *testing.T) {
	const tooLong = "The link's prompt is too long to show and was not loaded."
	// Two columns a rune: more rows than the composer holds at 20 or 21
	// columns.
	prompt := strings.Repeat("界", 5000)
	attachment := editor.Attachment{Type: "service", ID: "api", Label: "API"}
	for _, tc := range []struct {
		name        string
		meanwhile   func(*Model)
		editor      string
		attachments int
		marked      bool // the draft loaded
		pending     bool // the draft still waits
		notices     int
	}{
		{name: "loads once wide enough", editor: prompt, marked: true, notices: 1},
		{name: "keeps typed text", meanwhile: func(m *Model) { typeText(m, "mine") }, editor: "mine", pending: true, notices: 1},
		{name: "keeps an attachment", meanwhile: func(m *Model) { m.editor.AddAttachment(attachment) }, attachments: 1, pending: true, notices: 1},
		// The draft was written for the conversation the link opened; its
		// notice goes with that transcript.
		{name: "dropped by another conversation", meanwhile: func(m *Model) { _ = m.startNewConversation() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newExternalPromptModel(t, prompt, 20, 30)
			_, _ = m.Update(tea.WindowSizeMsg{Width: 21, Height: 30})
			notices := func() int {
				n := 0
				for _, item := range m.notices {
					if item.Notice.Text == tooLong {
						n++
					}
				}
				return n
			}
			if got := m.editor.Value(); got != "" || m.externalPrompt.marked || notices() != 1 {
				t.Fatalf("editor = %d runes, marked = %t, notices = %d; want empty, unmarked, one notice", len([]rune(got)), m.externalPrompt.marked, notices())
			}
			if tc.meanwhile != nil {
				tc.meanwhile(m)
			}
			_, _ = m.Update(tea.WindowSizeMsg{Width: 200, Height: 30})
			got := m.editor.Value()
			if got != tc.editor || len(m.editor.Attachments()) != tc.attachments || m.externalPrompt.marked != tc.marked || (m.externalPrompt.pending != "") != tc.pending {
				t.Fatalf("editor = %.20q (%d runes), attachments = %d, marked = %t, pending = %t; want %.20q, %d, %t, %t",
					got, len([]rune(got)), len(m.editor.Attachments()), m.externalPrompt.marked, m.externalPrompt.pending != "", tc.editor, tc.attachments, tc.marked, tc.pending)
			}
			if notices() != tc.notices || len(userTexts(m)) != 0 {
				t.Fatalf("notices = %d, sent = %d; want %d and nothing sent", notices(), len(userTexts(m)), tc.notices)
			}
		})
	}
}
