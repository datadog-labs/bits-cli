package tui

import (
	"context"
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"charm.land/bubbles/v2/cursor"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/kitty"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/agent/fake"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tui/chat"
	"github.com/datadog-labs/bits-cli/internal/tui/graphics"
	loginui "github.com/datadog-labs/bits-cli/internal/tui/login"
	"github.com/datadog-labs/bits-cli/internal/tui/splash"
	"github.com/datadog-labs/bits-cli/internal/tui/styles"
	"github.com/datadog-labs/bits-cli/internal/update"
)

func welcomeModel(t *testing.T, width, height int) *Model {
	m := newBareModel(t)
	m.version = "v0.1.2"
	m.workspaceDisplayPath = "~/go/src/github.com/datadog-labs/bits-cli"
	m.Update(tea.WindowSizeMsg{Width: width, Height: height})
	return m
}

// welcomeModels covers both fact counts: on a backend that reports nothing only
// the name and path are known; on the fake the backend and authentication rows
// appear too.
func welcomeModels(t *testing.T, width, height int) map[string]*Model {
	engined := welcomeModel(t, width, height)
	engined.engine = agent.New(fake.New(), agent.Config{})
	return map[string]*Model{"bare": welcomeModel(t, width, height), "engine": engined}
}

// A fact line wider than its column wraps, growing the block past its
// reservation.
func TestWelcomeFactsNeverExceedTheirWidth(t *testing.T) {
	for name, m := range welcomeModels(t, 200, 40) {
		for width := welcomeMinFactsWidth; width <= 80; width++ {
			for i, line := range strings.Split(m.welcomeFacts(width), "\n") {
				if got := ansi.StringWidth(line); got > width {
					t.Fatalf("%s: facts(%d) line %d measures %d columns", name, width, i, got)
				}
			}
		}
	}
}

// resumeVisibleRows budgets the offer against splashPanelHeight, so the panel
// must occupy exactly that many lines in either logo form.
func TestWelcomeBlockHeightMatchesReservation(t *testing.T) {
	for name, m := range welcomeModels(t, 0, 40) {
		for _, ready := range []bool{false, true} {
			m.terminal.graphics = supportFor(ready)
			for width := minimumChatWidth; width <= 200; width++ {
				m.terminal.width = width
				if !m.showSplashPanel() {
					continue
				}
				if got := lipgloss.Height(m.splashPanelView()); got != m.splashPanelHeight() {
					t.Fatalf("%s ready=%v width=%d: block is %d rows, want %d",
						name, ready, width, got, m.splashPanelHeight())
				}
			}
		}
	}
}

// A terminal too narrow for the logo must hide the block, not wrap it.
func TestWelcomeBlockNeverOverflowsTerminalWidth(t *testing.T) {
	for name, m := range welcomeModels(t, 0, 40) {
		for _, ready := range []bool{false, true} {
			m.terminal.graphics = supportFor(ready)
			for width := minimumChatWidth; width <= 200; width++ {
				m.terminal.width = width
				if !m.showSplashPanel() {
					continue
				}
				if got := lipgloss.Width(m.splashPanelView()); got > width {
					t.Fatalf("%s ready=%v width=%d: block measures %d columns",
						name, ready, width, got)
				}
			}
		}
	}
}

func TestWelcomeLogoCentersAgainstTheTallerColumn(t *testing.T) {
	for _, ready := range []bool{false, true} {
		m := welcomeModels(t, 60, 40)["engine"]
		m.terminal.graphics = supportFor(ready)
		rows := strings.Split(ansi.Strip(m.splashPanelBody()), "\n")
		logoWidth := lipgloss.Width(m.welcomeLogo())

		first := -1
		for i, row := range rows {
			if strings.TrimSpace(ansi.Truncate(row, logoWidth, "")) != "" {
				first = i
				break
			}
		}
		if want := (len(rows) - splash.Rows + 1) / 2; first != want {
			t.Fatalf("ready=%v: logo starts on row %d of %d, want %d (centered)",
				ready, first, len(rows), want)
		}
	}
}

// Truncated one-character values would read as noise beside the logo.
func TestWelcomeFactsDroppedWhenTooNarrow(t *testing.T) {
	if facts := welcomeModel(t, 80, 40).welcomeFacts(welcomeMinFactsWidth - 1); facts != "" {
		t.Errorf("facts rendered at sub-minimum width: %q", facts)
	}
}

