package tui

import (
	"context"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/agent/fake"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tui/cards"
	"github.com/datadog-labs/bits-cli/internal/tui/editor"
)

const entitiesScript = "say(\"Slow `service:checkout-api`, see `service:billing`, `team:nobody`, and `host:i-0a4f`.\")"

// msgOf returns the first message of type T that cmd and the commands it
// batches return.
func msgOf[T tea.Msg](t *testing.T, cmd tea.Cmd) T {
	t.Helper()
	for _, msg := range flattenMsgs(t, cmd) {
		if msg, ok := msg.(T); ok {
			return msg
		}
	}
	var none T
	t.Fatalf("no %T among the command's messages", none)
	return none
}

// answerTags are the tags of entitiesScript as the answer draws them, with
// the text around them that the prompt, drawn raw, lacks.
var answerTags = map[string]string{
	"service:checkout-api": "Slow service:checkout-api",
	"service:billing":      "see service:billing",
	"team:nobody":          "team:nobody, and",
	"host:i-0a4f":          "and host:i-0a4f.",
}

// clickTag clicks tag in the answer and returns what the release starts.
func clickTag(t *testing.T, m *Model, tag string) tea.Cmd {
	t.Helper()
	m.selection.clicks.reset() // a later click, not a double click
	context := answerTags[tag]
	p := labelAt(t, m, context)
	p.X += strings.Index(context, tag)
	m.Update(clickAt(p))
	_, cmd := m.Update(tea.MouseReleaseMsg(tea.Mouse{X: p.X, Y: p.Y, Button: tea.MouseLeft}))
	return cmd
}

// openService opens the card on the service tag and applies its lookup.
func openService(t *testing.T, m *Model) {
	t.Helper()
	m.Update(msgOf[entityCardMsg](t, clickTag(t, m, "service:checkout-api")))
	m.View()
}

func viewText(m *Model) string { return ansi.Strip(m.View().Content) }

