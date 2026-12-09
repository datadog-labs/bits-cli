package login

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"charm.land/bubbles/v2/cursor"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/datadog-labs/bits-cli/internal/site"
	tuistyles "github.com/datadog-labs/bits-cli/internal/tui/styles"
)

// clearStagingEnv clears inherited staging configuration for one test; empty
// values are equivalent to unset for the staging loader.
func clearStagingEnv(t *testing.T) {
	t.Helper()
	t.Setenv(site.EnvStagingSite, "")
	t.Setenv(site.EnvStagingDomain, "")
	t.Setenv(site.EnvStagingClientID, "")
}

func TestSitePickerNavigatesAndStartsSelectedSite(t *testing.T) {
	called := make(chan string, 1)
	m := newModel(func(_ context.Context, site string) error {
		called <- site
		return nil
	})

	_, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.phase != phaseWaiting {
		t.Fatalf("phase = %v, want waiting", m.phase)
	}
	runBatch(t, m, cmd)
	if got := <-called; got != "https://us3.datadoghq.com" {
		t.Fatalf("selected site = %q", got)
	}
	if !m.Completed() || m.phase != phaseComplete {
		t.Fatalf("completed = %t, phase = %v", m.Completed(), m.phase)
	}
}

func TestSitePickerWraps(t *testing.T) {
	m := newModel(func(context.Context, string) error { return nil })
	_, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyUp})
	if m.selector.Index() != customOptionIndex() {
		t.Fatalf("up from first selected %d, want custom", m.selector.Index())
	}
	_, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyDown})
	if m.selector.Index() != 0 {
		t.Fatalf("down from custom selected %d, want first", m.selector.Index())
	}
}

func TestCustomDomainValidationAndLogin(t *testing.T) {
	clearStagingEnv(t)
	called := make(chan string, 1)
	m := newModel(func(_ context.Context, site string) error {
		called <- site
		return nil
	})
	m.selector.SetIndex(customOptionIndex())
	_, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.phase != phaseCustom || !m.custom.Focused() {
		t.Fatalf("custom input phase = %v, focused = %t", m.phase, m.custom.Focused())
	}
	_, _ = m.Update(tea.KeyPressMsg{Code: 'a', Text: "a"})
	if got := m.custom.Value(); got != "a" {
		t.Fatalf("typed custom value = %q", got)
	}

	m.custom.SetValue("example.com")
	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if cmd != nil || m.loginErr == nil || m.phase != phaseCustom {
		t.Fatalf("invalid domain: cmd=%v err=%v phase=%v", cmd != nil, m.loginErr, m.phase)
	}

	m.custom.SetValue("Acme.US3.DatadogHQ.com")
	_, cmd = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	runBatch(t, m, cmd)
	if got := <-called; got != "https://acme.us3.datadoghq.com" {
		t.Fatalf("custom site = %q", got)
	}
}

func TestLoginErrorCanRetry(t *testing.T) {
	attempts := 0
	m := newModel(func(context.Context, string) error {
		attempts++
		if attempts == 1 {
			return errors.New("authorization denied")
		}
		return nil
	})

	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	runBatch(t, m, cmd)
	if m.phase != phaseError || m.loginErr == nil {
		t.Fatalf("phase = %v, error = %v", m.phase, m.loginErr)
	}
	_, cmd = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	runBatch(t, m, cmd)
	if attempts != 2 || !m.Completed() {
		t.Fatalf("attempts = %d, completed = %t", attempts, m.Completed())
	}
}

func TestCompletionSignalsOwnerWithoutQuittingProgram(t *testing.T) {
	m := newModel(func(context.Context, string) error { return nil })
	m.attempt = 1
	m.phase = phaseComplete
	m.completed = true
	_, cmd := m.Update(completionPauseMsg{attempt: 1})
	if cmd == nil {
		t.Fatal("completion returned no command")
	}
	if msg := cmd(); msg != (CompletedMsg{}) {
		t.Fatalf("completion command = %T, want CompletedMsg", msg)
	}
}

