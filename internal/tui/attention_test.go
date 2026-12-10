package tui

import (
	"context"
	"strconv"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/tui/cards"
)

func attentionFixture(count int) agent.Attention {
	items := make([]agent.AttentionItem, count)
	for i := range items {
		if i == 0 {
			items[i] = agent.AttentionItem{
				Kind:   agent.AttentionIncident,
				Key:    "42",
				Title:  strings.Repeat("incident ", 15),
				Status: "active",
				Level:  "SEV-2",
				Since:  fixedNow(),
			}
		} else {
			id := strconv.Itoa(12344 + i)
			items[i] = agent.AttentionItem{
				Kind:   agent.AttentionMonitor,
				Key:    id,
				Title:  strings.Repeat("monitor ", 15),
				Status: "Alert",
				Level:  "P2",
				Since:  fixedNow(),
			}
		}
	}
	return agent.Attention{Items: items}
}

// Both lists share the offer's room, so the header must still fit as the
// terminal shrinks, keeping resume rows when Jump to no longer fits below.
func TestAttentionAndResumeFitTheViewport(t *testing.T) {
	m := welcomeModel(120, 50)
	m.attention.now = fixedNow
	m.attention.set(attentionFixture(3))
	m.resume = *resumeFixture(8)
	sawBoth, sawResumeOnly := false, false
	for height := 50; height >= 1; height-- {
		m.height = height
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
	m := welcomeModel(120, 50)
	m.mode = ModeChat
	m.attention.now = fixedNow
	m.resume = *resumeFixture(2)
	m.Update(attentionMsg{result: attentionFixture(2)})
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
	if !m.entityCard.open() || !m.promptFocused {
		t.Fatalf("enter did not open focused entity card: open=%v focused=%v", m.entityCard.open(), m.promptFocused)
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
		theme := welcomeModel(120, 40).styles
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
		m := welcomeModel(120, 32)
		m.mode = ModeChat
		m.attention.now = fixedNow
		m.resume = *resumeFixture(10)
		m.Update(attentionMsg{result: attentionFixture(2)})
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
		m := welcomeModel(120, 40)
		m.mode = ModeChat
		m.attention.now = fixedNow
		_, gen := m.resume.task.start(context.Background(), historyLoadTimeout)
		defer m.resume.task.stop()
		m.Update(attentionMsg{result: attentionFixture(2)})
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
		a.set(agent.Attention{
			Items: []agent.AttentionItem{
				{Kind: agent.AttentionIncident, Key: "2", Title: "Checkout 5xx", Status: "active", Level: "SEV-2", Since: fixedNow()},
				{Kind: agent.AttentionIncident, Key: "1", Title: "Backlog", Status: "stable", Level: "SEV-3", Since: fixedNow()},
				{Kind: agent.AttentionMonitor, Key: "99", Title: "Latency", Status: "Alert", Level: "P3", Since: fixedNow()},
			},
		})
		if !attentionAlert(agent.AttentionItem{Kind: agent.AttentionIncident, Status: "active", Level: "SEV-0"}) {
			t.Fatal("active SEV-0 incident should use the alert pill")
		}
		if !attentionAlert(a.items[0]) || attentionAlert(a.items[1]) || attentionAlert(a.items[2]) {
			t.Fatalf("unexpected alert classification: active=%v stable=%v p3=%v",
				attentionAlert(a.items[0]), attentionAlert(a.items[1]), attentionAlert(a.items[2]))
		}
		theme := welcomeModel(120, 40).styles
		for _, width := range []int{20, 40, 100} {
			for i, line := range strings.Split(a.view(theme, width, 3, true, true), "\n") {
				if w := ansi.StringWidth(line); w > width {
					t.Errorf("width=%d line %d is %d wide: %q", width, i, w, ansi.Strip(line))
				}
			}
		}
	})
}