// The login shares existing rows so a late answer never moves the panel; a
// failed lookup leaves those rows alone.
func TestWelcomeFactsShowCurrentUser(t *testing.T) {
	for name, tc := range map[string]struct {
		identity assistant.CurrentUser
		err      error
		want     []string
	}{
		"names": {
			identity: assistant.CurrentUser{Name: "Ada", Handle: "ada@example.com", Organization: "Datadog HQ", OrganizationID: "abc"},
			want:     []string{"Ada · Datadog HQ · us3.datadoghq.com"},
		},
		"fallbacks": {
			identity: assistant.CurrentUser{Email: "ada@example.com", OrganizationID: "abc"},
			want:     []string{"ada@example.com · us3.datadoghq.com"},
		},
		"error": {err: assistant.ErrForbidden, want: []string{"us3.datadoghq.com"}},
	} {
		m := welcomeModel(t, 100, 40)
		m.engine = agent.New(&statusIdentityResultBackend{
			localStatusBackend: &localStatusBackend{t: t},
			identity:           tc.identity,
			err:                tc.err,
		}, agent.Config{})
		before := len(strings.Split(m.welcomeFacts(60), "\n"))
		if msg := m.fetchCurrentUser()(); msg != nil {
			m.Update(msg)
		}
		lines := strings.Split(ansi.Strip(m.welcomeFacts(60)), "\n")
		for _, want := range tc.want {
			if !slices.Contains(lines, want) {
				t.Errorf("%s: facts %q lack the row %q", name, lines, want)
			}
		}
		if after := len(lines); after != before {
			t.Errorf("%s: facts grew from %d to %d rows", name, before, after)
		}
	}
}

// The gate is the transcript viewport, so the boundary moves with the footer
// and composer rather than with m.height alone.
func TestWelcomeHiddenUntilTerminalIsTallEnough(t *testing.T) {
	tall := welcomeModel(t, 100, 40)
	needed := tall.splashPanelHeight() + chatComposerGapHeight + chatFooterHeight + tall.editor.Height()

	if welcomeModel(t, 100, needed-1).showSplashPanel() {
		t.Error("splash panel shown on a terminal too short to hold it")
	}
	if !welcomeModel(t, 100, needed).showSplashPanel() {
		t.Error("splash panel hidden on a terminal tall enough to hold it")
	}
}

func TestWelcomeNoticeSitsOneBlankRowBelowTheFacts(t *testing.T) {
	const want = "Bits is an AI assistant. It can make mistakes — review its suggestions and actions."
	m := welcomeModels(t, 84, 40)["engine"]
	logoWidth := lipgloss.Width(m.welcomeLogo())
	width := m.welcomeContentWidth() - welcomeLogoWidth - welcomeGap
	column := columnText(strings.Split(ansi.Strip(m.splashPanelBody()), "\n"), logoWidth)

	at := -1
	for i, row := range column {
		if strings.HasPrefix(strings.TrimSpace(row), "Bits is") {
			at = i
			break
		}
	}
	if at < 2 {
		t.Fatalf("notice missing or lacks separating facts row (found at %d)", at)
	}
	if column[at-1] != "" {
		t.Fatalf("row above the notice is %q, want one blank separator row", column[at-1])
	}
	if !strings.Contains(column[at-2], "bits-cli") {
		t.Fatalf("row above the separator is %q, want the working-directory fact", column[at-2])
	}
	var lines []string
	for _, row := range column[at:] {
		if strings.TrimSpace(row) == "" {
			t.Fatal("blank row inside the notice")
		}
		if got := ansi.StringWidth(row); got > width {
			t.Fatalf("notice row %q measures %d columns, want at most %d", row, got, width)
		}
		lines = append(lines, row)
	}
	if len(lines) < 2 {
		t.Fatalf("notice did not wrap at %d columns", width)
	}
	if got := strings.Join(lines, " "); got != want {
		t.Fatalf("notice reads %q, want %q", got, want)
	}
}

func TestWelcomeNoticeStandsAloneBelowTheLogo(t *testing.T) {
	for _, ready := range []bool{false, true} {
		m := welcomeModels(t, 45, 30)["engine"]
		m.terminal.graphics = supportFor(ready)
		if !m.showSplashPanel() {
			t.Fatalf("ready=%v: splash panel hidden at 45 columns", ready)
		}
		rows := strings.Split(ansi.Strip(m.splashPanelBody()), "\n")
		if len(rows) < splash.Rows+2 {
			t.Fatalf("ready=%v: body is %d rows, want the logo, a blank row, and the notice", ready, len(rows))
		}
		if got := strings.TrimSpace(rows[splash.Rows]); got != "" {
			t.Fatalf("ready=%v: row %d is %q, want one blank row between the logo and the notice", ready, splash.Rows, got)
		}
		lines := make([]string, 0, len(rows))
		for _, row := range rows[splash.Rows+1:] {
			if got := ansi.StringWidth(row); got > m.welcomeContentWidth() {
				t.Fatalf("ready=%v: notice row %q measures %d columns, want at most %d", ready, row, got, m.welcomeContentWidth())
			}
			lines = append(lines, strings.TrimRight(row, " "))
		}
		if got := strings.Join(lines, " "); got != aiNotice {
			t.Fatalf("ready=%v: notice reads %q, want %q", ready, got, aiNotice)
		}
	}
}

func columnText(rows []string, logoWidth int) []string {
	out := make([]string, len(rows))
	for i, row := range rows {
		out[i] = strings.TrimRight(strings.TrimPrefix(row, ansi.Truncate(row, logoWidth+welcomeGap, "")), " ")
	}
	return out
}