func TestControlCAfterCompletedLoginExitsWithoutReportingCancellation(t *testing.T) {
	m := newModel(func(context.Context, string) error { return nil })
	m.phase = phaseComplete
	m.completed = true
	_, cmd := m.Update(tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl})
	if cmd == nil {
		t.Fatal("control-C returned no quit command")
	}
	if m.Canceled() {
		t.Fatal("persisted successful login was reported as canceled")
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Fatalf("control-C command = %T, want tea.QuitMsg", cmd())
	}
}

func TestEscapeCancelsWaitingAttemptAndIgnoresLateResult(t *testing.T) {
	finished := make(chan struct{})
	m := newModel(func(ctx context.Context, _ string) error {
		<-ctx.Done()
		close(finished)
		return ctx.Err()
	})
	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	batch, ok := cmd().(tea.BatchMsg)
	if !ok || len(batch) == 0 {
		t.Fatalf("start command result = %T, want batch", cmd())
	}
	result := make(chan tea.Msg, 1)
	go func() { result <- batch[0]() }()

	_, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	select {
	case <-finished:
	case <-time.After(time.Second):
		t.Fatal("login context was not canceled")
	}
	msg := <-result
	_, _ = m.Update(msg)
	if m.phase != phaseSelect || m.Completed() {
		t.Fatalf("stale result changed phase=%v completed=%t", m.phase, m.Completed())
	}
}

func TestEscapeFromPickerCancelsStartup(t *testing.T) {
	m := newModel(func(context.Context, string) error { return nil })
	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEsc})
	if !m.Canceled() || cmd == nil {
		t.Fatalf("canceled = %t, cmd = %v", m.Canceled(), cmd)
	}
}

func TestBackgroundColorAppliesCompleteSharedTheme(t *testing.T) {
	m := newModel(func(context.Context, string) error { return nil })
	_, _ = m.Update(tea.BackgroundColorMsg{Color: lipgloss.Color("#FFFFFF")})
	want := tuistyles.Default(false)
	if m.theme.IsDark {
		t.Fatal("theme remained dark")
	}
	if got := m.theme.Panel.Frame.GetBorderTopForeground(); got != want.Panel.Frame.GetBorderTopForeground() {
		t.Errorf("panel border = %v, want %v", got, want.Panel.Frame.GetBorderTopForeground())
	}
	if got := m.theme.Selector.Selected.GetForeground(); got != want.Selector.Selected.GetForeground() {
		t.Errorf("selector accent = %v, want %v", got, want.Selector.Selected.GetForeground())
	}
	if got := m.custom.Styles().Cursor.Color; got != want.TextInput.Cursor.Color {
		t.Errorf("text input cursor = %v, want %v", got, want.TextInput.Cursor.Color)
	}
}

func TestViewContainsVisualHierarchyAndFits(t *testing.T) {
	m := newModel(func(context.Context, string) error { return nil })
	_, _ = m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	view := m.View().Content
	plain := ansi.Strip(view)
	for _, want := range []string{"Choose your Datadog site", "ESC x", "US1", "Enter another domain", "↑/↓ navigate"} {
		if !strings.Contains(plain, want) {
			t.Errorf("view missing %q:\n%s", want, plain)
		}
	}
	for _, domain := range []string{"app.datadoghq.com", "us3.datadoghq.com", "us5.datadoghq.com", "app.datadoghq.eu", "ap1.datadoghq.com", "ap2.datadoghq.com", "uk1.datadoghq.com"} {
		if got := strings.Count(plain, domain); got != 1 {
			t.Errorf("domain %q appears %d times, want one physical option row", domain, got)
		}
	}
	for lineNo, line := range strings.Split(view, "\n") {
		if got := ansi.StringWidth(line); got > 80 {
			t.Fatalf("view line %d width = %d, want <= 80", lineNo+1, got)
		}
	}
}

