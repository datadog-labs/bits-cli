package tui

import (
	"context"
	"fmt"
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
	// The rows for a draft waiting to load.
	externalWaiting     = "The link's prompt loads once the composer is empty and Bits is idle"
	externalWaitingTiny = "Link: wait"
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
	// The counts follow from how many draft rows the composer shows.
	shown := shownRows(t)
	count := func(arrow string, n int, where string) string {
		if n == 1 {
			return fmt.Sprintf(" · %s 1 line %s", arrow, where)
		}
		return fmt.Sprintf(" · %s %d lines %s", arrow, n, where)
	}
	below := func(n int) string { return count("↓", n, "below") }
	above := func(n int) string { return count("↑", n, "above") }
	blank := strings.Repeat("\n", 15) + "hidden" // 16 rows, the text last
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
		{name: "long draft opens at its start", prompt: numberedLines(20), warning: externalWarning + below(20-shown) + externalReview, editor: numberedLines(20)},
		{name: "one more line", prompt: numberedLines(shown + 1), warning: externalWarning + below(1) + externalReview, editor: numberedLines(shown + 1)},
		{
			// At this width the advice does not fit beside both counts, so it
			// is dropped first.
			name: "counts follow the cursor", prompt: numberedLines(20), width: 90,
			keys:    func(m *Model) { press(m, slices.Repeat([]rune{tea.KeyDown}, shown)...) },
			warning: externalWarning + above(1) + below(20-shown-1), editor: numberedLines(20),
		},
		{
			name: "only rows above at the end", prompt: numberedLines(20),
			keys:    func(m *Model) { press(m, slices.Repeat([]rune{tea.KeyDown}, 19)...) },
			warning: externalWarning + above(20-shown) + externalReview, editor: numberedLines(20),
		},
		{
			// The text sits under blank rows, out of view.
			name: "text below blank rows", prompt: blank,
			warning: externalWarning + below(16-shown) + externalReview, editor: blank,
		},
		{
			name: "blank rows above", prompt: blank,
			keys:    func(m *Model) { press(m, slices.Repeat([]rune{tea.KeyDown}, 15)...) },
			warning: externalWarning + above(16-shown) + externalReview, editor: blank,
		},
		{name: "count before advice", prompt: numberedLines(20), width: 60, warning: externalWarning + below(20-shown), editor: numberedLines(20)},
		{
			name: "short counts", prompt: numberedLines(20), width: 36,
			keys:    func(m *Model) { press(m, slices.Repeat([]rune{tea.KeyDown}, shown)...) },
			warning: externalShort + fmt.Sprintf(" ↑1 ↓%d", 20-shown-1), editor: numberedLines(20),
		},
		{name: "short label keeps the count", prompt: numberedLines(20), width: 36, warning: externalShort + fmt.Sprintf(" ↓%d", 20-shown), editor: numberedLines(20)},
		{name: "narrow count keeps the source", prompt: numberedLines(20), width: 20, warning: externalShort + fmt.Sprintf(" ↓%d", 20-shown), editor: numberedLines(20)},
		// The narrowest row trades the counts for an arrow in the indent.
		{name: "narrowest cue below", prompt: blank, width: minimumChatWidth, warning: "↓ " + externalShort, editor: blank},
		{
			name: "narrowest cue both ways", prompt: blank, width: minimumChatWidth,
			keys:    func(m *Model) { press(m, slices.Repeat([]rune{tea.KeyDown}, 10)...) },
			warning: "↕ " + externalShort, editor: blank,
		},
		{
			name: "narrowest cue above", prompt: blank, width: minimumChatWidth,
			keys:    func(m *Model) { press(m, slices.Repeat([]rune{tea.KeyDown}, 15)...) },
			warning: "↑ " + externalShort, editor: blank,
		},
		{name: "no enter advice while a card has the keys", prompt: "hello", keys: func(m *Model) { _ = m.openEntityCard(chat.LinkHit{}) }, warning: externalWarning, editor: "hello"},
		{name: "opens at the start", prompt: "hello", keys: func(m *Model) { typeText(m, "say ") }, warning: externalWarning + externalReview, editor: "say hello"},
		{name: "kept while editing", prompt: "hello", keys: func(m *Model) { press(m, tea.KeyEnd); typeText(m, " there") }, warning: externalWarning + externalReview, editor: "hello there"},
		{name: "cleared by ctrl+c", prompt: "hello", keys: func(m *Model) { _, _ = m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}) }},
		{
			name: "cleared by deleting the draft", prompt: "hi",
			keys: func(m *Model) { press(m, tea.KeyEnd, tea.KeyBackspace, tea.KeyBackspace); typeText(m, "x") }, editor: "x",
		},
		{
			// The composer still holds an attachment the draft came with.
			name: "kept beside an attachment", prompt: "hi", warning: externalWarning + externalReview,
			keys: func(m *Model) {
				m.editor.AddAttachment(editor.Attachment{Type: "service", ID: "api", Label: "API"})
				press(m, tea.KeyEnd, tea.KeyBackspace, tea.KeyBackspace)
			},
		},
		{name: "cleared on send", prompt: "hello", keys: func(m *Model) { press(m, tea.KeyEnter) }, sent: []string{"hello"}},
		{name: "indentation is sent", prompt: "    if ok {\n        run()\n    }", keys: func(m *Model) { press(m, tea.KeyEnter) }, sent: []string{"    if ok {\n        run()\n    }"}},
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
			// The Skills Library picker's Enter would otherwise complete the
			// highlighted skill's name.
			name: "skills library argument is text", prompt: "/skills-library dep",
			keys: func(m *Model) {
				m.skillsLibrary.entries = []skillsLibraryEntry{{short: "deploy", canonical: "skills-library/deploy"}}
				m.pushSkillsLibrary()
				press(m, tea.KeyEnd)
				typeText(m, "l")
				if !m.editor.MenuOpen() || !m.editor.MenuHasCandidates() {
					t.Fatal("editing the argument did not offer the skill")
				}
				press(m, tea.KeyEnter)
			},
			sent: []string{"/skills-library depl"},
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