func TestWebHostOf(t *testing.T) {
	for site, want := range map[string]string{
		"https://api.datadoghq.com":       "app.datadoghq.com",
		"https://api.datadoghq.eu/api/v2": "app.datadoghq.eu",
		"https://api.us3.datadoghq.com":   "us3.datadoghq.com",
		"https://assistant.example.com":   "assistant.example.com",
		"":                                "",
		"not a url":                       "not a url",
	} {
		if got := webHostOf(site); got != want {
			t.Errorf("webHostOf(%q) = %q, want %q", site, got, want)
		}
	}
}

func TestAuthenticationLabel(t *testing.T) {
	for mode, want := range map[string]string{
		"oauth":               "",
		"api-key":             "API key auth",
		"none (fake backend)": "none (fake backend)",
	} {
		if got := authenticationLabel(mode); got != want {
			t.Errorf("authenticationLabel(%q) = %q, want %q", mode, got, want)
		}
	}
}

func TestJoinFactsJoinsKnownValues(t *testing.T) {
	if got := joinFacts("claude-opus", "OAuth"); got != "claude-opus · OAuth" {
		t.Errorf("both values: got %q", got)
	}
	if got := joinFacts("", "OAuth"); got != "OAuth" {
		t.Errorf("first absent: got %q", got)
	}
	if got := joinFacts("claude-opus", ""); got != "claude-opus" {
		t.Errorf("second absent: got %q", got)
	}
}

// The build version already has a v prefix, so the block must
// not add one: an untagged build otherwise reads "vdev".
func TestWelcomeVersionRenderedAsGiven(t *testing.T) {
	for _, version := range []string{"v0.1.2", "dev", "dev-abc1234"} {
		m := welcomeModel(t, 120, 40)
		m.version = version
		first := strings.SplitN(ansi.Strip(m.welcomeFacts(60)), "\n", 2)[0]
		if want := "bits " + version; first != want {
			t.Errorf("version %q rendered as %q, want %q", version, first, want)
		}
	}
}

func graphicsReply(id int, payload string) uv.KittyGraphicsEvent {
	return uv.KittyGraphicsEvent{Options: kitty.Options{ID: id}, Payload: []byte(payload)}
}

func supportFor(ready bool) graphics.Detection {
	if ready {
		return graphics.Detection{Support: graphics.Supported}
	}
	return graphics.Detection{}
}

func TestGraphicsStartupOverride(t *testing.T) {
	for name, tc := range map[string]struct {
		env     map[string]string
		profile colorprofile.Profile
		want    graphics.Support
	}{
		"rex auto":            {env: map[string]string{"TERM_PROGRAM": "rex"}, profile: colorprofile.TrueColor, want: graphics.Supported},
		"on unknown terminal": {env: map[string]string{"BITS_GRAPHICS": "on"}, profile: colorprofile.TrueColor, want: graphics.Supported},
		"off rex":             {env: map[string]string{"BITS_GRAPHICS": "off", "TERM_PROGRAM": "rex"}, profile: colorprofile.TrueColor, want: graphics.Unsupported},
		"on below truecolor":  {env: map[string]string{"BITS_GRAPHICS": "on"}, profile: colorprofile.ANSI256, want: graphics.Unsupported},
		"on in tmux":          {env: map[string]string{"BITS_GRAPHICS": "on", "TMUX": "/tmp/tmux"}, profile: colorprofile.TrueColor, want: graphics.Unsupported},
		"on in screen":        {env: map[string]string{"BITS_GRAPHICS": "on", "STY": "1234.tty"}, profile: colorprofile.TrueColor, want: graphics.Unsupported},
		"on in zellij":        {env: map[string]string{"BITS_GRAPHICS": "on", "ZELLIJ": "0"}, profile: colorprofile.TrueColor, want: graphics.Unsupported},
	} {
		t.Run(name, func(t *testing.T) {
			terminalEnv(t, tc.env)
			// Detection runs during login, before the handoff to chat.
			s := NewStartup(context.Background(), nil, loginui.New(context.Background(), nil), nil)
			s.Init()
			s.Update(tea.ColorProfileMsg{Profile: tc.profile})
			s.Update(graphicsReply(graphics.ProbeID, "OK"))
			_, cmd := s.Update(uv.PrimaryDeviceAttributesEvent{62})
			if s.terminal.graphics.Support != tc.want || (cmd != nil) != (tc.want == graphics.Supported) {
				t.Fatalf("support = %v, transmit = %v, want %v", s.terminal.graphics.Support, cmd != nil, tc.want)
			}
		})
	}
}

