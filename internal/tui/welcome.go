package tui

import (
	"context"
	"net/url"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/auth"
	"github.com/datadog-labs/bits-cli/internal/site"
	"github.com/datadog-labs/bits-cli/internal/tui/chat"
	"github.com/datadog-labs/bits-cli/internal/tui/escape"
	"github.com/datadog-labs/bits-cli/internal/tui/graphics"
	"github.com/datadog-labs/bits-cli/internal/tui/splash"
	"github.com/datadog-labs/bits-cli/internal/tui/textwrap"
	"github.com/datadog-labs/bits-cli/internal/update"
)

const (
	welcomeGap = 2

	// Narrower than this, fact values truncate to noise, so they are dropped.
	welcomeMinFactsWidth = 12

	aiNotice = "Bits is an AI assistant. It can make mistakes — review its suggestions and actions."
)

// welcomeLogoWidth is the wider of the two logo forms. Gating on it rather than
// on the current form keeps the probe's answer from changing visibility.
var welcomeLogoWidth = max(lipgloss.Width(splash.Wordmark()), splash.Columns)

// showSplashPanel gates on both dimensions. The panel is the transcript's
// first rows for the whole session, but a viewport that cannot hold it would
// otherwise leave no room for the conversation, and follow mode would scroll a
// taller header off at launch.
func (m *Model) showSplashPanel() bool {
	if m.frame.transcript.Dy() < m.splashPanelHeight() {
		return false
	}
	return m.welcomeContentWidth() >= welcomeLogoWidth
}

type splashCacheKey struct {
	width     int
	isDark    bool
	graphics  graphics.Support
	version   string
	workspace string
	user      assistant.CurrentUser
	org       string
	site      string
	model     string
	authMode  string
}

type splashCache struct {
	key    splashCacheKey
	panel  string
	height int
}

func (m *Model) splashPanel() (string, int) {
	runtime := m.engine.Status()
	key := splashCacheKey{
		width:     m.terminal.width,
		isDark:    m.terminal.styles.IsDark,
		graphics:  m.terminal.graphics.Support,
		version:   m.version,
		workspace: m.workspaceLabel(),
		user:      m.currentUser,
		org:       runtime.Backend.Org,
		site:      runtime.Backend.Site,
		model:     runtime.Model,
		authMode:  runtime.Backend.AuthenticationMode,
	}
	if m.splash.panel != "" && m.splash.key == key {
		return m.splash.panel, m.splash.height
	}
	body := m.splashPanelBody()
	height := lipgloss.Height(body) + m.terminal.styles.Panel.Frame.GetVerticalFrameSize()
	// The splash box edges the composer, not the panels: the two frame the same
	// column, so the border is read off Input.Block rather than copied.
	panel := m.terminal.styles.Panel.Frame.
		Width(m.welcomePanelWidth()).
		MarginLeft(max(0, m.terminal.styles.Panel.HorizontalMargin)).
		BorderForeground(m.terminal.styles.Input.Block.GetBorderTopForeground()).
		Render(body)
	m.splash = splashCache{key: key, panel: panel, height: height}
	return panel, height
}

func (m *Model) splashPanelHeight() int {
	_, height := m.splashPanel()
	return height
}

// welcomePanelWidth spans the terminal less the panel margin. Panel.MaxWidth is
// not applied: this is a banner, not a centered dialog.
func (m *Model) welcomePanelWidth() int {
	return max(1, m.terminal.width-2*max(0, m.terminal.styles.Panel.HorizontalMargin))
}

func (m *Model) welcomeContentWidth() int {
	return max(1, m.welcomePanelWidth()-m.terminal.styles.Panel.Frame.GetHorizontalFrameSize())
}

// welcomeLogo returns the image once the terminal answers the graphics probe,
// the wordmark otherwise. Both are splash.Rows tall.
func (m *Model) welcomeLogo() string {
	if m.terminal.graphics.Support == graphics.Supported {
		return splash.Placeholder()
	}
	return m.terminal.styles.Logo.Render(splash.Wordmark())
}

func (m *Model) splashPanelView() string {
	panel, _ := m.splashPanel()
	return panel
}

