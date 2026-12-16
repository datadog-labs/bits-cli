package tui

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tui/cards"
)

func attentionFixture(count int) []attentionItem {
	items := make([]attentionItem, count)
	for i := range items {
		if i == 0 {
			items[i] = attentionItem{
				kind:   attentionIncident,
				key:    "42",
				title:  strings.Repeat("incident ", 15),
				status: "active",
				level:  "SEV-2",
				since:  fixedNow(),
			}
		} else {
			id := strconv.Itoa(12344 + i)
			items[i] = attentionItem{
				kind:   attentionMonitor,
				key:    id,
				title:  strings.Repeat("monitor ", 15),
				status: "Alert",
				level:  "P2",
				since:  fixedNow(),
			}
		}
	}
	return items
}

// Both lists share the offer's room, so the header must still fit as the
// terminal shrinks, keeping resume rows when Jump to no longer fits below.
func TestAttentionAndResumeFitTheViewport(t *testing.T) {
	m := welcomeModel(t, 120, 50)
	m.attention.now = fixedNow
	m.attention.set(attentionFixture(3))
	m.resume = *resumeFixture(8)
	sawBoth, sawResumeOnly := false, false
	for height := 50; height >= 1; height-- {
		m.terminal.height = height
		m.relayout()
		header := m.headerView()
		if got, room := lipgloss.Height(header), m.frame.transcript.Dy(); m.showSplashPanel() && got > room {
			t.Fatalf("height=%d: header %d rows exceeds the %d-row viewport", height, got, room)
		}
		attention, resume := m.attentionVisibleRows() > 0, m.showResume()
		if attention && !resume {
			t.Fatalf("height=%d: Jump to stayed visible after resume ran out of room", height)
		}
		if attention && resume {
			if strings.Index(header, resumeTitle) > strings.Index(header, attentionTitle) {
				t.Fatalf("height=%d: expected %q above %q", height, resumeTitle, attentionTitle)
			}
		}
		sawBoth = sawBoth || (attention && resume)
		sawResumeOnly = sawResumeOnly || (!attention && resume)
	}
	if !sawBoth || !sawResumeOnly {
		t.Fatalf("never saw both lists (%v) or resume alone (%v)", sawBoth, sawResumeOnly)
	}
}

// Resume holds focus by default; walking down past it (or pressing Tab) moves
// into Jump to below, and Enter opens the item's entity card.
func TestWelcomeCursorCrossesListsAndEnterOpensCard(t *testing.T) {
	m := welcomeModel(t, 120, 50)
	m.mode = ModeChat
	m.attention.now = fixedNow
	m.resume = *resumeFixture(2)
	m.Update(attentionMsg{items: attentionFixture(2)})
	if m.attentionFocused() {
		t.Fatal("Jump to stole focus from resume")
	}

	press := func(code rune) { m.Update(tea.KeyPressMsg{Code: code}) }
	press(tea.KeyDown) // second conversation
	if m.attentionFocused() || m.resume.selected != 1 {
		t.Fatalf("after first down: attention=%v resume=%d", m.attentionFocused(), m.resume.selected)
	}
	press(tea.KeyDown) // crosses into Jump to
	if !m.attentionFocused() || m.attentionIndex() != 0 {
		t.Fatalf("cursor not on first Jump to item: attention=%v index=%d", m.attentionFocused(), m.attentionIndex())
	}
	press(tea.KeyUp) // back to last conversation
	if m.attentionFocused() || m.resume.selected != 1 {
		t.Fatalf("cursor not back on last conversation: attention=%v resume=%d", m.attentionFocused(), m.resume.selected)
	}

	// Tab jumps directly between sections.
	press(tea.KeyTab)
	if !m.attentionFocused() || m.attentionIndex() != 0 {
		t.Fatalf("after tab: attention=%v index=%d", m.attentionFocused(), m.attentionIndex())
	}
	press(tea.KeyDown) // second Jump to item (monitor 12345)
	if m.attentionIndex() != 1 {
		t.Fatalf("index = %d, want 1", m.attentionIndex())
	}

	press(tea.KeyEnter)
	if !m.entityCard.open() || m.promptFocus != promptFocusEntityCard {
		t.Fatalf("enter did not open focused entity card: open=%v focus=%v", m.entityCard.open(), m.promptFocus)
	}
	wantRef := cards.Ref{Kind: cards.Monitor, Key: "12345"}
	if m.entityCard.page.ref != wantRef {
		t.Fatalf("card ref = %+v, want %+v", m.entityCard.page.ref, wantRef)
	}
	if m.welcomeIdle() {
		t.Fatal("welcome offers should hide while an entity card is open")
	}
	press(tea.KeyEscape)
	if m.entityCard.open() || !m.attentionFocused() || m.attentionIndex() != 1 {
		t.Fatalf("closing card did not restore Jump to selection: open=%v focused=%v index=%d",
			m.entityCard.open(), m.attentionFocused(), m.attentionIndex())
	}
}