// The handler is where a regression would silently disable the image path or
// enable it on a terminal that cannot paint, so the wiring is pinned here and
// not only in the predicates it calls.
func TestGraphicsReplyDrivesLogoForm(t *testing.T) {
	for name, tc := range map[string]struct {
		before, want graphics.Support
		prior        []tea.Msg
		event        tea.Msg
		wantTrans    bool
	}{
		"probe ok waits for identity and DA1": {
			event: graphicsReply(graphics.ProbeID, "OK"), want: graphics.Unknown,
		},
		"rex identity enables the image at DA1": {
			prior: []tea.Msg{graphicsReply(graphics.ProbeID, "OK"), tea.TerminalVersionMsg{Name: "rex 0.0.1793981048-g01d6c4"}},
			event: uv.PrimaryDeviceAttributesEvent{62, 22}, want: graphics.Supported, wantTrans: true,
		},
		"identity before the probe also works": {
			prior: []tea.Msg{tea.TerminalVersionMsg{Name: "ghostty 1.3.1"}, graphicsReply(graphics.ProbeID, "OK")},
			event: uv.PrimaryDeviceAttributesEvent{62}, want: graphics.Supported, wantTrans: true,
		},
		"partial kitty implementation stays text": {
			prior: []tea.Msg{graphicsReply(graphics.ProbeID, "OK"), tea.TerminalVersionMsg{Name: "iTerm2 3.6.9"}},
			event: uv.PrimaryDeviceAttributesEvent{62}, want: graphics.Unsupported,
		},
		"no identity stays text": {
			prior: []tea.Msg{graphicsReply(graphics.ProbeID, "OK")},
			event: uv.PrimaryDeviceAttributesEvent{62}, want: graphics.Unsupported,
		},
		"probe error keeps the wordmark": {
			event: graphicsReply(graphics.ProbeID, "EINVAL:bad key"), want: graphics.Unsupported,
		},
		"another image's reply is ignored": {
			event: graphicsReply(graphics.ProbeID+7, "OK"),
		},
		"a second probe reply does not retransmit": {
			before: graphics.Supported, event: graphicsReply(graphics.ProbeID, "OK"), want: graphics.Supported,
		},
		"a rejected logo falls back to the wordmark": {
			before: graphics.Supported, event: graphicsReply(splash.ImageID, "ENOENT:no such file"), want: graphics.Unsupported,
		},
		"a rejected widget image keeps the logo": {
			before: graphics.Supported, event: graphicsReply(0xB10001, "EFBIG:too large"), want: graphics.Supported,
		},
		"a stored image keeps the image": {
			before: graphics.Supported, event: graphicsReply(splash.ImageID, "OK"), want: graphics.Supported,
		},
		// Device attributes answer after the probe would have.
		"device attributes settle an ignored probe": {
			event: uv.PrimaryDeviceAttributesEvent{62}, want: graphics.Unsupported,
		},
		"device attributes after the probe keep the image": {
			before: graphics.Supported, event: uv.PrimaryDeviceAttributesEvent{62}, want: graphics.Supported,
		},
		"unsupported is final": {
			before: graphics.Unsupported,
			prior:  []tea.Msg{graphicsReply(graphics.ProbeID, "OK"), tea.TerminalVersionMsg{Name: "rex 1"}},
			event:  uv.PrimaryDeviceAttributesEvent{62}, want: graphics.Unsupported,
		},
		"a late probe cannot revive an ignored one": {
			prior: []tea.Msg{uv.PrimaryDeviceAttributesEvent{62}, tea.TerminalVersionMsg{Name: "rex 1"}},
			event: graphicsReply(graphics.ProbeID, "OK"), want: graphics.Unsupported,
		},
		"truecolor cannot revive a rejected profile": {
			prior: []tea.Msg{tea.ColorProfileMsg{Profile: colorprofile.ANSI256}, graphicsReply(graphics.ProbeID, "OK"), tea.TerminalVersionMsg{Name: "rex 1"}},
			event: tea.ColorProfileMsg{Profile: colorprofile.TrueColor}, want: graphics.Unsupported,
		},
		// Placeholders resolve through an exact 24-bit foreground.
		"a 256-color profile rules images out": {
			before: graphics.Supported, event: tea.ColorProfileMsg{Profile: colorprofile.ANSI256}, want: graphics.Unsupported,
		},
		"truecolor keeps the image": {
			before: graphics.Supported, event: tea.ColorProfileMsg{Profile: colorprofile.TrueColor}, want: graphics.Supported,
		},
	} {
		t.Run(name, func(t *testing.T) {
			terminalEnv(t, nil)
			m := welcomeModel(t, 100, 40)
			m.mode = ModeChat
			m.terminal.graphics.Query()
			m.terminal.graphics.Support = tc.before
			for _, event := range tc.prior {
				if _, cmd := m.Update(event); cmd != nil {
					t.Fatal("transmitted before DA1 settled detection")
				}
			}

			_, cmd := m.Update(tc.event)

			if m.terminal.graphics.Support != tc.want {
				t.Errorf("graphics = %v, want %v", m.terminal.graphics, tc.want)
			}
			if got := cmd != nil; got != tc.wantTrans {
				t.Errorf("transmitted = %v, want %v", got, tc.wantTrans)
			}
		})
	}
}

// The panel is a session header: a filled transcript must not hide it.
func TestSplashPanelSurvivesTranscriptContent(t *testing.T) {
	m := welcomeModel(t, 120, 40)
	m.state.Blocks = []agent.Block{{
		ID:       agent.BlockID{Scope: agent.ScopeLocal, Key: "a", Kind: assistant.KindText},
		Kind:     assistant.KindText,
		Complete: true,
		Markdown: &assistant.MarkdownPayload{Content: "hello"},
	}}
	if !m.showSplashPanel() {
		t.Fatal("panel hidden once the transcript had content")
	}
	if m.showResume() {
		t.Fatal("resume offered with a non-empty transcript")
	}
}