func TestEntityCard(t *testing.T) {
	for _, tc := range []struct {
		name  string
		then  func(t *testing.T, m *Model)
		shows []string // drawn, in order of the checks
		hides []string
		focus focus
		// highlight is drawn in the selected style: the control enter presses.
		highlight string
	}{
		// What the card says is the cards package's to test; here, that the
		// lookups reach it and the host adds its buttons.
		{name: "a click shows the service", shows: []string{
			"Checkout API service:checkout-api  ● critical", "! 2 monitors alerting", "team:checkout ›", " Add to prompt ", " Open in browser ",
		}, focus: focusPrompt},
		{name: "a click on the same tag closes it", then: func(t *testing.T, m *Model) {
			if cmd := clickTag(t, m, "service:checkout-api"); m.entityCard.open() {
				t.Fatalf("card still open, cmd %v", cmd)
			}
		}, hides: []string{"Checkout API"}, focus: focusEditor},
		{name: "esc closes it", then: func(_ *testing.T, m *Model) {
			m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
		}, hides: []string{"Checkout API"}, focus: focusEditor},
		{name: "the owner replaces it", then: func(t *testing.T, m *Model) {
			_, cmd := m.Update(clickAt(labelAt(t, m, "team:checkout ›")))
			m.Update(msgOf[entityCardMsg](t, cmd))
		}, shows: []string{"Checkout team:checkout", "! 2 monitors alerting", "12 members"}, hides: []string{"Checkout API"}, focus: focusPrompt},
		{name: "alerts recovered since the count was read", then: func(t *testing.T, m *Model) {
			_, cmd := m.Update(clickAt(labelAt(t, m, "2 monitors alerting ▸")))
			reply := msgOf[alertingMonitorsMsg](t, cmd)
			reply.matches = assistant.MonitorMatches{}
			m.Update(reply)
		}, shows: []string{"Alerting monitors ▾", "No monitors are currently alerting."}, hides: []string{"2 monitors alerting"}, focus: focusPrompt},
		{name: "another tag replaces it", then: func(t *testing.T, m *Model) {
			m.Update(msgOf[entityCardMsg](t, clickTag(t, m, "service:billing")))
		}, shows: []string{"service:billing  not in the Software Catalog"}, hides: []string{"Checkout API"}, focus: focusPrompt},
		{name: "a host tag opens its inventory card", then: func(t *testing.T, m *Model) {
			m.Update(tea.WindowSizeMsg{Width: 100, Height: 60})
			m.Update(msgOf[entityCardMsg](t, clickTag(t, m, "host:i-0a4f")))
			m.Update(tea.WindowSizeMsg{Width: 80, Height: 30})
		}, shows: []string{"host:i-0a4f  ● reporting", "CPU 62% [######....]", "I/O wait 24% [##........]", "Load 0.75", "last reported", "linux · Agent 7.58.1", "Open in browser"}, focus: focusPrompt},
		{name: "an unknown team says so", then: func(t *testing.T, m *Model) {
			m.Update(msgOf[entityCardMsg](t, clickTag(t, m, "team:nobody")))
		}, shows: []string{"team:nobody  not a Datadog team"}, hides: []string{"Add to prompt", "Open in browser"}, focus: focusPrompt},
		{name: "enter on a card with nothing to press keeps the draft", then: func(t *testing.T, m *Model) {
			m.editor.SetValue("half a thought")
			clickTag(t, m, "team:nobody") // still looking up: no buttons
			m.View()
			m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
			if got := m.editor.Value(); got != "half a thought" {
				t.Errorf("draft = %q", got)
			}
		}, shows: []string{"team:nobody  looking up…"}, focus: focusPrompt},
		{name: "enter on a failed card keeps the draft", then: func(t *testing.T, m *Model) {
			m.editor.SetValue("half a thought")
			m.Update(msgOf[entityCardMsg](t, clickTag(t, m, "team:nobody")))
			m.View()
			m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
			if got := m.editor.Value(); got != "half a thought" {
				t.Errorf("draft = %q", got)
			}
		}, shows: []string{"team:nobody  not a Datadog team"}, focus: focusPrompt},
		{name: "a stale lookup is dropped", then: func(t *testing.T, m *Model) {
			stale := msgOf[entityCardMsg](t, clickTag(t, m, "service:billing"))
			clickTag(t, m, "team:nobody")
			m.Update(stale)
		}, shows: []string{"team:nobody  looking up…"}, focus: focusPrompt},
		{name: "text goes to the composer", then: func(t *testing.T, m *Model) {
			for _, r := range "co" {
				m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
			}
			if got := m.editor.Value(); got != "co" {
				t.Fatalf("composer = %q", got)
			}
		}, shows: []string{"Checkout API"}, focus: focusEditor},
		{name: "an unused key goes to the composer", then: func(_ *testing.T, m *Model) {
			m.Update(tea.KeyPressMsg{Code: tea.KeyPgUp})
		}, shows: []string{"Checkout API"}, focus: focusEditor},
		{name: "a refit that hides the selection highlights where it went", then: func(_ *testing.T, m *Model) {
			for range 3 { // from Add to prompt back to the link, past both prompts
				m.Update(tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
				m.View()
			}
			m.Update(tea.WindowSizeMsg{Width: 80, Height: 30})
		}, hides: []string{"Runbook ↗"}, focus: focusPrompt, highlight: "! 2 monitors alerting ▸"},
		{name: "a turn's end leaves it the keyboard", then: func(_ *testing.T, m *Model) {
			m.clearAsks()
			m.relayout()
			m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
		}, hides: []string{"Checkout API", "Exit Bits?"}, focus: focusEditor},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newFollowUpsModel(t, entitiesScript)
			m.Update(tea.WindowSizeMsg{Width: 80, Height: 60}) // room for the whole card
			openService(t, m)
			if tc.then != nil {
				tc.then(t, m)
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
			if f := m.focus(); f != tc.focus {
				t.Errorf("focus = %v, want %v", f, tc.focus)
			}
			if tc.highlight != "" && !strings.Contains(m.View().Content, m.entityCard.theme.Card.Selected.Render(tc.highlight)) {
				t.Errorf("%q not highlighted in:\n%s", tc.highlight, text)
			}
		})
	}
}

