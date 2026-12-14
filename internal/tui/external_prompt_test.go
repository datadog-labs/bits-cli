package tui

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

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
	externalTooLong      = "The link's prompt is too long to show and was not loaded"
	externalTooLongShort = "Link too long"
	externalWaiting      = "The link's prompt loads once the composer is empty"
	externalTooLongTiny  = "Link: long"
	externalWaitingTiny  = "Link: wait"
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

// warningRow is the text of the external-link warning in view, or "".
func warningRow(view string) string {
	for line := range strings.SplitSeq(view, "\n") {
		if strings.Contains(line, externalWarning) || strings.Contains(line, externalShort) || strings.Contains(line, externalTooLongShort) || strings.Contains(line, "Link: ") || strings.Contains(line, "The link's prompt") {
			return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "!"))
		}
	}
	return ""
}

// A docked approval that loses its controls to the warning's row takes the
// composer's place, then hands back the composer and its warning together once
// the terminal grows or the approval is answered. It takes the keyboard only
// when the user moves it there: Enter meant for the draft must not answer an
// approval that appeared in its place, and keys it leaves unused must not edit
// the hidden draft.
func TestExternalPromptYieldsToAnApproval(t *testing.T) {
	m := newExternalPromptModel(t, "hello", 80, 11)
	m.syncApprovals([]agent.Block{animToolBlock(agent.ToolAwaitingApproval)})
	decisions := stubDecisions(m, func(int) bool { return true })
	check := func(when string, replaced bool, want focus) {
		t.Helper()
		m.relayout()
		view := screen(m)
		warned := warningRow(view) != ""
		if m.frame.replaced != replaced || m.frame.tooSmall || warned == replaced || m.focus() != want || !m.externalPrompt.marked {
			t.Fatalf("%s: replaced = %t, too small = %t, warning = %t, focus = %v, marked = %t; want replaced %t, focus %v:\n%s",
				when, m.frame.replaced, m.frame.tooSmall, warned, m.focus(), m.externalPrompt.marked, replaced, want, view)
		}
		if got := m.editor.Value(); got != "hello" || len(*decisions) != 0 || len(userTexts(m)) != 0 {
			t.Fatalf("%s: editor = %q, decisions = %v, sent = %q; want the draft untouched and nothing answered", when, got, *decisions, userTexts(m))
		}
	}
	check("short", true, focusEditor)
	if view := screen(m); !strings.Contains(view, draftingHint) {
		t.Fatalf("approval in the composer's place does not say how to answer it:\n%s", view)
	}
	press(m, tea.KeyEnter)
	typeText(m, "x")
	_, _ = m.Update(tea.PasteMsg{Content: "pasted"})
	check("typed over", true, focusEditor)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 80, Height: 12})
	check("grown", false, focusEditor)
	_, _ = m.Update(tea.WindowSizeMsg{Width: 80, Height: 11})
	check("short again", true, focusEditor)
	// Tab moves the keyboard to the approval, as over any draft; text it
	// leaves unused then stays with it, since the composer is hidden.
	press(m, tea.KeyTab)
	typeText(m, "x")
	_, _ = m.Update(tea.PasteMsg{Content: "pasted"})
	check("focused", true, focusPrompt)
	press(m, tea.KeyEnter)
	if !slices.Equal(*decisions, []agent.ApprovalDecision{agent.ApprovalAllowOnce}) {
		t.Fatalf("decisions = %v after tab and enter, want allow once", *decisions)
	}
	if got := m.editor.Value(); got != "hello" || m.frame.replaced || !m.externalPrompt.marked {
		t.Fatalf("editor = %q, replaced = %t, marked = %t after answering; want the draft back under its warning", got, m.frame.replaced, m.externalPrompt.marked)
	}
}