// The header is one string handed to chat.List; its height must equal the two
// blocks' computed heights plus the blank row between them.
func TestHeaderHeightMatchesItsParts(t *testing.T) {
	m := welcomeModel(t, 120, 40)
	m.resume = *resumeFixture(32)
	for width := 40; width <= 200; width++ {
		m.terminal.width = width
		if !m.showSplashPanel() {
			continue
		}
		want := m.splashPanelHeight()
		if m.showResume() {
			want += 1 + resumeBlockHeight(m.resumeVisibleRows())
		}
		if got := lipgloss.Height(m.headerView()); got != want {
			t.Fatalf("width=%d: header is %d rows, want %d", width, got, want)
		}
	}
}

func TestHeaderNeverExceedsTerminalWidth(t *testing.T) {
	for name, m := range welcomeModels(t, 0, 40) {
		m.resume = *resumeFixture(32)
		for _, ready := range []bool{false, true} {
			m.terminal.graphics = supportFor(ready)
			for width := minimumChatWidth; width <= 200; width++ {
				m.terminal.width = width
				for i, line := range strings.Split(m.headerView(), "\n") {
					if got := ansi.StringWidth(line); got > width {
						t.Fatalf("%s ready=%v width=%d line %d measures %d columns", name, ready, width, i, got)
					}
				}
			}
		}
	}
}

// The header must always fit the transcript viewport, or follow-mode scrolls
// the panel off at launch. Rows degrade, then the offer drops entirely. The
// test only proves that ladder happened if both ends of it are observed.
func TestResumeRowsDegradeUntilTheHeaderFits(t *testing.T) {
	for name, notices := range map[string][]string{
		"startup": nil,
		"new":     {"Started a new conversation."},
		"wrapped": {strings.Repeat("A notice that wraps. ", 10), "Another notice."},
	} {
		t.Run(name, func(t *testing.T) {
			m := welcomeModel(t, 120, 60)
			m.resume = *resumeFixture(32)
			for _, text := range notices {
				m.postNotice(notice(chat.NoticeInfo, nil, "%s", text))
			}
			previous := resumeMaxRows + 1
			minRows, maxRows := resumeMaxRows, 0
			for height := 60; height >= 1; height-- {
				m.terminal.height = height
				m.relayout()
				rows := 0
				if m.showResume() {
					rows = m.resumeVisibleRows()
				}
				if rows > previous {
					t.Fatalf("height=%d: rows grew from %d to %d as the terminal shrank", height, previous, rows)
				}
				if rows > 0 {
					// Document includes a trailing item gap; following the tail
					// pins the last content row, without reserving that gap.
					if got := lipgloss.Height(strings.TrimRight(m.list.Document(), "\n")); got > m.frame.transcript.Dy() {
						t.Fatalf("height=%d: header and notices occupy %d rows in a %d-row viewport", height, got, m.frame.transcript.Dy())
					}
					if got := m.list.VisibleSurface().Top; got != 0 {
						t.Fatalf("height=%d: follow mode clipped %d rows off the welcome panel", height, got)
					}
				}
				minRows, maxRows = min(minRows, rows), max(maxRows, rows)
				previous = rows
			}
			if minRows != 0 || maxRows != resumeMaxRows {
				t.Fatalf("rows ranged [%d, %d] across the shrink, want [0, %d]: the degradation ladder never ran",
					minRows, maxRows, resumeMaxRows)
			}
		})
	}
}

// An unanswered or failed fetch leaves no conversations, and the offer must
// then contribute nothing.
func TestResumeHiddenWithoutConversations(t *testing.T) {
	m := welcomeModel(t, 120, 40)
	if m.showResume() {
		t.Fatal("resume offered before any conversations arrived")
	}
	if got, want := lipgloss.Height(m.headerView()), m.splashPanelHeight(); got != want {
		t.Fatalf("header is %d rows, want just the panel's %d", got, want)
	}
}

func TestResumeHiddenWhileComposerHasADraft(t *testing.T) {
	m := welcomeModel(t, 120, 40)
	m.resume = *resumeFixture(4)
	if !m.showResume() {
		t.Fatal("resume not offered with an empty composer")
	}
	m.editor.SetValue("draft")
	if m.showResume() {
		t.Fatal("resume still offered while the composer held text")
	}
	m.editor.SetValue("")
	if !m.showResume() {
		t.Fatal("resume did not return once the composer was cleared")
	}

	m.editor.Focus()
	m.editor.Update(tea.PasteMsg{Content: "@check"})
	_ = m.syncEntitySearch()
	m.applyEntitySearchResult(entitySearchResultMsg{
		generation: m.entitySearchTask.gen,
		query:      "check",
		response: assistant.SearchEntitiesResponse{Entities: []assistant.SearchEntity{{
			EntityID: "checkout-api", EntityType: "service", Name: "checkout-api",
		}}},
	})
	_, _ = m.handleEditorKey(tea.KeyPressMsg{Code: tea.KeyEnter})
	m.editor.SetValue("")
	if len(m.editor.Attachments()) != 1 || m.showResume() {
		t.Fatal("an attachment-only draft would resume a conversation instead of being sent")
	}
}