func TestEntityCardAlertingMonitors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		team    bool
		open    func(*testing.T, *Model) tea.Cmd
		monitor string
	}{
		{"service by mouse", false, func(t *testing.T, m *Model) tea.Cmd {
			_, cmd := m.Update(clickAt(labelAt(t, m, "API latency is high ›")))
			return cmd
		}, "monitor:12345"},
		{"team by keyboard after resize", true, func(t *testing.T, m *Model) tea.Cmd {
			for range 2 {
				m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
			}
			m.Update(tea.WindowSizeMsg{Width: 100, Height: 9})
			if text := viewText(m); !strings.Contains(text, "Alerting monitors ▾") || !strings.Contains(text, "Checkout errors ›") {
				t.Fatalf("selected row disappeared after resize:\n%s", text)
			}
			_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
			return cmd
		}, "monitor:12346"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newFollowUpsModel(t, entitiesScript)
			m.Update(tea.WindowSizeMsg{Width: 100, Height: 60})
			openService(t, m)
			if tc.team {
				_, cmd := m.Update(clickAt(labelAt(t, m, "team:checkout ›")))
				m.Update(msgOf[entityCardMsg](t, cmd))
			}
			toggle := func(label string) tea.Cmd {
				_, cmd := m.Update(clickAt(labelAt(t, m, label)))
				return cmd
			}
			stale := msgOf[alertingMonitorsMsg](t, toggle("2 monitors alerting ▸"))
			toggle("Alerting monitors ▾")
			current := msgOf[alertingMonitorsMsg](t, toggle("2 monitors alerting ▸"))
			m.Update(stale)
			if text := viewText(m); !strings.Contains(text, "Loading alerting monitors…") {
				t.Fatalf("earlier search replaced the current one:\n%s", text)
			}
			m.Update(current)
			m.Update(msgOf[entityCardMsg](t, tc.open(t, m)))
			if text := viewText(m); !strings.Contains(text, tc.monitor) {
				t.Errorf("wrong card opened:\n%s", text)
			}
		})
	}
}

// The card shows while its lookup runs, and copies or opens the entity's tag,
// page, and links.
func TestEntityCardActions(t *testing.T) {
	opened := make(chan string, 1)
	f := &fake.Fake{ContinueDir: t.TempDir(), BundledFixtures: true}
	m := New(Config{
		Engine: agent.New(f, agent.Config{}), Catalog: f,
		OpenURL: func(_ context.Context, url string) error { opened <- url; return nil },
	})
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 60})
	setConversationInput(m, entitiesScript)
	_, _ = m.submit()
	drainConversationRemote(t, m)
	m.View()

	// Until it is looked up, the entity is not added: a team's id is unknown.
	lookup := clickTag(t, m, "service:checkout-api")
	if text := viewText(m); !strings.Contains(text, "service:checkout-api  looking up…") || strings.Contains(text, "Add to prompt") {
		t.Fatalf("no loading card:\n%s", text)
	}
	m.Update(msgOf[entityCardMsg](t, lookup))
	m.View()

	// Add to prompt is selected first; enter adds the entity to the composer,
	// which takes the keyboard for the prompt.
	m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	m.View()
	want := []editor.Attachment{{Type: "service", ID: "checkout-api", Label: "checkout-api"}}
	if got := m.editor.Attachments(); !reflect.DeepEqual(got, want) || m.entityCard.open() || m.editor.Value() != "" {
		t.Errorf("attachments = %+v, card open %v, draft %q; want %+v in an empty composer", got, m.entityCard.open(), m.editor.Value(), want)
	}
	openService(t, m)

	// One click presses Open in browser: unlike an approval's buttons, none
	// needs a second click.
	_, cmd := m.Update(clickAt(labelAt(t, m, "Open in browser")))
	msgOf[browserOpenResultMsg](t, cmd)
	// The fake backend has no web origin, so the page stays root-relative.
	if got := <-opened; got != "/apm/entity/service:checkout-api" {
		t.Errorf("opened %q", got)
	}
	_, cmd = m.Update(clickAt(labelAt(t, m, "Runbook ↗")))
	msgOf[browserOpenResultMsg](t, cmd)
	if got := <-opened; got != "https://example.com/runbooks/checkout" {
		t.Errorf("opened %q", got)
	}
}

// originFake is the demo backend on a web origin, as a signed-in backend is.
type originFake struct {
	*fake.Fake
	origin string
}

func (f originFake) BackendStatus() assistant.BackendStatus {
	status := f.Fake.BackendStatus()
	status.WebOrigin = f.origin
	return status
}