func (m *Model) splashPanelBody() string {
	width := m.welcomeContentWidth()
	if facts := m.welcomeFacts(width - welcomeLogoWidth - welcomeGap); facts != "" {
		return lipgloss.JoinHorizontal(lipgloss.Center, m.welcomeLogo(), strings.Repeat(" ", welcomeGap), facts)
	}
	notice := textwrap.WrapProseText(width, aiNotice, m.terminal.styles.Text.Secondary)
	return lipgloss.JoinVertical(lipgloss.Left, m.welcomeLogo(), "", notice)
}

func (m *Model) welcomeFacts(width int) string {
	if width < welcomeMinFactsWidth {
		return ""
	}

	runtime := m.engine.Status()

	name := m.terminal.styles.Text.Primary.Bold(true).Render("bits")
	if m.version != "" {
		// As given: module versions already carry a "v".
		name += m.terminal.styles.Text.Secondary.Render(" " + m.version)
	}
	lines := []string{ansi.Truncate(name, width, "…")}

	orgAlias := ""
	if !auth.IsDefaultOrg(runtime.Backend.Org) {
		orgAlias = runtime.Backend.Org
	}
	for _, value := range []string{
		joinFacts(orgAlias,
			firstNonEmpty(m.currentUser.Name, m.currentUser.Handle, m.currentUser.Email),
			strings.TrimSpace(m.currentUser.Organization), webHostOf(runtime.Backend.Site)),
		joinFacts(runtime.Model, authenticationLabel(runtime.Backend.AuthenticationMode)),
		m.workspaceLabel(),
	} {
		if value == "" {
			continue
		}
		value = ansi.Truncate(escape.SingleLine(value), width, "…")
		lines = append(lines, m.terminal.styles.Text.Secondary.Render(value))
	}
	lines = append(lines, "")
	lines = append(lines, textwrap.WrapProse(width, aiNotice, m.terminal.styles.Text.Secondary)...)
	return strings.Join(lines, "\n")
}

// webHostOf names the Datadog web app for an API base URL, as users know it
// from the browser. A host outside the catalog stays as configured, and what
// will not parse passes through.
func webHostOf(apiSite string) string {
	parsed, err := url.Parse(apiSite)
	if err != nil || parsed.Hostname() == "" {
		return apiSite
	}
	if web, ok := site.WebHostForAssistantHost(parsed.Hostname()); ok {
		return web
	}
	return parsed.Hostname()
}

// joinFacts shares one row between related facts, skipping unknown ones, so
// facts arriving late never change the panel's height.
func joinFacts(values ...string) string {
	var known []string
	for _, value := range values {
		if value != "" {
			known = append(known, value)
		}
	}
	return strings.Join(known, " · ")
}

type currentUserMsg struct{ user assistant.CurrentUser }

// fetchCurrentUser names the login and org for the welcome panel. A failure
// stays silent: the panel only loses the names, and /status explains why.
func (m *Model) fetchCurrentUser() tea.Cmd {
	engine := m.engine
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), historyLoadTimeout)
		defer cancel()
		identity, err := engine.CurrentUser(ctx)
		if err != nil {
			return nil
		}
		return currentUserMsg{user: identity}
	}
}

// authenticationLabel names only a mode the user chose: OAuth is the default,
// so naming it on every launch says nothing. Unknown modes pass through.
func authenticationLabel(mode string) string {
	switch mode {
	case "oauth":
		return ""
	case "api-key":
		return "API key auth"
	default:
		return mode
	}
}

// welcomeIdle gates the welcome offers on an idle, empty transcript, an empty
// composer, and a visible splash panel.
func (m *Model) welcomeIdle() bool {
	// The operation, not just the transcript: a submitted turn empties the
	// composer and publishes no block until its first event, and resuming during
	// it would hit the engine gate.
	if len(m.state.Blocks) != 0 || m.op.busy() || !m.editor.Empty() || m.prompt() != nil {
		return false
	}
	return m.showSplashPanel()
}