// The header reaches the screen only through the transcript, so the chat view
// must not paint it a second time.
func TestChatViewRendersTheHeaderOnlyThroughTheTranscript(t *testing.T) {
	m := welcomeModel(t, 120, 40)
	m.resume = *resumeFixture(4)
	m.mode = ModeChat
	m.relayout()
	if got := strings.Count(m.chatViewBase(m.list.Render()), resumeTitle); got != 1 {
		t.Fatalf("resume title appears %d times in the chat view, want 1", got)
	}
}

// Empty and failed both leave showResume false, which is also true of a model
// that never received the message, so the failed case also asserts the offer
// stayed empty.
func TestRecentConversationsResultDrivesTheOffer(t *testing.T) {
	populated := agent.ConversationListResult{Conversations: resumeFixture(4).conversations}
	for _, test := range []struct {
		name   string
		result *agent.ConversationListResult // nil leaves the read running
		stale  bool
		rows   int
	}{
		{"loading", nil, false, 1},
		{"populated", &populated, false, 4},
		{"stale", &populated, true, 1},
		{"empty", &agent.ConversationListResult{}, false, 0},
		{"failed", &agent.ConversationListResult{Err: errors.New("offline")}, false, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := welcomeModel(t, 120, 40)
			m.mode = ModeChat
			m.engine = agent.New(fake.New(), agent.Config{})
			m.resume.started = false
			t.Cleanup(m.engine.Close)
			t.Cleanup(m.Detach)
			m.syncResume()
			if test.result != nil {
				generation := m.resume.task.gen
				if test.stale {
					generation--
				}
				m.Update(recentConversationsMsg{generation: generation, result: *test.result})
			}
			if got := m.resume.rows(); got != test.rows {
				t.Fatalf("rows = %d, want %d", got, test.rows)
			}
			if got := m.showResume(); got != (test.rows > 0) {
				t.Fatalf("showResume = %v, want %v", got, test.rows > 0)
			}
			view := m.resume.view(m.terminal.styles, 120, m.resumeVisibleRows())
			if loading := strings.Contains(view, resumeLoading); loading != m.resume.loading() {
				t.Fatalf("loading row shown = %v, read running = %v:\n%s", loading, m.resume.loading(), view)
			}
		})
	}
}

// Both logo forms are the same height but not the same width, so a gate that
// reads the current form flips when the probe answers.
func TestWelcomeVisibilityUnchangedByTheProbe(t *testing.T) {
	m := welcomeModel(t, minimumChatWidth, 40)
	m.mode = ModeChat
	for width := minimumChatWidth; width <= 200; width++ {
		m.terminal.width = width

		m.terminal.graphics.Support = graphics.Unknown
		before := m.showSplashPanel()
		reserved := m.splashPanelHeight()
		m.terminal.graphics.Support = graphics.Supported
		after := m.showSplashPanel()
		if after != before {
			t.Fatalf("width=%d: visibility changed from %v to %v when the probe landed",
				width, before, after)
		}
		if got := m.splashPanelHeight(); got != reserved {
			t.Fatalf("width=%d: reserved height changed from %d to %d rows when the probe landed",
				width, reserved, got)
		}
	}
}

var (
	teaTickPC     = reflect.ValueOf(tea.Tick(0, func(time.Time) tea.Msg { return nil })).Pointer()
	cursorBlinkPC = func() uintptr {
		c := cursor.New()
		return reflect.ValueOf(c.Blink()).Pointer()
	}()
)

func isTickCmd(cmd tea.Cmd) bool {
	if cmd == nil {
		return false
	}
	pc := reflect.ValueOf(cmd).Pointer()
	return pc == teaTickPC || pc == cursorBlinkPC
}

// flattenMsgs executes cmd (and, recursively, every command a tea.BatchMsg
// bundles) and collects the resulting messages, skipping timer ticks such as
// cursor blink and animation frames. It never re-enters Update, so it is only
// safe for commands whose channels resolve without further pumping — true here
// because the fake backend answers Restore and ListConversations immediately
// with an error (it implements neither optional interface).
func flattenMsgs(t *testing.T, cmd tea.Cmd) []tea.Msg {
	t.Helper()
	if cmd == nil || isTickCmd(cmd) {
		return nil
	}
	switch msg := cmd().(type) {
	case tea.BatchMsg:
		var out []tea.Msg
		for _, c := range msg {
			out = append(out, flattenMsgs(t, c)...)
		}
		return out
	default:
		return []tea.Msg{msg}
	}
}