// A link to a page of the org that shows an entity opens its card, as a tag
// does; the card opens the link itself. Other pages open at once.
func TestEntityCardFromLinks(t *testing.T) {
	const origin = "https://acme.us3.datadoghq.com"
	script := "say(\"See [the latency monitor](/monitors/12345?from_ts=1), [incident 42](" + origin + "/incidents/42), " +
		"[its editor](/monitors/12345/edit), [the board](/dashboard/abc), " +
		"[another site's monitor](https://app.datadoghq.com/monitors/12345), and more.\")"
	opened := make(chan string, 1)
	backend := originFake{Fake: &fake.Fake{ContinueDir: t.TempDir(), BundledFixtures: true}, origin: origin}
	m := New(Config{
		Engine: agent.New(backend, agent.Config{}), Catalog: backend,
		OpenURL: func(_ context.Context, url string) error { opened <- url; return nil },
	})
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 60})
	setConversationInput(m, script)
	_, _ = m.submit()
	drainConversationRemote(t, m)
	m.View()
	// The prompt shows the script raw: the answer draws each title before
	// what follows it.
	click := func(label string) tea.Cmd {
		t.Helper()
		m.selection.clicks.reset()
		p := labelAt(t, m, label+",")
		m.Update(clickAt(p))
		_, cmd := m.Update(tea.MouseReleaseMsg(tea.Mouse{X: p.X, Y: p.Y, Button: tea.MouseLeft}))
		return cmd
	}

	m.Update(msgOf[entityCardMsg](t, click("the latency monitor")))
	if text := viewText(m); !strings.Contains(text, "API latency is high monitor:12345  ● Alert for 14m") ||
		!strings.Contains(text, "service:checkout-api ›") {
		t.Fatalf("no monitor card:\n%s", text)
	}
	_, cmd := m.Update(clickAt(labelAt(t, m, "Open in browser")))
	msgOf[browserOpenResultMsg](t, cmd)
	if got, want := <-opened, origin+"/monitors/12345?from_ts=1"; got != want {
		t.Errorf("opened %q, want the link %q", got, want)
	}

	m.Update(msgOf[entityCardMsg](t, click("incident 42")))
	if text := viewText(m); !strings.Contains(text, "Checkout errors incident:42  ● SEV-2 · active") ||
		!strings.Contains(text, "! customers impacted") {
		t.Fatalf("no incident card:\n%s", text)
	}
	// The owner opened from the card opens its own page, not the link.
	_, cmd = m.Update(clickAt(labelAt(t, m, "service:checkout-api ›")))
	m.Update(msgOf[entityCardMsg](t, cmd))
	m.View()
	_, cmd = m.Update(clickAt(labelAt(t, m, "Open in browser")))
	msgOf[browserOpenResultMsg](t, cmd)
	if got, want := <-opened, origin+"/apm/entity/service:checkout-api"; got != want {
		t.Errorf("opened %q, want the service page %q", got, want)
	}

	for _, link := range []struct{ label, url string }{
		{"its editor", origin + "/monitors/12345/edit"},
		{"the board", origin + "/dashboard/abc"},
		// Ids are the org's: another site's monitor is another monitor.
		{"another site's monitor", "https://app.datadoghq.com/monitors/12345"},
	} {
		msgOf[browserOpenResultMsg](t, click(link.label))
		if got := <-opened; got != link.url {
			t.Errorf("%s opened %q, want %q", link.label, got, link.url)
		}
	}
}

// A prompt is sent at once with the card's entity as context, and closes
// the card. Prompts show only while a message would start a turn.
func TestEntityCardPrompts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		owner  bool // press from the owner's card
		prompt string
		want   assistant.ContextEntity
	}{
		{
			name:   "service",
			prompt: "› What changed in checkout-api",
			want:   assistant.ContextEntity{Type: "service", ID: "checkout-api", Label: "checkout-api"},
		},
		{
			name:   "team by its id",
			owner:  true,
			prompt: "› What does checkout own?",
			want:   assistant.ContextEntity{Type: "team", ID: "team-1", Label: "Checkout"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newFollowUpsModel(t, entitiesScript)
			m.Update(tea.WindowSizeMsg{Width: 80, Height: 60})
			openService(t, m)
			if tc.owner {
				_, cmd := m.Update(clickAt(labelAt(t, m, "team:checkout ›")))
				m.Update(msgOf[entityCardMsg](t, cmd))
				m.View()
			}
			m.Update(clickAt(labelAt(t, m, tc.prompt)))
			if m.entityCard.open() {
				t.Fatal("the card stayed open")
			}
			drainConversationRemote(t, m)
			prompts := m.state.UserPrompts()
			last := prompts[len(prompts)-1]
			if !strings.HasPrefix("› "+last.Text, tc.prompt) || !reflect.DeepEqual(last.Context, []assistant.ContextEntity{tc.want}) {
				t.Fatalf("sent %q with %+v, want %q with %+v", last.Text, last.Context, tc.prompt, tc.want)
			}
		})
	}

	t.Run("hidden mid-turn", func(t *testing.T) {
		m := newFollowUpsModel(t, entitiesScript)
		openService(t, m)
		m.state.Queued = append(m.state.Queued, agent.QueuedPrompt{Message: "later"})
		m.relayout()
		if text := viewText(m); strings.Contains(text, "› What changed") || !strings.Contains(text, " Add to prompt ") {
			t.Fatalf("prompts drawn while a message would queue:\n%s", text)
		}
	})
}