// shownRows is how many rows of a tall draft the composer shows.
func shownRows(t *testing.T) int {
	t.Helper()
	m := newExternalPromptModel(t, numberedLines(20), 100, 30)
	shown := strings.Count(screen(m), "line ")
	if shown == 0 || shown >= 20 {
		t.Fatalf("the composer shows %d of 20 rows", shown)
	}
	return shown
}

// Wrapped rows count, not logical lines: the rows one long line hides below
// at its start are the rows it hides above at its end.
func TestExternalPromptCountsWrappedRows(t *testing.T) {
	m := newExternalPromptModel(t, strings.TrimSpace(strings.Repeat("word ", 200)), 100, 30)
	start := warningRow(screen(m))
	_, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnd, Mod: tea.ModCtrl})
	end := warningRow(screen(m))
	var below, above int
	if _, err := fmt.Sscanf(strings.TrimPrefix(start, externalWarning), " · ↓ %d lines below", &below); err != nil || below == 0 {
		t.Fatalf("at the start the warning is %q, want rows below", start)
	}
	if _, err := fmt.Sscanf(strings.TrimPrefix(end, externalWarning), " · ↑ %d lines above", &above); err != nil || above != below {
		t.Fatalf("at the end the warning is %q, want the %d rows above that were below", end, below)
	}
}

// warningRow is the text of the external-link warning in view, or "".
func warningRow(view string) string {
	for line := range strings.SplitSeq(view, "\n") {
		if strings.Contains(line, externalWarning) || strings.Contains(line, externalShort) || strings.Contains(line, "Link: ") || strings.Contains(line, "The link's prompt") {
			return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "!"))
		}
	}
	return ""
}

// On the shortest screen the warning takes the gap's row, so a marked draft,
// attachments and all, lays out as any draft does: every line scrolls into
// view and the frame fits the terminal.
func TestExternalPromptReachableOnShortScreen(t *testing.T) {
	ctrlHome := func(m *Model) { _, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyHome, Mod: tea.ModCtrl}) }
	attach := func(labels ...string) func(*Model) {
		return func(m *Model) {
			for _, label := range labels {
				m.editor.AddAttachment(editor.Attachment{Type: "service", ID: label, Label: label})
			}
		}
	}
	for _, tc := range []struct {
		name     string
		external bool
		setup    func(*Model)
		// attachments is how the chips show; "" means no attachments.
		attachments string
	}{
		{name: "external draft", external: true},
		{name: "external draft with attachments", external: true, setup: attach("alpha", "beta", "gamma"), attachments: "alpha"},
		{name: "draft with attachments", setup: attach("alpha", "beta", "gamma"), attachments: "alpha"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prompt := ""
			if tc.external {
				prompt = numberedLines(5)
			}
			m := newExternalPromptModel(t, prompt, 40, minimumChatHeight)
			if !tc.external {
				setConversationInput(m, numberedLines(5))
				ctrlHome(m)
			}
			if tc.setup != nil {
				tc.setup(m)
			}
			for i := 1; i <= 5; i++ {
				if i > 1 {
					press(m, tea.KeyDown)
				}
				view := screen(m)
				rows := strings.Count(view, "\n") + 1
				if rows != minimumChatHeight || !strings.Contains(view, "line "+strconv.Itoa(i)) || (warningRow(view) != "") != tc.external || !strings.Contains(view, tc.attachments) {
					t.Fatalf("at line %d, view is %d rows, want %d with the line, the warning %t and %q:\n%s", i, rows, minimumChatHeight, tc.external, tc.attachments, view)
				}
			}
		})
	}
}