// welcomeOfferHeight reserves the panel, its gap, and transcript notices before
// sizing either welcome offer. Otherwise following the tail clips the panel.
func (m *Model) welcomeOfferHeight() int {
	return m.frame.transcript.Dy() - m.splashPanelHeight() - 1 - m.list.NoticeRows()
}

// showResume gates the offer on the welcome conditions, a running or non-empty
// fetch, and room for at least one row. A pending update offer takes its place.
func (m *Model) showResume() bool {
	if m.resume.rows() == 0 || m.showUpgrade() || !m.welcomeIdle() {
		return false
	}
	return m.resumeVisibleRows() > 0
}

// resumeVisibleRows is how many conversations fit below the panel, leaving
// room for Jump to below when both fit, at most resumeMaxRows, and 0 when not
// even one fits.
func (m *Model) resumeVisibleRows() int {
	available := m.welcomeOfferHeight()
	if rows := m.attentionVisibleRows(); rows > 0 {
		available -= m.attention.blockHeight(rows) + 1 // and the gap above Jump to
	}
	for rows := min(resumeMaxRows, m.resume.rows()); rows > 0; rows-- {
		if resumeBlockHeight(rows) <= available {
			return rows
		}
	}
	return 0
}

// attentionVisibleRows is how many Jump to items fit below the resume offer
// (or directly below the panel when resume is empty), at most attentionRows.
// Resume keeps at least three rows when available before Jump to claims space.
func (m *Model) attentionVisibleRows() int {
	if m.attention.empty() || m.showUpgrade() || !m.welcomeIdle() {
		return 0
	}
	available := m.welcomeOfferHeight()
	if minResume := min(3, m.resume.rows()); minResume > 0 {
		available -= resumeBlockHeight(minResume) + 1
	} else {
		available-- // hint row when Jump to stands alone
	}
	for rows := min(attentionRows, len(m.attention.items)); rows > 0; rows-- {
		if m.attention.blockHeight(rows) <= available {
			return rows
		}
	}
	return 0
}

// resumeFocusable reports whether the resume offer has selectable rows. While
// conversations are still loading, Jump to can take focus instead of leaving
// the cursor on the non-selectable loading row.
func (m *Model) resumeFocusable() bool {
	return m.showResume() && !m.resume.empty()
}

// attentionFocused reports whether the welcome cursor is on Jump to. Resume
// holds focus by default once loaded; Jump to takes it when moved there or
// when resume has no selectable rows.
func (m *Model) attentionFocused() bool {
	return m.attentionVisibleRows() > 0 && (m.attention.focused || !m.resumeFocusable())
}

// attentionIndex is the selected item in Jump to.
func (m *Model) attentionIndex() int {
	return min(max(m.attention.selected, 0), len(m.attention.items)-1)
}

// toggleWelcomeSection switches focus between Recent conversations and Jump to.
func (m *Model) toggleWelcomeSection() {
	if m.attentionVisibleRows() == 0 || !m.resumeFocusable() {
		return
	}
	m.attention.focused = !m.attention.focused
	if m.attention.focused {
		m.attention.selected, m.attention.top = 0, 0
	}
}

// moveWelcome walks one cursor across the resume offer and Jump to below it.
func (m *Model) moveWelcome(delta int) {
	rows := m.attentionVisibleRows()
	if m.attentionFocused() {
		if m.attention.selected == 0 && delta < 0 && m.resumeFocusable() {
			m.attention.focused = false
			m.resume.selectLast(m.resumeVisibleRows())
			return
		}
		// Latch focus on Jump to once the user navigates inside it so a late
		// recentConversationsMsg does not pull the cursor away mid-navigation.
		m.attention.focused = true
		m.attention.move(delta, rows)
		return
	}
	if delta > 0 && rows > 0 && m.resume.selected >= len(m.resume.conversations)-1 {
		m.attention.focused, m.attention.selected, m.attention.top = true, 0, 0
		return
	}
	m.attention.focused = false
	m.resume.move(delta, m.resumeVisibleRows())
}