// A tag opens the card over a waiting approval without answering it, and
// the approval shows again once the card closes. A new approval closes the
// card.
func TestEntityCardAndApprovals(t *testing.T) {
	set, err := agent.NewToolSet()
	if err != nil {
		t.Fatal(err)
	}
	newModel := func() *Model {
		f := &fake.Fake{ContinueDir: t.TempDir(), BundledFixtures: true}
		m := New(Config{Engine: agent.New(f, agent.Config{}), Catalog: f, Tools: set})
		m.Update(tea.WindowSizeMsg{Width: 80, Height: 30})
		return m
	}
	awaitApproval := func(m *Model, script string) {
		setConversationInput(m, script)
		_, _ = m.submit()
		for waitingApprovals(m) == 0 {
			m.Update(runConversationCmd(t, waitEvent(m.events)))
		}
		m.View()
	}
	const approval = `call("approval_request", {"tool_name": "mute_monitor", "tool_args": {}}); say("Muted.")`

	t.Run("over a waiting approval", func(t *testing.T) {
		m := newModel()
		awaitApproval(m, entitiesScript+"; "+approval)
		openService(t, m)
		if _, ok := m.prompt().(*entityCard); !ok || m.focus() != focusPrompt {
			t.Fatalf("shown %T with focus %v, want the focused card", m.prompt(), m.focus())
		}
		if status := m.terminalProgramStatus(); status.Kind != ansi.ProgramStatusKindPermission {
			t.Errorf("terminal status = %+v, want the approval's", status)
		}
		m.Update(tea.KeyPressMsg{Code: 'x', Mod: tea.ModCtrl}) // closes the card, not the round
		m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})          // the composer is empty: nothing to send
		m.View()
		if _, ok := m.prompt().(*approvalPrompt); !ok || waitingApprovals(m) != 1 || m.focus() != focusEditor {
			t.Fatalf("shown %T, %d waiting, focus %v; want the unanswered approval and the composer", m.prompt(), waitingApprovals(m), m.focus())
		}
	})
	t.Run("a new approval closes it", func(t *testing.T) {
		m := newModel()
		setConversationInput(m, entitiesScript)
		_, _ = m.submit()
		drainConversationRemote(t, m)
		m.View()
		openService(t, m)
		awaitApproval(m, approval)
		if _, ok := m.prompt().(*approvalPrompt); !ok || m.entityCard.open() {
			t.Fatalf("shown %T, card open %t; want the approval alone", m.prompt(), m.entityCard.open())
		}
	})
}

// tagRow returns the transcript row showing the checkout-api tag, or -1.
// It hit-tests rather than reads the text, which overlays may cover.
func tagRow(m *Model) int {
	m.View()
	want := cards.Ref{Kind: cards.Service, Key: "checkout-api"}
	for y := range m.frame.transcript.Dy() {
		for x := range m.frame.transcript.Dx() {
			if hit, ok := m.list.LinkAt(x, y); ok && hit.Ref == want {
				return y
			}
		}
	}
	return -1
}