// The startup offer is only relevant when there is no conversation to restore.
func TestInitChatFetchesTheOfferOnlyWithoutAConversationToRestore(t *testing.T) {
	hasFetch := func(m *Model) bool {
		for _, msg := range flattenMsgs(t, m.initChat()) {
			if _, ok := msg.(recentConversationsMsg); ok {
				return true
			}
		}
		return false
	}

	empty := welcomeModel(t, 120, 40)
	empty.mode = ModeChat
	empty.engine = agent.New(fake.New(), agent.Config{})
	empty.resume.started = false
	if !hasFetch(empty) {
		t.Error("initChat did not fetch the offer for an empty start")
	}

	restoring := welcomeModel(t, 120, 40)
	restoring.mode = ModeChat
	restoring.engine = agent.New(fake.New(), agent.Config{ConversationID: "existing-conversation"})
	restoring.resume.started = false
	if hasFetch(restoring) {
		t.Error("initChat fetched the offer despite a conversation to restore")
	}
}

// At the tightest height the offer still fits, the header must be visible at
// launch: follow mode pins the view to the tail, so a header one row too tall
// scrolls the panel off before the user has typed anything.
func TestHeaderVisibleAtLaunchAtTheTightestFittingHeight(t *testing.T) {
	m := welcomeModel(t, 120, 40)
	m.mode = ModeChat
	m.resume = *resumeFixture(32)

	tightest := 0
	for height := 1; height <= 60; height++ {
		m.terminal.height = height
		if m.showResume() {
			tightest = height
			break
		}
	}
	if tightest == 0 {
		t.Fatal("the offer never fit across the swept heights")
	}

	m.terminal.height = tightest
	m.syncTranscript()
	if !m.list.Following() {
		t.Fatal("the list is not in follow mode at launch")
	}
	first := strings.TrimRight(strings.SplitN(m.headerView(), "\n", 2)[0], " ")
	if !strings.Contains(m.list.Render(), first) {
		t.Fatalf("height=%d: the panel's first row is not on screen at launch:\n%s",
			tightest, m.list.Render())
	}
}

const upgradeTitle = "Bits v1.3.0 is available. You're on v1.2.3."

// upgradeModel shows the welcome screen with both offers available, recording
// the choice the offer saves.
func upgradeModel(t *testing.T, saveErr error) (*Model, *string) {
	t.Helper()
	saved := new(string)
	save := func(choice string) func() error {
		return func() error { *saved = choice; return saveErr }
	}
	m := welcomeModel(t, 120, 40)
	m.engine = agent.New(fake.New(), agent.Config{})
	m.resume = *resumeFixture(4)
	m.upgrade = newUpgradePrompt(&update.Offer{
		Current: "v1.2.3", Latest: "v1.3.0", Postpone: save("postpone"), Skip: save("skip"),
	})
	m.relayout()
	return m, saved
}

func TestUpgradeOfferChoices(t *testing.T) {
	up, down, enter := tea.KeyPressMsg{Code: tea.KeyUp}, tea.KeyPressMsg{Code: tea.KeyDown}, tea.KeyPressMsg{Code: tea.KeyEnter}
	for _, tc := range []struct {
		name    string
		keys    []tea.KeyPressMsg
		saveErr error
		quits   bool
		saved   string
	}{
		{"update now", []tea.KeyPressMsg{up, enter}, nil, true, ""},
		{"remind me later", []tea.KeyPressMsg{down, enter}, nil, false, "postpone"},
		{"skip this version", []tea.KeyPressMsg{down, down, down, enter}, nil, false, "skip"},
		{"save failure", []tea.KeyPressMsg{down, enter}, errors.New("read-only"), false, "postpone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, saved := upgradeModel(t, tc.saveErr)
			var cmd tea.Cmd
			for _, key := range tc.keys {
				_, cmd = m.handleEditorKey(key)
			}
			m.relayout()
			quit := false
			if cmd != nil {
				_, quit = cmd().(tea.QuitMsg)
			}
			if quit != tc.quits || m.UpgradeRequested() != tc.quits || *saved != tc.saved {
				t.Fatalf("quit %v, requested %v, saved %q", quit, m.UpgradeRequested(), *saved)
			}
			if (len(m.notices) == 1) != (tc.saveErr != nil) {
				t.Fatalf("notices %+v for save error %v", m.notices, tc.saveErr)
			}
			if tc.quits {
				return
			}
			if m.showUpgrade() || !m.showResume() {
				t.Fatal("an answered offer did not give way to the resume offer")
			}
			if _, cmd := m.dispatchCommand("update", ""); cmd == nil || !m.UpgradeRequested() {
				t.Fatal("/update unavailable after the offer was answered")
			}
		})
	}
}