// A paste that lands before the first resize is the user's: the draft waits
// beside it rather than replace it.
func TestExternalPromptKeepsAnEarlyPaste(t *testing.T) {
	m := New(Config{Engine: agent.New(fake.New(), agent.Config{}), ExternalPrompt: "hello"})
	// Bubble Tea calls Init, then sends the size; a paste can come between.
	_ = m.Init()
	_, _ = m.Update(tea.PasteMsg{Content: "mine"})
	_, _ = m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	if got, row := m.editor.Value(), warningRow(screen(m)); got != "mine" || m.externalPrompt.pending != "hello" || m.externalPrompt.marked || row != externalWaiting {
		t.Fatalf("editor = %q, pending = %q, marked = %t, row = %q; want the paste, the draft waiting, %q", got, m.externalPrompt.pending, m.externalPrompt.marked, row, externalWaiting)
	}
	_, _ = m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	if got := m.editor.Value(); got != "hello" || !m.externalPrompt.marked {
		t.Fatalf("editor = %q, marked = %t after clearing; want the draft marked", got, m.externalPrompt.marked)
	}
}

// Any draft a link may carry loads whole, at any width, so what the user
// reviews is what Enter sends. Narrowing can wrap it past the rows typing may
// reach; the warning still counts every row out of view.
func TestExternalPromptLoadsWhole(t *testing.T) {
	for _, tc := range []struct {
		name, prompt string
		pastCap      bool // it wraps past the rows typing may reach
	}{
		{"most runes", strings.Repeat("界", 5000), true},
		{"most lines", strings.Repeat("ab\n", 499) + "ab", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newExternalPromptModel(t, tc.prompt, minimumChatWidth, 30)
			if got := m.editor.Value(); got != tc.prompt || !m.externalPrompt.marked {
				t.Fatalf("editor = %d runes, marked = %t; want the whole draft, marked", len([]rune(got)), m.externalPrompt.marked)
			}
			_, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnd, Mod: tea.ModCtrl})
			above := m.editor.RowsAbove()
			if row := warningRow(screen(m)); above == 0 || (above >= 500) != tc.pastCap || m.editor.RowsBelow() != 0 || row != "↑ "+externalShort {
				t.Fatalf("at the end: %d rows above, %d below, warning %q; want rows above only, past the cap %t", above, m.editor.RowsBelow(), row, tc.pastCap)
			}
			// Back up a little, the rows below the view are counted too.
			press(m, slices.Repeat([]rune{tea.KeyUp}, 20)...)
			if row := warningRow(screen(m)); m.editor.RowsBelow() == 0 || row != "↕ "+externalShort {
				t.Fatalf("%d rows below, warning %q; want rows both ways", m.editor.RowsBelow(), row)
			}
		})
	}
}

// A draft waits while the composer holds anything of the user's, text or
// attachments, and loads once it is empty, only while the conversation the
// link opened is the active one. The row beside the composer says why it
// waits, even at the narrowest width.
func TestExternalPromptWaits(t *testing.T) {
	attachment := editor.Attachment{Type: "service", ID: "api", Label: "API"}
	for _, tc := range []struct {
		name        string
		meanwhile   func(*Model)
		attachments int
		marked      bool // the draft loaded
		pending     bool // the draft still waits
	}{
		{name: "loads once the composer is empty", meanwhile: func(m *Model) { m.editor.Reset() }, marked: true},
		{name: "keeps an attachment", meanwhile: func(m *Model) { m.editor.Reset(); m.editor.AddAttachment(attachment) }, attachments: 1, pending: true},
		// The draft was written for the conversation the link opened.
		{name: "dropped by another conversation", meanwhile: func(m *Model) { _ = m.startNewConversation() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := New(Config{Engine: agent.New(fake.New(), agent.Config{}), ExternalPrompt: "hello"})
			_ = m.Init()
			_, _ = m.Update(tea.PasteMsg{Content: "mine"})
			_, _ = m.Update(tea.WindowSizeMsg{Width: minimumChatWidth, Height: 30})
			if row := warningRow(screen(m)); row != externalWaitingTiny || m.externalPrompt.marked {
				t.Fatalf("row = %q, marked = %t; want %q, unmarked", row, m.externalPrompt.marked, externalWaitingTiny)
			}
			tc.meanwhile(m)
			_, _ = m.Update(tea.WindowSizeMsg{Width: 80, Height: 30})
			want := ""
			if tc.marked {
				want = "hello"
			}
			if got := m.editor.Value(); got != want || len(m.editor.Attachments()) != tc.attachments || m.externalPrompt.marked != tc.marked || (m.externalPrompt.pending != "") != tc.pending {
				t.Fatalf("editor = %q, attachments = %d, marked = %t, pending = %t; want %q, %d, %t, %t",
					got, len(m.editor.Attachments()), m.externalPrompt.marked, m.externalPrompt.pending != "", want, tc.attachments, tc.marked, tc.pending)
			}
			if len(userTexts(m)) != 0 {
				t.Fatalf("sent = %q, want nothing", userTexts(m))
			}
		})
	}
}