func TestAttentionEdgeCases(t *testing.T) {
	t.Run("scrollable window shows indicator and navigates past visible rows", func(t *testing.T) {
		a := attention{now: fixedNow}
		a.set(attentionFixture(5))
		theme := welcomeModel(t, 120, 40).terminal.styles
		if view := a.view(theme, 80, 2, true, false); !strings.Contains(view, "↓ 3 more below") {
			t.Fatalf("top window missing below indicator: %q", view)
		}
		for range 4 {
			a.move(1, 2)
		}
		if a.selected != 4 {
			t.Fatalf("selected = %d, want 4", a.selected)
		}
		if view := a.view(theme, 80, 2, true, false); !strings.Contains(view, "↑ 3 more above") {
			t.Fatalf("bottom window missing above indicator: %q", view)
		}
	})

	t.Run("crossing up into scrolled resume keeps window aligned", func(t *testing.T) {
		m := welcomeModel(t, 120, 32)
		m.mode = ModeChat
		m.attention.now = fixedNow
		m.resume = *resumeFixture(10)
		m.Update(attentionMsg{items: attentionFixture(2)})
		visible := m.resumeVisibleRows()
		if visible == 0 || visible >= 10 {
			t.Fatalf("expected scrolled resume window, got visible=%d", visible)
		}
		m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
		m.Update(tea.KeyPressMsg{Code: tea.KeyUp})
		wantTop := 10 - visible
		if m.attentionFocused() || m.resume.selected != 9 || m.resume.top != wantTop {
			t.Fatalf("after up-cross: focused=%v selected=%d top=%d (want top=%d)",
				m.attentionFocused(), m.resume.selected, m.resume.top, wantTop)
		}
		m.Update(tea.KeyPressMsg{Code: tea.KeyUp})
		if m.resume.selected != 8 || m.resume.top != wantTop {
			t.Fatalf("after second up: selected=%d top=%d (want top=%d)", m.resume.selected, m.resume.top, wantTop)
		}
	})

	t.Run("jump to holds focus while resume is loading and keeps it once navigated", func(t *testing.T) {
		m := welcomeModel(t, 120, 40)
		m.mode = ModeChat
		m.attention.now = fixedNow
		_, gen := m.resume.task.start(context.Background(), historyLoadTimeout)
		defer m.resume.task.stop()
		m.Update(attentionMsg{items: attentionFixture(2)})
		if !m.attentionFocused() {
			t.Fatal("Jump to should hold focus while resume is loading")
		}
		m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
		m.Update(recentConversationsMsg{
			generation: gen,
			result:     agent.ConversationListResult{Conversations: resumeFixture(3).conversations},
		})
		if !m.attentionFocused() || m.attentionIndex() != 1 {
			t.Fatalf("late conversations stole focus: focused=%v index=%d", m.attentionFocused(), m.attentionIndex())
		}
	})

	t.Run("status pills reflect severity and fit narrow widths", func(t *testing.T) {
		a := attention{now: fixedNow}
		a.set([]attentionItem{
			{kind: attentionIncident, key: "2", title: "Checkout 5xx", status: "active", level: "SEV-2", since: fixedNow()},
			{kind: attentionIncident, key: "1", title: "Backlog", status: "stable", level: "SEV-3", since: fixedNow()},
			{kind: attentionMonitor, key: "99", title: "Latency", status: "Alert", level: "P3", since: fixedNow()},
		})
		if !attentionAlert(attentionItem{kind: attentionIncident, status: "active", level: "SEV-0"}) {
			t.Fatal("active SEV-0 incident should use the alert pill")
		}
		if !attentionAlert(a.items[0]) || attentionAlert(a.items[1]) || attentionAlert(a.items[2]) {
			t.Fatalf("unexpected alert classification: active=%v stable=%v p3=%v",
				attentionAlert(a.items[0]), attentionAlert(a.items[1]), attentionAlert(a.items[2]))
		}
		theme := welcomeModel(t, 120, 40).terminal.styles
		for _, width := range []int{20, 40, 100} {
			for i, line := range strings.Split(a.view(theme, width, 3, true, true), "\n") {
				if w := ansi.StringWidth(line); w > width {
					t.Errorf("width=%d line %d is %d wide: %q", width, i, w, ansi.Strip(line))
				}
			}
		}
	})
}