// headerView is the transcript's leading content: the splash panel, plus the
// update offer, or the resume offer and Jump to below it, separated by one
// blank row when one applies.
func (m *Model) headerView() string {
	if !m.showSplashPanel() {
		return ""
	}
	header := m.splashPanelView()
	width := m.welcomePanelWidth()
	var block string
	switch attRows := m.attentionVisibleRows(); {
	case m.showUpgrade():
		block = m.upgradeView(width)
	case attRows > 0 && m.showResume():
		hint := resumeHint
		if m.attentionFocused() {
			hint = attentionHint
		}
		block = m.resume.viewFocused(m.terminal.styles, width, m.resumeVisibleRows(), !m.attentionFocused(), false) +
			"\n\n" + m.attention.view(m.terminal.styles, width, attRows, m.attentionFocused(), m.resumeFocusable()) +
			"\n" + offerHint(m.terminal.styles, width, hint)
	case attRows > 0:
		block = m.attention.view(m.terminal.styles, width, attRows, true, false) +
			"\n" + offerHint(m.terminal.styles, width, attentionHint)
	case m.showResume():
		block = m.resume.view(m.terminal.styles, width, m.resumeVisibleRows())
	default:
		return header
	}
	return header + "\n\n" + lipgloss.NewStyle().MarginLeft(max(0, m.terminal.styles.Panel.HorizontalMargin)).Render(block)
}

// upgradePrompt is the update offer. Until answered it takes the resume
// offer's place on the welcome screen, under the same conditions.
type upgradePrompt struct {
	offer     *update.Offer
	pending   bool
	cursor    int
	requested bool
}

func newUpgradePrompt(offer *update.Offer) upgradePrompt {
	return upgradePrompt{offer: offer, pending: offer != nil && offer.Latest != ""}
}

var upgradeChoices = [...]string{"Update now", "Remind me later", "Skip this version"}

const upgradeHint = " ↑/↓ choose · start typing for a new conversation "

// UpgradeRequested reports whether the user asked to update Bits. The session
// has quit; the caller runs the installer.
func (m *Model) UpgradeRequested() bool { return m.upgrade.requested }

func (m *Model) showUpgrade() bool {
	return m.upgrade.pending && m.welcomeIdle() &&
		resumeBlockHeight(len(upgradeChoices)) <= m.welcomeOfferHeight()
}

func (m *Model) moveUpgrade(delta int) {
	m.upgrade.cursor = min(max(m.upgrade.cursor+delta, 0), len(upgradeChoices)-1)
}

// chooseUpgrade answers the offer, which then gives way to the resume offer.
func (m *Model) chooseUpgrade() tea.Cmd {
	m.upgrade.pending = false
	var err error
	switch m.upgrade.cursor {
	case 0:
		_, cmd := m.requestUpgrade()
		return cmd
	case 1:
		err = m.upgrade.offer.Postpone()
	case 2:
		err = m.upgrade.offer.Skip()
	}
	if err != nil {
		return m.postNotice(notice(chat.NoticeError, err, "Could not save your update choice."))
	}
	return nil
}

// requestUpgrade ends the session like /quit, since the installer needs the
// terminal, and leaves the command layer to run it.
func (m *Model) requestUpgrade() (tea.Model, tea.Cmd) {
	if m.upgrade.offer == nil {
		return m, m.postNotice(notice(chat.NoticeWarn, update.ErrUnsupportedInstallation,
			"Automatic updates are unavailable for this installation. To get them, reinstall Bits: "+update.InstallGuide))
	}
	m.upgrade.pending = false
	m.upgrade.requested = true
	return m.quit()
}

// upgradeView renders exactly resumeBlockHeight(len(upgradeChoices)) rows,
// laid out like the resume offer so either can fill the same space.
func (m *Model) upgradeView(width int) string {
	offer := m.upgrade.offer
	title := "Bits " + offer.Latest + " is available. You're on " + offer.Current + "."
	lines := []string{
		ansi.Truncate(m.terminal.styles.Text.Primary.Bold(true).Render(title), width, "…"),
		"",
	}
	for i, label := range upgradeChoices {
		if i > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, offerRow(m.terminal.styles, width, i == m.upgrade.cursor, label, ""))
	}
	return strings.Join(append(lines, "", offerHint(m.terminal.styles, width, upgradeHint)), "\n")
}