// The draft waits while Bits is busy, so the Enter that sends the user's own
// text cannot also load the draft for a second Enter, or a key repeat, to send
// unreviewed. It loads once the turn ends.
func TestExternalPromptWaitsForATurn(t *testing.T) {
	m := New(Config{Engine: agent.New(fake.New(), agent.Config{}), ExternalPrompt: "hello"})
	_ = m.Init()
	_, _ = m.Update(tea.PasteMsg{Content: `say("mine")`})
	_, _ = m.Update(tea.WindowSizeMsg{Width: 80, Height: 30})
	press(m, tea.KeyEnter)
	if got := m.editor.Value(); got != "" || m.externalPrompt.marked || m.externalPrompt.pending == "" || warningRow(screen(m)) != externalWaiting {
		t.Fatalf("editor = %q, marked = %t, pending = %q, row = %q; want the draft waiting for the turn", got, m.externalPrompt.marked, m.externalPrompt.pending, warningRow(screen(m)))
	}
	drainConversationRemote(t, m)
	if got := m.editor.Value(); got != "hello" || !m.externalPrompt.marked {
		t.Fatalf("editor = %q, marked = %t after the turn; want the draft loaded", got, m.externalPrompt.marked)
	}
	if got := userTexts(m); !slices.Equal(got, []string{`say("mine")`}) {
		t.Fatalf("sent = %q, want only the user's text", got)
	}
}

// A fork keeps the composer and opens another conversation, so the draft
// waits while the fork is chosen and made, and is then dropped with the
// conversation it was written for.
func TestExternalPromptWaitsThroughAFork(t *testing.T) {
	f := &fake.Fake{ContinueDir: t.TempDir()}
	id, err := f.PushConversation(t.Context(), "Earlier", `say("one")`, `say("two")`)
	if err != nil {
		t.Fatal(err)
	}
	m := New(Config{Engine: agent.New(f, agent.Config{ConversationID: id}), ExternalPrompt: "hello"})
	_ = m.Init()
	_, _ = m.Update(tea.PasteMsg{Content: "/fork"})
	_, _ = m.Update(tea.WindowSizeMsg{Width: 80, Height: 30})
	_ = m.initChat()
	drainConversationRemote(t, m)
	waiting := func(when string) {
		t.Helper()
		_, _ = m.Update(tea.WindowSizeMsg{Width: 80, Height: 30})
		if m.editor.Value() != "" || m.externalPrompt.marked || m.externalPrompt.pending == "" {
			t.Fatalf("%s: editor = %q, marked = %t, pending = %q; want the draft waiting", when, m.editor.Value(), m.externalPrompt.marked, m.externalPrompt.pending)
		}
	}
	_, cmd := m.submit()
	waiting("loading fork points")
	_ = m.applyForkPoints(cmd().(forkPointsMsg))
	if _, picking := m.commandPrompt.form.(*forkPrompt); !picking {
		t.Fatal("/fork did not ask which prompt to fork from")
	}
	waiting("choosing")
	cmd, _ = m.updateCommandPrompt(tea.KeyPressMsg{Code: tea.KeyEnter})
	waiting("forking")
	_, _ = m.Update(cmd())
	drainConversationRemote(t, m)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 80, Height: 30})
	if m.state.ConversationID == id || m.editor.Value() != "" || m.externalPrompt.pending != "" || m.externalPrompt.marked {
		t.Fatalf("conversation = %s, editor = %q, pending = %q, marked = %t; want the fork open and the draft dropped",
			m.state.ConversationID, m.editor.Value(), m.externalPrompt.pending, m.externalPrompt.marked)
	}
}