func TestBrowserStatusCanAddURLThenReportLauncherFailure(t *testing.T) {
	reported := make(chan struct{})
	release := make(chan struct{})
	m := New(context.Background(), func(_ context.Context, _ string, _ <-chan string, report func(BrowserStatus)) error {
		report(BrowserStatus{AuthorizationURL: "https://app.datadoghq.com/oauth2/v1/authorize?client_id=bits"})
		report(BrowserStatus{
			AuthorizationURL: "https://app.datadoghq.com/oauth2/v1/authorize?client_id=bits",
			OpenError:        errors.New("browser unavailable"),
		})
		close(reported)
		<-release
		return nil
	})
	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	batch := cmd().(tea.BatchMsg)
	finished := make(chan tea.Msg, 1)
	go func() { finished <- batch[0]() }()
	<-reported

	_, next := m.Update(batch[1]())
	if m.authorizationURL == "" || m.browserOpenErr != nil || next == nil {
		t.Fatalf("initial browser status URL=%q error=%v next=%v", m.authorizationURL, m.browserOpenErr, next != nil)
	}
	_, _ = m.Update(next())
	if m.browserOpenErr == nil {
		t.Fatal("follow-up browser launch error was not applied")
	}
	close(release)
	_, _ = m.Update(<-finished)
}

func TestBrowserOpenFailureShowsSignInLink(t *testing.T) {
	m := newModel(func(context.Context, string) error { return nil })
	_, _ = m.Update(tea.WindowSizeMsg{Width: 90, Height: 28})
	_, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	_, _ = m.Update(browserStatusMsg{
		attempt: m.attempt,
		status: BrowserStatus{
			AuthorizationURL: "https://app.datadoghq.com/oauth2/v1/authorize?client_id=bits",
			OpenError:        errors.New("browser unavailable"),
		},
	})
	view := m.View().Content
	plain := ansi.Strip(view)
	for _, want := range []string{"Copy the sign-in link and paste it into a browser on your computer", "Click to copy sign-in link", "If the redirect fails, copy the address from your browser", "Paste the full address, then press Enter"} {
		if !strings.Contains(plain, want) {
			t.Errorf("browser fallback view missing %q:\n%s", want, plain)
		}
	}
	if strings.Contains(plain, m.authorizationURL) || !strings.Contains(view, ansi.SetHyperlink(m.authorizationURL)) {
		t.Fatal("manual login link does not retain the authorization URL")
	}
}

func TestWaitingViewHidesURLWhenBrowserOpens(t *testing.T) {
	m := newModel(func(context.Context, string) error { return nil })
	_, _ = m.Update(tea.WindowSizeMsg{Width: 90, Height: 28})
	_, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	_, _ = m.Update(browserStatusMsg{
		attempt: m.attempt,
		status:  BrowserStatus{AuthorizationURL: "https://app.datadoghq.com/oauth2/v1/authorize?client_id=bits"},
	})
	view := m.View().Content
	if strings.Contains(ansi.Strip(view), m.authorizationURL) || !strings.Contains(ansi.Strip(view), "Open sign-in link") || !strings.Contains(view, ansi.SetHyperlink(m.authorizationURL)) {
		t.Fatalf("waiting view link or visible URL is wrong: %q", ansi.Strip(view))
	}
}

func TestCompactWaitingViewExplainsHiddenInput(t *testing.T) {
	m := newModel(func(context.Context, string) error { return nil })
	_, _ = m.Update(tea.WindowSizeMsg{Width: 24, Height: 8})
	_, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	_, _ = m.Update(browserStatusMsg{
		attempt: m.attempt,
		status:  BrowserStatus{AuthorizationURL: "https://app.datadoghq.com/authorize?state=full-state&code_challenge=" + strings.Repeat("a", 200)},
	})
	view := m.View().Content
	for _, want := range []string{"Open sign-in link", "ctrl+y copy link", "Enlarge window to paste"} {
		if !strings.Contains(ansi.Strip(view), want) {
			t.Fatalf("compact view missing %q: %q", want, ansi.Strip(view))
		}
	}
	_, copy := m.Update(tea.KeyPressMsg{Code: 'y', Mod: tea.ModCtrl})
	if copy == nil || fmt.Sprint(copy()) != m.authorizationURL {
		t.Fatal("compact view cannot copy the login URL")
	}
	_, _ = m.Update(tea.PasteMsg{Content: "hidden input"})
	_, _ = m.Update(tea.KeyPressMsg{Code: 'x', Text: "x"})
	_, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if m.callback.Value() != "" || len(m.callbackURLs) != 0 {
		t.Fatal("hidden callback field accepted input")
	}
	_, _ = m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	_, _ = m.Update(tea.PasteMsg{Content: "visible input"})
	_, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if got := <-m.callbackURLs; got != "visible input" {
		t.Fatalf("input after resize = %q", got)
	}
}