// The card never hides the chat, shrinks to fit its room, and keeps the
// clicked tag in view as it takes rows from the transcript.
func TestEntityCardLayout(t *testing.T) {
	filler := strings.Repeat("Filler line.\\n\\n", 40)
	for _, tc := range []struct {
		width, height int
		shows, hides  []string
	}{
		{80, 30, []string{"ESC x", " Add to prompt "}, nil},                                          // the panel
		{80, 10, []string{" Add to prompt "}, []string{"ESC x"}},                                     // the body without the frame
		{50, 30, []string{"Checkout API  ● critical", "ESC x"}, []string{"service:checkout-api  ●"}}, // a narrow title keeps the status
		// Its title alone, which the jump-to-latest label covers here.
		{30, 30, nil, []string{" Add to prompt ", "ESC x"}},
	} {
		t.Run(strconv.Itoa(tc.width)+"x"+strconv.Itoa(tc.height), func(t *testing.T) {
			m := newFollowUpsModel(t, `say("`+filler+"Slow `service:checkout-api`.\\n\\n"+filler+`")`)
			m.Update(tea.WindowSizeMsg{Width: tc.width, Height: tc.height})
			m.View()
			// The tag sits on the transcript's last row, which the card covers.
			m.list.ScrollToTop()
			m.View()
			for _, line := range strings.Split(ansi.Strip(m.list.Document()), "\n") {
				if strings.Contains(line, "Slow service:checkout-api") {
					break
				}
				m.list.ScrollBy(1)
			}
			m.list.ScrollBy(-(m.frame.transcript.Dy() - 1))
			m.View()
			if tagRow(m) != m.frame.transcript.Dy()-1 {
				t.Fatalf("setup: tag on row %d of %d:\n%s", tagRow(m), m.frame.transcript.Dy(), viewText(m))
			}
			openService(t, m)
			if m.frame.tooSmall || !m.entityCard.drawn {
				t.Fatalf("the card hid the chat or did not draw: %v", m.entityCard.drawn)
			}
			if tagRow(m) < 0 {
				t.Fatalf("the clicked tag left the transcript:\n%s", viewText(m))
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
		})
	}
}

// The card leaves the transcript where the user put it as it opens and grows:
// one following its tail keeps following, even when the clicked tag scrolls
// off the top, and one scrolled away from the tag while it looks up stays put.
func TestEntityCardLeavesTheUsersScrolling(t *testing.T) {
	var filler strings.Builder
	for n := range 40 {
		fmt.Fprintf(&filler, "Filler line %d.\\n\\n", n)
	}
	tag := "Slow `service:checkout-api`.\\n\\n"
	for _, tc := range []struct {
		name   string
		answer string
		start  func(*Model) // before the click, which needs the tag on screen
		scroll func(*Model) // between the click and the lookup's result
	}{
		{"following the tail", tag + filler.String(), func(m *Model) { m.list.ScrollToTop() }, func(m *Model) { m.list.ScrollToBottom() }},
		{"scrolled up past the tag", filler.String() + tag + "Done.", func(*Model) {}, func(m *Model) { m.list.ScrollBy(-20) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newFollowUpsModel(t, `say("`+tc.answer+`")`)
			m.Update(tea.WindowSizeMsg{Width: 80, Height: 60})
			tc.start(m)
			m.View()
			lookup := clickTag(t, m, "service:checkout-api")
			tc.scroll(m)
			m.View()
			following, top := m.list.Following(), strings.Split(viewText(m), "\n")[0]
			m.Update(msgOf[entityCardMsg](t, lookup))
			m.View()
			_, cmd := m.Update(clickAt(labelAt(t, m, "team:checkout ›")))
			m.Update(msgOf[entityCardMsg](t, cmd))
			after := strings.Split(viewText(m), "\n")[0]
			switch {
			case following && !m.list.Following():
				t.Fatal("the card stopped the transcript following its tail")
			case !following && after != top:
				t.Fatalf("the card scrolled the transcript from %q to %q", top, after)
			}
		})
	}
}

// The pointer turns to a hand over what a click on the card presses.
func TestEntityCardPointerShape(t *testing.T) {
	m := newFollowUpsModel(t, entitiesScript)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 60})
	openService(t, m)
	for _, tc := range []struct {
		label string
		hand  bool
	}{
		{"Runbook ↗", true}, // a placed control
		{"Takes orders and charges cards.", false},
		{"ESC x", true},
	} {
		p := labelAt(t, m, tc.label)
		m.Update(tea.MouseMotionMsg{X: p.X, Y: p.Y})
		if m.pointerIsHand != tc.hand {
			t.Errorf("over %q: hand %v, want %v", tc.label, m.pointerIsHand, tc.hand)
		}
	}
}