// An approval that only fits in the composer's place keeps its scrolling
// across redraws: trying the docked slot first must not reset it.
func TestExternalPromptKeepsTheYieldedApprovalScrolled(t *testing.T) {
	m := newExternalPromptModel(t, "hello", 80, 16)
	m.syncApprovals([]agent.Block{{
		ID:   agent.BlockID{Scope: agent.ScopeTool, Key: "call-1"},
		Kind: assistant.KindToolCall,
		Tool: &agent.ToolBlock{Name: "run", Status: agent.ToolAwaitingApproval, Approval: &agent.ApprovalPrompt{
			Title: "Run it?", Detail: strings.TrimSpace(strings.Repeat("word ", 300)),
		}},
	}})
	m.relayout()
	if !m.frame.replaced || !strings.Contains(ansi.Strip(m.frame.promptView), "pgup/pgdown scroll") {
		t.Fatalf("replaced = %t, want a scrolling approval in the composer's place:\n%s", m.frame.replaced, ansi.Strip(m.frame.promptView))
	}
	_, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyPgDown})
	m.relayout()
	if offset := m.shown.(*approvalAsk).panel.window.Offset; offset == 0 {
		t.Fatalf("offset = 0 after pgdown and a redraw, want the page kept:\n%s", ansi.Strip(m.frame.promptView))
	}
}

// On the shortest screen the warning's row comes out of the composer's, so
// every line of a draft scrolls into view and the frame fits the terminal.
// Attachments shrink to a count rather than push the draft off the screen,
// for any draft, and are not left selectable while hidden.
func TestExternalPromptReachableOnShortScreen(t *testing.T) {
	ctrlHome := func(m *Model) { _, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyHome, Mod: tea.ModCtrl}) }
	attach := func(labels ...string) func(*Model) {
		return func(m *Model) {
			for _, label := range labels {
				m.editor.AddAttachment(editor.Attachment{Type: "service", ID: label, Label: label})
			}
		}
	}
	// Backspace at the start of the text moves onto the last chip, which
	// would expand the rows to show it if they fit; here they do not.
	expand := func(m *Model) {
		attach("alpha-service", "beta-service", "gamma-service", "delta-service", "epsilon-service", "zeta-service")(m)
		press(m, tea.KeyBackspace)
	}
	for _, tc := range []struct {
		name     string
		external bool
		setup    func(*Model)
		// attachments is how the chips show; "" means no attachments.
		attachments string
		counted     bool // the chips show only as a count
	}{
		{name: "external draft", external: true},
		{name: "external draft with attachments", external: true, setup: attach("alpha", "beta", "gamma"), attachments: "3 attachments", counted: true},
		{name: "draft with attachments", setup: attach("alpha", "beta", "gamma"), attachments: "alpha"},
		{name: "draft with many attachments", setup: expand, attachments: "alpha-service"},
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
			if tc.counted {
				ctrlHome(m)
				press(m, tea.KeyBackspace)
				if m.editor.ChipsFocused() {
					t.Fatal("backspace moved onto a chip the count hides")
				}
			}
		})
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