type stubAttentionSource struct {
	user        assistant.CurrentUser
	incidents   []assistant.Incident
	incidentErr error
	teams       []string
	teamsErr    error
	monitors    []assistant.AlertingMonitor
	monitorErr  error
	gotTeams    *[]string
}

func (s stubAttentionSource) CurrentUser(context.Context) (assistant.CurrentUser, error) {
	return s.user, nil
}

func (s stubAttentionSource) ActiveIncidents(context.Context, string, int, time.Time) ([]assistant.Incident, error) {
	return s.incidents, s.incidentErr
}

func (s stubAttentionSource) UserTeamHandles(context.Context) ([]string, error) {
	return s.teams, s.teamsErr
}

func (s stubAttentionSource) RecentAlertingMonitors(_ context.Context, _ string, teams []string, _ int) ([]assistant.AlertingMonitor, error) {
	if s.gotTeams != nil {
		*s.gotTeams = teams
	}
	return s.monitors, s.monitorErr
}

func TestLoadAttention(t *testing.T) {
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	var passedTeams []string
	src := stubAttentionSource{
		user: assistant.CurrentUser{Handle: "alex@example.com"},
		incidents: []assistant.Incident{
			{PublicID: 4, Title: "Log delay", Severity: "SEV-3", State: "stable", Created: now},
			{PublicID: 2, Title: "Checkout errors", Severity: "SEV-2", State: "active", Created: now.Add(-time.Hour)},
			{PublicID: 3, Title: "Payments down", Severity: "SEV-1", State: "active", Created: now.Add(-2 * time.Hour)},
			{PublicID: 5, Title: "Region outage", Severity: "SEV-0", State: "active", Created: now.Add(-3 * time.Hour)},
		},
		teams: []string{"checkout"},
		monitors: []assistant.AlertingMonitor{
			{ID: 12346, Name: "Redis pool", Priority: 3, Triggered: now},
			{ID: 12345, Name: "Auth burn", Priority: 1, Triggered: now.Add(-time.Minute)},
			{ID: 12347, Name: "Unrated alert", Triggered: now},
		},
		gotTeams: &passedTeams,
	}

	got, err := loadAttention(context.Background(), src, 10, now)
	if err != nil {
		t.Fatalf("loadAttention: %v", err)
	}
	wantKeys := []string{"5", "3", "2", "12345", "12346", "12347", "4"}
	if len(got) != len(wantKeys) {
		t.Fatalf("got %d items, want %d: %+v", len(got), len(wantKeys), got)
	}
	for i, want := range wantKeys {
		if got[i].key != want {
			t.Errorf("item[%d].key = %q, want %q (all: %+v)", i, got[i].key, want, got)
		}
	}
	if len(passedTeams) != 1 || passedTeams[0] != "checkout" {
		t.Errorf("passed teams = %v, want [checkout]", passedTeams)
	}
}

func TestLoadAttentionDropsFailingSource(t *testing.T) {
	src := stubAttentionSource{
		user:        assistant.CurrentUser{Handle: "alex@example.com"},
		incidentErr: errors.New("403 forbidden"),
		teamsErr:    errors.New("403 forbidden"),
		monitors:    []assistant.AlertingMonitor{{ID: 12345, Name: "API latency"}},
	}

	got, err := loadAttention(context.Background(), src, 3, time.Now())
	if err != nil {
		t.Fatalf("loadAttention failed when one source failed: %v", err)
	}
	if len(got) != 1 || got[0].kind != attentionMonitor || got[0].key != "12345" {
		t.Fatalf("items = %+v, want only the monitor", got)
	}
}

func TestLoadAttentionGuardsLimit(t *testing.T) {
	for _, limit := range []int{-1, 0} {
		got, err := loadAttention(context.Background(), stubAttentionSource{}, limit, time.Now())
		if err != nil || len(got) != 0 {
			t.Fatalf("limit=%d: got %+v, err=%v; want empty, nil", limit, got, err)
		}
	}
}