func TestSmallTerminalUsesBoundedResizePrompt(t *testing.T) {
	for _, size := range []struct{ width, height int }{{80, 16}, {36, 16}, {24, 8}, {10, 2}} {
		t.Run(fmt.Sprintf("%dx%d", size.width, size.height), func(t *testing.T) {
			m := newModel(func(context.Context, string) error { return nil })
			_, _ = m.Update(tea.WindowSizeMsg{Width: size.width, Height: size.height})
			view := m.View().Content
			lines := strings.Split(view, "\n")
			if len(lines) > size.height {
				t.Fatalf("small view height = %d, want <= %d", len(lines), size.height)
			}
			for lineNo, line := range lines {
				if got := ansi.StringWidth(line); got > size.width {
					t.Fatalf("small view line %d width = %d, want <= %d", lineNo+1, got, size.width)
				}
			}
			if size.width == 10 && !strings.Contains(ansi.Strip(view), "Resize") {
				t.Fatalf("small view = %q", ansi.Strip(view))
			}
		})
	}
}

func TestNormalizeCustomSite(t *testing.T) {
	clearStagingEnv(t)
	for _, test := range []struct {
		raw  string
		want string
	}{
		{raw: "app.datadoghq.com", want: "https://app.datadoghq.com"},
		{raw: "https://app.datadoghq.eu/", want: "https://app.datadoghq.eu"},
		{raw: "ACME.US5.DATADOGHQ.COM", want: "https://acme.us5.datadoghq.com"},
	} {
		got, err := normalizeCustomSite(test.raw)
		if err != nil || got != test.want {
			t.Errorf("normalizeCustomSite(%q) = %q, %v; want %q", test.raw, got, err, test.want)
		}
	}

	for _, raw := range []string{"", "http://app.datadoghq.com", "example.com", "app.datadoghq.com/path", "app.ddog-gov.com"} {
		if _, err := normalizeCustomSite(raw); err == nil {
			t.Errorf("normalizeCustomSite(%q) succeeded", raw)
		}
	}

	for _, raw := range []string{"api.us3.datadoghq.com", "https://api.datadoghq.eu"} {
		if _, err := normalizeCustomSite(raw); err == nil || !strings.Contains(err.Error(), "not its API endpoint") {
			t.Errorf("normalizeCustomSite(%q) error = %v; want API endpoint rejection", raw, err)
		}
	}
}

// A configured staging environment makes its exact login host an explicit
// custom-site choice; its API endpoint stays rejected like production's.
func TestNormalizeCustomSiteStagingEnvironment(t *testing.T) {
	clearStagingEnv(t)
	t.Setenv(site.EnvStagingSite, "https://login.staging.test")
	t.Setenv(site.EnvStagingDomain, "staging.test")
	t.Setenv(site.EnvStagingClientID, "staging-test-client")
	got, err := normalizeCustomSite("login.staging.test")
	if err != nil || got != "https://login.staging.test" {
		t.Fatalf("normalizeCustomSite(login.staging.test) = %q, %v", got, err)
	}
	if _, err := normalizeCustomSite("api.staging.test"); err == nil || !strings.Contains(err.Error(), "not its API endpoint") {
		t.Errorf("normalizeCustomSite(api.staging.test) error = %v; want API endpoint rejection", err)
	}
	if _, err := normalizeCustomSite("login.other.test"); err == nil {
		t.Error("normalizeCustomSite accepted an unconfigured staging host")
	}
}