func TestUpgradeOfferVisibility(t *testing.T) {
	m, _ := upgradeModel(t, nil)
	header := m.headerView()
	if !m.showUpgrade() || m.showResume() || !strings.Contains(ansi.Strip(header), upgradeTitle) {
		t.Fatalf("want the update offer in place of the resume offer:\n%s", ansi.Strip(header))
	}
	if got, want := strings.Count(m.upgradeView(m.welcomePanelWidth()), "\n")+1, resumeBlockHeight(len(upgradeChoices)); got != want {
		t.Fatalf("offer height = %d, want %d", got, want)
	}
	for i, line := range strings.Split(header, "\n") {
		if w := ansi.StringWidth(line); w > m.terminal.width {
			t.Fatalf("header line %d is %d wide, terminal is %d", i, w, m.terminal.width)
		}
	}

	m.editor.SetValue("hello")
	m.relayout()
	if m.showUpgrade() || m.showResume() {
		t.Fatal("an offer is shown over a draft")
	}
	m.editor.SetValue("")
	m.relayout()
	if !m.showUpgrade() {
		t.Fatal("clearing the draft did not bring the offer back")
	}

	// Both offers must reserve notices using the same budget. Exercise the
	// boundary at which a fixed-height update offer gives way to resume rows.
	m.postNotice(notice(chat.NoticeInfo, nil, "%s", strings.Repeat("A notice that wraps. ", 10)))
	shown, hidden := false, false
	for height := 40; height >= 1; height-- {
		m.terminal.height = height
		m.relayout()
		if !m.showUpgrade() {
			hidden = true
			continue
		}
		shown = true
		if got := lipgloss.Height(strings.TrimRight(m.list.Document(), "\n")); got > m.frame.transcript.Dy() || m.list.VisibleSurface().Top != 0 {
			t.Fatalf("height=%d: update offer and notices overflow the viewport: document=%d viewport=%d", height, got, m.frame.transcript.Dy())
		}
	}
	if !shown || !hidden {
		t.Fatal("did not cross the update offer's visibility boundary")
	}
	m.terminal.height = 40

	m.upgrade = newUpgradePrompt(&update.Offer{Current: "v1.2.3"})
	m.relayout()
	if m.showUpgrade() || !m.showResume() {
		t.Fatal("offered an update without a newer release")
	}
}

// TestSplashPanelBorderMatchesTheComposer pins the splash box to the composer's
// border rather than the shared panel edge the other panels keep, in both modes.
func TestSplashPanelBorderMatchesTheComposer(t *testing.T) {
	for _, test := range []struct {
		name   string
		isDark bool
	}{
		{name: "dark", isDark: true},
		{name: "light", isDark: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			theme := styles.Default(test.isDark)
			m := newBareModel(t)
			m.applyStyles(theme)
			m.mode = ModeChat
			m.resize(100, 30)

			view := m.splashPanelView()
			composer := sgrForeground(t, theme.Input.Block.GetBorderTopForeground())
			if !strings.Contains(view, composer) {
				t.Errorf("splash border %s missing; want the composer's border", composer)
			}
			if panelEdge := sgrForeground(t, theme.Panel.Frame.GetBorderTopForeground()); strings.Contains(view, panelEdge) {
				t.Errorf("splash border still paints the shared panel edge %s", panelEdge)
			}
		})
	}
}

func TestSplashPanelCacheInvalidatesOnInputs(t *testing.T) {
	m := welcomeModel(t, 100, 30)
	first := m.splashPanelView()

	m.currentUser.Name = "Updated User"
	if got := m.splashPanelView(); got == first || !strings.Contains(ansi.Strip(got), "Updated User") {
		t.Fatal("splash cache did not invalidate on currentUser change")
	}

	beforeResize := m.splashPanelView()
	m.resize(130, 30)
	if got := m.splashPanelView(); got == beforeResize {
		t.Fatal("splash cache did not invalidate on width change")
	}

	beforeTheme := m.splashPanelView()
	m.applyStyles(styles.Default(false))
	if got := m.splashPanelView(); got == beforeTheme {
		t.Fatal("splash cache did not invalidate on style change")
	}

	beforeWorkspace := m.splashPanelView()
	m.workspaceDisplayPath = "~/other/repo"
	if got := m.splashPanelView(); got == beforeWorkspace || !strings.Contains(ansi.Strip(got), "~/other/repo") {
		t.Fatal("splash cache did not invalidate on workspace change")
	}
}

func TestWelcomeFactsShowsNamedOrgAliasOnly(t *testing.T) {
	f := fake.New()
	f.Org = "staging"
	m := welcomeModel(t, 120, 30)
	engine := agent.New(f, agent.Config{})
	t.Cleanup(engine.Close)
	m.engine = engine
	m.currentUser = assistant.CurrentUser{Name: "Alice", Organization: "Acme Staging"}
	view := ansi.Strip(m.splashPanelView())
	if !strings.Contains(view, "staging · Alice · Acme Staging") {
		t.Fatalf("named org missing from splash panel:\n%s", view)
	}

	f.Org = "default"
	defaultEngine := agent.New(f, agent.Config{})
	t.Cleanup(defaultEngine.Close)
	m.engine = defaultEngine
	view = ansi.Strip(m.splashPanelView())
	if strings.Contains(view, "default · Alice") {
		t.Fatalf("default org should not prefix splash identity:\n%s", view)
	}
}

// terminalEnv replaces the whole environment, since terminal detection reads
// many variables the host terminal sets.
func terminalEnv(t *testing.T, env map[string]string) {
	t.Helper()
	for _, kv := range os.Environ() {
		// Windows lists per-drive directories as =C:=C:\dir, with no key.
		if key, _, _ := strings.Cut(kv, "="); key != "" {
			t.Setenv(key, "")
		}
	}
	for key, value := range env {
		t.Setenv(key, value)
	}
}