// A draft the composer cannot hold whole is never loaded cut: it waits beside
// the composer until the terminal is wide enough to hold it and the composer is
// empty, so it never replaces what the user typed or attached meanwhile, and
// only while the conversation the link opened is the active one and no fork
// of it is under way.
func TestExternalPromptTooLongWaits(t *testing.T) {
	// Two columns a rune: more rows than the composer holds at 20 or 21
	// columns.
	prompt := strings.Repeat("界", 5000)
	attachment := editor.Attachment{Type: "service", ID: "api", Label: "API"}
	for _, tc := range []struct {
		name        string
		meanwhile   func(*Model)
		editor      string
		attachments int
		marked      bool   // the draft loaded
		pending     bool   // the draft still waits
		row         string // the warning row, unless the draft loaded
	}{
		{name: "loads once wide enough", editor: prompt, marked: true},
		{name: "keeps typed text", meanwhile: func(m *Model) { typeText(m, "mine") }, editor: "mine", pending: true, row: externalWaiting},
		{name: "keeps an attachment", meanwhile: func(m *Model) { m.editor.AddAttachment(attachment) }, attachments: 1, pending: true, row: externalWaiting},
		// The draft was written for the conversation the link opened.
		{name: "dropped by another conversation", meanwhile: func(m *Model) { _ = m.startNewConversation() }},
		// A fork would keep the composer, and Enter would send the draft
		// into the fork.
		{name: "waits for a fork", meanwhile: func(m *Model) { m.op.kind = opFork }, pending: true},
		{
			name: "waits for the fork prompt", pending: true,
			meanwhile: func(m *Model) {
				openCommandPrompt(m, newForkPrompt([]agent.ForkPoint{{Prompt: "latest"}, {Prompt: "earlier", MessageID: "m1"}}), func(string) tea.Cmd { return nil })
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newExternalPromptModel(t, prompt, 20, 30)
			_, _ = m.Update(tea.WindowSizeMsg{Width: 21, Height: 30})
			if got, row := m.editor.Value(), warningRow(screen(m)); got != "" || m.externalPrompt.marked || row != externalTooLongShort {
				t.Fatalf("editor = %d runes, marked = %t, row = %q; want empty, unmarked, %q", len([]rune(got)), m.externalPrompt.marked, row, externalTooLongShort)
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
			if row := warningRow(screen(m)); !tc.marked && row != tc.row {
				t.Fatalf("row = %q, want %q", row, tc.row)
			}
			for _, item := range m.notices {
				if strings.Contains(item.Notice.Text, "too long") {
					t.Fatalf("notice %q in the transcript; the row beside the composer says it", item.Notice.Text)
				}
			}
			if len(userTexts(m)) != 0 {
				t.Fatalf("sent = %q, want nothing", userTexts(m))
			}
		})
	}
}

// The row for a waiting draft sits beside the composer, so restored history
// cannot scroll it away as it would a transcript notice.
func TestExternalPromptWaitsBesideRestoredHistory(t *testing.T) {
	f := &fake.Fake{ContinueDir: t.TempDir()}
	id, err := f.PushConversation(t.Context(), "Earlier", `say("an earlier answer")`)
	if err != nil {
		t.Fatal(err)
	}
	m := New(Config{Engine: agent.New(f, agent.Config{ConversationID: id}), ExternalPrompt: strings.Repeat("界", 5000)})
	// Too narrow for the draft, and short enough that history fills the
	// transcript.
	_, _ = m.Update(tea.WindowSizeMsg{Width: 21, Height: 12})
	_ = m.initChat()
	drainConversationRemote(t, m)
	if len(m.state.Blocks) == 0 {
		t.Fatal("history did not restore")
	}
	view := screen(m)
	if got := ansi.Strip(m.frame.warningView); m.frame.warning.Empty() || !strings.Contains(got, externalTooLongShort) || warningRow(view) != externalTooLongShort {
		t.Fatalf("warning %v = %q, want %q beside the composer:\n%s", m.frame.warning, got, externalTooLongShort, view)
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

// At the narrowest width each waiting state keeps its own label, so a waiting
// draft does not read as a loaded one.
func TestExternalPromptWaitingLabelsAtTheNarrowest(t *testing.T) {
	for _, tc := range []struct {
		name, prompt, typed, want string
	}{
		{name: "too long", prompt: strings.Repeat("界", 5000), want: externalTooLongTiny},
		{name: "composer in use", prompt: "hello", typed: "mine", want: externalWaitingTiny},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := New(Config{Engine: agent.New(fake.New(), agent.Config{}), ExternalPrompt: tc.prompt})
			_ = m.Init()
			if tc.typed != "" {
				_, _ = m.Update(tea.PasteMsg{Content: tc.typed})
			}
			_, _ = m.Update(tea.WindowSizeMsg{Width: minimumChatWidth, Height: 24})
			if row := warningRow(screen(m)); row != tc.want || m.externalPrompt.marked {
				t.Fatalf("row = %q, marked = %t; want %q, unmarked", row, m.externalPrompt.marked, tc.want)
			}
		})
	}
}

// A draft the link command accepts, because the composer holds it at its
// widest, loads whole in a terminal wide enough.
func TestExternalPromptHeldDraftLoads(t *testing.T) {
	draft := strings.Repeat("x", 600) + strings.Repeat("\n", 498)
	if !editor.Holds(draft) {
		t.Fatal("the composer does not hold the draft at its widest")
	}
	m := newExternalPromptModel(t, draft, 1000, 30)
	if got := m.editor.Value(); got != draft || !m.externalPrompt.marked {
		t.Fatalf("editor = %d runes, marked = %t; want the whole draft, marked", len([]rune(got)), m.externalPrompt.marked)
	}
}