func newModel(login func(context.Context, string) error) *Model {
	return New(context.Background(), func(ctx context.Context, site string, _ <-chan string, _ func(BrowserStatus)) error {
		return login(ctx, site)
	})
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

func runBatch(t *testing.T, m *Model, cmd tea.Cmd) {
	t.Helper()
	msg := cmd()
	batch, ok := msg.(tea.BatchMsg)
	if !ok {
		t.Fatalf("command result = %T, want tea.BatchMsg", msg)
	}
	for _, child := range batch {
		if child == nil || isTickCmd(child) {
			continue
		}
		msg := child()
		if _, ok := msg.(spinnerTickMsg); ok {
			continue
		}
		_, _ = m.Update(msg)
	}
}

func TestWaitingForwardsInputAndDisplaysRetryErrors(t *testing.T) {
	m := newModel(func(context.Context, string) error { return nil })
	_, _ = m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	_, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	browserErr := errors.New("browser unavailable")
	_, _ = m.Update(browserStatusMsg{attempt: m.attempt, status: BrowserStatus{
		AuthorizationURL: "https://example.com/sign-in",
		OpenError:        browserErr,
	}})
	if !strings.Contains(ansi.Strip(m.View().Content), m.callback.Placeholder) {
		t.Fatal("callback input is not visible")
	}
	// The UI forwards text; auth owns URL parsing and validation.
	_, _ = m.Update(tea.PasteMsg{Content: "first pasted value"})
	_, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if got := <-m.callbackURLs; got != "first pasted value" {
		t.Fatalf("submitted input = %q", got)
	}
	_, _ = m.Update(browserStatusMsg{attempt: m.attempt, status: BrowserStatus{InputError: errors.New("try again")}})
	if m.phase != phaseWaiting || !strings.Contains(ansi.Strip(m.View().Content), "try again") {
		t.Fatal("input error must remain visible in the current login attempt")
	}
	if m.browserOpenErr != browserErr {
		t.Fatal("input error lost browser status")
	}
	_, _ = m.Update(tea.PasteMsg{Content: "second pasted value"})
	_, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	if got := <-m.callbackURLs; got != "second pasted value" || m.callbackErr != nil {
		t.Fatalf("retry submitted %q, error = %v", got, m.callbackErr)
	}
}

func TestCallbackInputIsScopedToLoginAttempt(t *testing.T) {
	m := newModel(func(context.Context, string) error { return nil })
	_, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	previous := m.callbackURLs
	previous <- "stale callback"
	attempt := m.attempt
	_, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	_, _ = m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	select {
	case stale := <-m.callbackURLs:
		t.Fatalf("new login received a previous attempt's input: %q", stale)
	default:
	}
	_, _ = m.Update(browserStatusMsg{attempt: attempt, status: BrowserStatus{InputError: errors.New("stale error")}})
	if m.callbackErr != nil {
		t.Fatal("old login error affected new attempt")
	}
}

func TestLoginStatusDeliveryAndCancellation(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		t.Run(fmt.Sprintf("cancel=%t", cancel), func(t *testing.T) {
			full := make(chan struct{})
			m := New(context.Background(), func(_ context.Context, _ string, _ <-chan string, report func(BrowserStatus)) error {
				report(BrowserStatus{InputError: errors.New("first")})
				report(BrowserStatus{InputError: errors.New("second")})
				close(full)
				report(BrowserStatus{InputError: errors.New("third")})
				return nil
			})
			_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
			defer m.abort()
			batch := cmd().(tea.BatchMsg)
			done := make(chan tea.Msg, 1)
			go func() { done <- batch[0]() }()
			<-full
			if cancel {
				m.abort()
			} else {
				next := batch[1]
				for _, want := range []string{"first", "second", "third"} {
					msg := next().(browserStatusMsg)
					if msg.done || msg.status.InputError == nil || msg.status.InputError.Error() != want {
						t.Fatalf("lost status %q: %#v", want, msg.status)
					}
					_, next = m.Update(msg)
				}
			}
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("login remained blocked delivering status")
			}
		})
	}
}

func TestSetOrgLabelsNamedLoginOnly(t *testing.T) {
	m := newModel(func(context.Context, string) error { return nil })
	m.SetOrg("staging")
	if got := m.title(); got != "Choose your Datadog site (staging)" {
		t.Fatalf("named title = %q", got)
	}
	m.SetOrg("default")
	if got := m.title(); got != "Choose your Datadog site" {
		t.Fatalf("default title = %q", got)
	}
}