// Clicking an investigation link in the transcript opens its card, Add to
// prompt attaches {type: "investigation", id: uuid}, and incident/monitor
// cards drill into their linked investigation.
func TestEntityCardInvestigationLinkAndCrossLinks(t *testing.T) {
	const (
		origin = "https://acme.datadoghq.com"
		invID  = "11111111-1111-4111-8111-111111111111"
	)
	script := `say("Check [the investigation](` + origin + `/bits-ai/investigations/` + invID + `?bits_ref=chat), [incident 42](/incidents/42), and [monitor 12345](/monitors/12345), now.")`
	opened := make(chan string, 1)
	backend := originFake{Fake: &fake.Fake{ContinueDir: t.TempDir(), BundledFixtures: true}, origin: origin}
	m := New(Config{
		Engine: agent.New(backend, agent.Config{}), Catalog: backend,
		OpenURL: func(_ context.Context, url string) error { opened <- url; return nil },
	})
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 60})
	setConversationInput(m, script)
	_, _ = m.submit()
	drainConversationRemote(t, m)
	m.View()

	click := func(label string) tea.Cmd {
		t.Helper()
		m.selection.clicks.reset()
		p := labelAt(t, m, label+",")
		m.Update(clickAt(p))
		_, cmd := m.Update(tea.MouseReleaseMsg(tea.Mouse{X: p.X, Y: p.Y, Button: tea.MouseLeft}))
		return cmd
	}

	// Open directly from the transcript link.
	m.Update(msgOf[entityCardMsg](t, click("the investigation")))
	text := viewText(m)
	if !strings.Contains(text, "Checkout 500s after deploy investigation  ● conclusive") ||
		!strings.Contains(text, "Connection pool exhaustion") ||
		!strings.Contains(text, "incident:42 ›") {
		t.Fatalf("unexpected investigation card:\n%s", text)
	}
	// Open in browser preserves the original link's query string.
	_, cmd := m.Update(clickAt(labelAt(t, m, "Open in browser")))
	msgOf[browserOpenResultMsg](t, cmd)
	if got, want := <-opened, origin+"/bits-ai/investigations/"+invID+"?bits_ref=chat"; got != want {
		t.Errorf("opened %q, want %q", got, want)
	}
	// Add to prompt attaches the investigation entity and closes the card.
	m.Update(clickAt(labelAt(t, m, "Add to prompt")))
	if m.entityCard.open() {
		t.Fatal("card stayed open after Add to prompt")
	}
	ctx := contextFromAttachments(m.editor.Attachments())
	wantCtx := []assistant.ContextEntity{{Type: assistant.EntityInvestigation, ID: invID, Label: "Checkout 500s after deploy"}}
	if ctx == nil || !reflect.DeepEqual(ctx.Entities, wantCtx) {
		t.Fatalf("attached context = %+v, want %+v", ctx, wantCtx)
	}

	// Open incident 42 and drill into its linked investigation.
	m.Update(msgOf[entityCardMsg](t, click("incident 42")))
	text = viewText(m)
	if !strings.Contains(text, "Bits investigation  ● conclusive ›") {
		t.Fatalf("incident card missing investigation row:\n%s", text)
	}
	_, cmd = m.Update(clickAt(labelAt(t, m, "Bits investigation  ● conclusive ›")))
	m.Update(msgOf[entityCardMsg](t, cmd))
	if text := viewText(m); !strings.Contains(text, "Checkout 500s after deploy investigation  ● conclusive") {
		t.Fatalf("incident cross-link did not open investigation card:\n%s", text)
	}

	// Open monitor 12345 and drill into its linked investigation (+1 count).
	m.Update(msgOf[entityCardMsg](t, click("monitor 12345")))
	text = viewText(m)
	if !strings.Contains(text, "Bits investigation  ● conclusive  (+1) ›") {
		t.Fatalf("monitor card missing investigation row:\n%s", text)
	}
	_, cmd = m.Update(clickAt(labelAt(t, m, "Bits investigation  ● conclusive  (+1) ›")))
	m.Update(msgOf[entityCardMsg](t, cmd))
	if text := viewText(m); !strings.Contains(text, "Checkout 500s after deploy investigation  ● conclusive") {
		t.Fatalf("monitor cross-link did not open investigation card:\n%s", text)
	}

	// Open a needs-direction investigation: clicking a proposed direction
	// drafts its full suggested message in the composer without sending it,
	// attaches the investigation, and preserves any existing draft text.
	const needsDirID = "22222222-2222-4222-8222-222222222222"
	promptsBefore := len(m.state.UserPrompts())
	m.editor.Reset()
	m.Update(msgOf[entityCardMsg](t, m.showEntity(cards.Ref{Kind: cards.Investigation, Key: needsDirID})))
	m.promptFocused = true
	text = viewText(m)
	if !strings.Contains(text, "› Compare canary vs baseline pods") {
		t.Fatalf("needs-direction card missing direction row:\n%s", text)
	}
	m.Update(clickAt(labelAt(t, m, "› Compare canary vs baseline pods")))
	if m.engine.OperationActive() || len(m.state.UserPrompts()) != promptsBefore {
		t.Fatalf("drafting a proposed direction started a turn (active=%v, prompts=%d)", m.engine.OperationActive(), len(m.state.UserPrompts()))
	}
	if m.entityCard.open() || m.promptFocused {
		t.Fatalf("card should close and return focus to composer")
	}
	if got, want := m.editor.Value(), "Compare error rates between canary and baseline pods."; got != want {
		t.Fatalf("composer draft = %q, want %q", got, want)
	}
	ctx = contextFromAttachments(m.editor.Attachments())
	wantDirCtx := []assistant.ContextEntity{{Type: assistant.EntityInvestigation, ID: needsDirID, Label: "Checkout errors on /cart"}}
	if ctx == nil || !reflect.DeepEqual(ctx.Entities, wantDirCtx) {
		t.Fatalf("attached context = %+v, want %+v", ctx, wantDirCtx)
	}

	// Clicking another direction appends to the existing draft instead of overwriting it,
	// and remains available even when immediate sending is blocked by a queued prompt.
	m.state.Queued = append(m.state.Queued, agent.QueuedPrompt{Message: "later"})
	m.Update(msgOf[entityCardMsg](t, m.showEntity(cards.Ref{Kind: cards.Investigation, Key: needsDirID})))
	m.promptFocused = true
	if m.entityCard.sendable {
		t.Fatal("setup: entityCard.sendable should be false while prompts are queued")
	}
	viewText(m)
	m.Update(clickAt(labelAt(t, m, "› Check payments-gateway timeouts")))
	m.state.Queued = nil
	if m.engine.OperationActive() || len(m.state.UserPrompts()) != promptsBefore {
		t.Fatalf("drafting while not sendable started a turn")
	}
	wantAppended := "Compare error rates between canary and baseline pods.\nFocus on payments-gateway timeouts during the spike."
	if got := m.editor.Value(); got != wantAppended {
		t.Fatalf("appended draft = %q, want %q", got, wantAppended)
	}

	// When the composer starts with a slash command, clicking a direction
	// refuses to append below it and shows the warning directly on the card.
	m.editor.Reset()
	m.editor.SetValue("/new")
	m.Update(msgOf[entityCardMsg](t, m.showEntity(cards.Ref{Kind: cards.Investigation, Key: needsDirID})))
	m.promptFocused = true
	viewText(m)
	m.Update(clickAt(labelAt(t, m, "› Compare canary vs baseline pods")))
	if !m.entityCard.open() {
		t.Fatal("card should stay open when composer holds a slash command")
	}
	if got := m.editor.Value(); got != "/new" {
		t.Fatalf("composer = %q, want %q unchanged", got, "/new")
	}
	if got := m.editor.Attachments(); len(got) != 0 {
		t.Fatalf("attachments = %+v, want none when slash command blocks draft", got)
	}
	if got := viewText(m); !strings.Contains(got, "slash command") {
		t.Fatalf("card view missing slash-command warning:\n%s", got)
	}

	// When the composer is already at its row limit, clicking a direction
	// rejects the edit without losing draft text or attaching the entity.
	m.editor.Reset()
	fullDraft := strings.Repeat("x\n", 499) + "x"
	m.editor.SetValue(fullDraft)
	m.Update(msgOf[entityCardMsg](t, m.showEntity(cards.Ref{Kind: cards.Investigation, Key: needsDirID})))
	m.promptFocused = true
	viewText(m)
	m.Update(clickAt(labelAt(t, m, "› Compare canary vs baseline pods")))
	if !m.entityCard.open() {
		t.Fatal("card should stay open when direction does not fit")
	}
	if got := m.editor.Value(); got != fullDraft {
		t.Fatalf("full draft was modified on overflow (len=%d, want %d)", len(got), len(fullDraft))
	}
	if got := m.editor.Attachments(); len(got) != 0 {
		t.Fatalf("attachments = %+v, want none on rejected draft", got)
	}
	if got := viewText(m); !strings.Contains(got, "too long") {
		t.Fatalf("card view missing overflow warning:\n%s", got)
	}
}
