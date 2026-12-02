package cmd

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/auth"
	"github.com/datadog-labs/bits-cli/internal/deeplink"
	"github.com/datadog-labs/bits-cli/internal/site"
	exectool "github.com/datadog-labs/bits-cli/internal/tools/exec"
	"github.com/datadog-labs/bits-cli/internal/version"
	"github.com/datadog-labs/bits-cli/internal/workspace"
	"github.com/gofrs/flock"
)

func TestPrintLoggedOutUsesOneSuccessMessage(t *testing.T) {
	var out bytes.Buffer
	if err := printLoggedOut(&out); err != nil {
		t.Fatal(err)
	}
	if got, want := out.String(), "Logged out of Bits.\n"; got != want {
		t.Fatalf("logout output = %q, want %q", got, want)
	}
}

type stubCredentialStore struct {
	session auth.Session
	err     error
}

func (s stubCredentialStore) Load() (auth.Session, error) { return s.session, s.err }
func (stubCredentialStore) Save(auth.Session) error       { return nil }
func (stubCredentialStore) Delete() error                 { return nil }

// recordingCredentialStore counts mutations so a test can prove a failing
// startup left the stored credential untouched.
type recordingCredentialStore struct {
	session auth.Session
	err     error
	loads   int
	saves   int
	deletes int
}

func (s *recordingCredentialStore) Load() (auth.Session, error) {
	s.loads++
	return s.session, s.err
}

func (s *recordingCredentialStore) Save(session auth.Session) error {
	s.saves++
	s.session = session
	return nil
}

func (s *recordingCredentialStore) Delete() error {
	s.deletes++
	s.session = auth.Session{}
	s.err = auth.ErrNoSession
	return nil
}

func validOAuthSession() auth.Session {
	return auth.Session{
		Site:         "https://api.datadoghq.com",
		ClientID:     "oauth-client",
		AccessToken:  "oauth-access",
		RefreshToken: "oauth-refresh",
		TokenType:    "Bearer",
		Expiry:       time.Now().Add(time.Hour),
	}
}

func testWorkspace(t *testing.T) *workspace.Workspace {
	t.Helper()
	workspace, err := workspace.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = workspace.Close() })
	return workspace
}

func TestStartupExplicitAPIKeyModeDoesNotFallThroughToFakeBackend(t *testing.T) {
	clearStagingEnv(t)
	t.Setenv("BITS_FAKE_BACKEND", "1")
	t.Setenv("DD_API_KEY", "")
	t.Setenv("DD_APP_KEY", "")
	_, err := startupModelWithStore(
		context.Background(),
		ChatOptions{AuthMode: auth.ModeAPIKey, Site: "api.datadoghq.com", PermissionsMode: agent.ModeManual},
		stubCredentialStore{session: validOAuthSession()},
		localResources{workspace: testWorkspace(t), commands: exectool.NewExecService("")},
		nil,
		forbidDeepLinks(t),
	)
	if err == nil || !strings.Contains(err.Error(), "DD_API_KEY and DD_APP_KEY must both be set") {
		t.Fatalf("startup error = %v", err)
	}
}

func TestStartupMissingOAuthSelectsInteractiveLogin(t *testing.T) {
	clearStagingEnv(t)
	t.Setenv("BITS_FAKE_BACKEND", "")
	model, err := startupModelWithStore(
		context.Background(),
		ChatOptions{AuthMode: auth.ModeAuto, PermissionsMode: agent.ModeManual},
		stubCredentialStore{err: auth.ErrNoSession},
		localResources{workspace: testWorkspace(t), commands: exectool.NewExecService("")},
		nil,
		forbidDeepLinks(t),
	)
	if err != nil {
		t.Fatal(err)
	}
	updated, _ := model.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	if got := updated.View().Content; !strings.Contains(got, "Choose your Datadog site") {
		t.Fatalf("startup view did not enter login:\n%s", got)
	}
}

func TestStartupCredentialStoreFailureDoesNotSelectLogin(t *testing.T) {
	clearStagingEnv(t)
	t.Setenv("BITS_FAKE_BACKEND", "")
	storeErr := errors.New("keyring unavailable")
	_, err := startupModelWithStore(
		context.Background(),
		ChatOptions{AuthMode: auth.ModeAuto, PermissionsMode: agent.ModeManual},
		stubCredentialStore{err: storeErr},
		localResources{workspace: testWorkspace(t), commands: exectool.NewExecService("")},
		nil,
		forbidDeepLinks(t),
	)
	if !errors.Is(err, storeErr) {
		t.Fatalf("startup error = %v, want keyring failure", err)
	}
}

// A stored staging session whose environment is missing or names a different
// domain fails startup with the actionable configuration error: the site
// picker is never entered to hide it, the stored credential is not mutated,
// and no network fallback runs.
func TestStartupStagingConfigFailureDoesNotEnterLoginPicker(t *testing.T) {
	clearStagingEnv(t)
	t.Setenv("BITS_FAKE_BACKEND", "")
	workspace := testWorkspace(t)
	for name, env := range map[string]struct{ site, domain, clientID string }{
		"missing staging configuration": {site: "", domain: "", clientID: ""},
		"mismatched staging domain":     {site: "https://login.other.test", domain: "other.test", clientID: "other-client"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(site.EnvStagingSite, env.site)
			t.Setenv(site.EnvStagingDomain, env.domain)
			t.Setenv(site.EnvStagingClientID, env.clientID)
			stored := validOAuthSession()
			stored.Site = "https://api.staging.test"
			stored.ClientID = "saved-staging-client"
			store := &recordingCredentialStore{session: stored}

			model, err := startupModelWithStore(
				context.Background(),
				ChatOptions{AuthMode: auth.ModeAuto, PermissionsMode: agent.ModeManual},
				store,
				localResources{workspace: workspace, commands: exectool.NewExecService("")},
				nil,
				forbidDeepLinks(t),
			)
			if err == nil {
				t.Fatal("startup succeeded with an unusable stored staging session")
			}
			if model != nil {
				t.Fatal("startup returned a model; the login picker would hide the configuration failure")
			}
			if errors.Is(err, ErrLoginRequired) {
				t.Fatalf("startup error = %v, must not be login-required", err)
			}
			if !errors.Is(err, auth.ErrSiteConfiguration) {
				t.Fatalf("startup error = %v, want auth.ErrSiteConfiguration", err)
			}
			for _, want := range []string{site.EnvStagingSite, site.EnvStagingDomain} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("startup error = %v, want it to name %q", err, want)
				}
			}
			if store.loads != 1 || store.saves != 0 || store.deletes != 0 {
				t.Fatalf("OAuth store operations = load %d, save %d, delete %d", store.loads, store.saves, store.deletes)
			}
			if store.session != stored {
				t.Fatalf("stored session was mutated: %+v", store.session)
			}
		})
	}
}

func TestStartupStoredOAuthEntersChatWithConversation(t *testing.T) {
	clearStagingEnv(t)
	t.Setenv("BITS_FAKE_BACKEND", "")
	model, err := startupModelWithStore(
		context.Background(),
		ChatOptions{AuthMode: auth.ModeAuto, ConversationID: "conversation-1", PermissionsMode: agent.ModeManual},
		&recordingCredentialStore{session: validOAuthSession()},
		localResources{workspace: testWorkspace(t), commands: exectool.NewExecService("")},
		nil,
		forbidDeepLinks(t),
	)
	if err != nil {
		t.Fatal(err)
	}
	if got := model.ConversationID(); got != "conversation-1" {
		t.Fatalf("conversation ID = %q", got)
	}
	if got := model.View().Content; strings.Contains(got, "Choose your Datadog site") {
		t.Fatalf("stored OAuth unexpectedly entered login:\n%s", got)
	}
}

func TestPrintResumeHintOnlyForValidConversationID(t *testing.T) {
	var out bytes.Buffer
	valid := "3f0d2b1c-9a4e-4f8b-b7c2-1d2e3f4a5b6c"
	for disabled, flags := range map[bool]string{
		false: "",
		true:  " --disable-local-access",
	} {
		out.Reset()
		if err := printResumeHint(&out, ChatOptions{ConversationID: valid, DisableLocalAccess: disabled}); err != nil {
			t.Fatal(err)
		}
		if want := "Resume this conversation with: bits --conversation " + valid + flags + "\n"; out.String() != want {
			t.Fatalf("disabled=%v: hint = %q, want %q", disabled, out.String(), want)
		}
	}

	for name, id := range map[string]string{
		"escape sequence": valid[:35] + "\x1b[2J",
		"osc title":       "\x1b]0;pwned\x07" + valid,
		"empty":           "",
		"not a uuid":      "conversation-1",
	} {
		out.Reset()
		if err := printResumeHint(&out, ChatOptions{ConversationID: id}); err != nil {
			t.Fatal(err)
		}
		if out.Len() != 0 {
			t.Fatalf("%s: hint = %q, want no output", name, out.String())
		}
	}
}

// forbidDeepLinks fails the test if a chat registers deep links.
func forbidDeepLinks(t *testing.T) *deepLinks {
	t.Helper()
	return newDeepLinks(context.Background(), false, "v1.0.0", func(context.Context) error {
		t.Error("chat registered deep links")
		return nil
	})
}

func TestNewDeepLinksOnlyForStableBuilds(t *testing.T) {
	cases := []struct {
		name     string
		disabled bool
		build    string
		want     bool
	}{
		{"release", false, "v1.2.3", true},
		{"release with BITS_NO_DEEP_LINK_REGISTRATION", true, "v1.2.3", false},
		{"prerelease", false, "v1.2.3-rc.1", false},
		{"pseudo-version", false, "v0.0.0-20261201000000-0123456789ab", false},
		{"development", false, "dev-0123456", false},
		{"this test binary", false, version.Build(), false},
	}
	for _, tc := range cases {
		links := newDeepLinks(context.Background(), tc.disabled, tc.build, func(context.Context) error { return nil })
		if got := links != nil; got != tc.want {
			t.Errorf("%s: enabled = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestSentToBackend(t *testing.T) {
	cases := []struct {
		name   string
		events []agent.Event
		want   bool
	}{
		{"closed without events", nil, false},
		{"only local events", []agent.Event{{Kind: agent.EventState}, {Kind: agent.EventConversation}}, false},
		{"backend round after local echo", []agent.Event{{Kind: agent.EventState}, {Kind: agent.EventState, Round: 1}}, true},
		{"backend error", []agent.Event{{Kind: agent.EventError, Round: 1}}, true},
	}
	for _, tc := range cases {
		events := make(chan agent.Event, len(tc.events))
		for _, ev := range tc.events {
			events <- ev
		}
		close(events)
		if got := sentToBackend(events); got != tc.want {
			t.Errorf("%s: sentToBackend = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// report runs once the TUI exits and must print the outcome of a registration
// that started, cancelling one still running and waiting for it.
func TestDeepLinksReportAfterBackendRound(t *testing.T) {
	clearStagingEnv(t)
	t.Setenv("BITS_FAKE_BACKEND", "1")
	t.Setenv("DD_API_KEY", "")
	t.Setenv("DD_APP_KEY", "")
	cases := []struct {
		name     string
		register func(context.Context) error
		want     string
	}{
		{"registered", func(context.Context) error { return nil }, ""},
		{
			"failed",
			func(context.Context) error { return errors.New("xdg-mime: exit status 1") },
			"Could not register datadog-bits-cli:// links: xdg-mime: exit status 1\nSet BITS_NO_DEEP_LINK_REGISTRATION=1 to stop registering them.\n",
		},
		{
			"still running",
			func(ctx context.Context) error {
				<-ctx.Done()
				return nil // as ensure does when the chat ends
			},
			"",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			engine, err := newEngine(ctx, ChatOptions{AuthMode: auth.ModeAuto, PermissionsMode: agent.ModeManual}, nil, &observedStore{err: errors.New("must not load")})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(engine.Close)
			started := make(chan struct{})
			calls, returned := 0, false
			links := newDeepLinks(ctx, false, "v1.0.0", func(ctx context.Context) error {
				calls++
				close(started)
				defer func() { returned = true }()
				return tc.register(ctx)
			})
			// Two watches stand for the engines a login retry builds:
			// registration still runs once.
			links.watch(engine)
			links.watch(engine)
			if _, err := engine.StartTurn(ctx, agent.TurnInput{Message: `say("hi")`}); err != nil {
				t.Fatal(err)
			}
			<-started
			var out bytes.Buffer
			if err := links.report(&out); err != nil {
				t.Fatal(err)
			}
			if !returned || calls != 1 {
				t.Fatalf("report returned with register calls %d, returned %v; want 1 finished call", calls, returned)
			}
			if got := out.String(); got != tc.want {
				t.Fatalf("report = %q, want %q", got, tc.want)
			}
		})
	}
}

// A chat that never reached the backend reports at once, and no registration
// starts afterwards.
func TestDeepLinksReportWithoutRegistration(t *testing.T) {
	links := forbidDeepLinks(t)
	var out bytes.Buffer
	if err := links.report(&out); err != nil || out.Len() != 0 {
		t.Fatalf("report = %q, %v; want nothing", out.String(), err)
	}
	links.once.Do(func() { t.Fatal("registration could still start after report") })
}

func TestRememberCheckout(t *testing.T) {
	cases := []struct {
		name        string
		noDeepLinks bool
		// folder is where the chat starts, relative to base; empty means no
		// workspace.
		folder string
		// locked holds the index lock, as another chat recording would.
		locked bool
		// want are the clones of acme/widgets recorded, relative to base.
		want []string
	}{
		{name: "opted out", noDeepLinks: true, folder: "widgets"},
		{name: "no workspace"},
		{name: "clone", folder: "widgets", want: []string{"widgets"}},
		{name: "not a clone", folder: "plain"},
		// The record skips a busy lock, so it never holds up exit: this row
		// hangs, not fails, if it starts waiting.
		{name: "lock held", folder: "widgets", locked: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			config := filepath.Join(base, "config")
			t.Setenv("BITS_CONFIG_DIR", config)
			makeGitHubClone(t, filepath.Join(base, "widgets"), "git@github.com:acme/widgets.git")
			if err := os.Mkdir(filepath.Join(base, "plain"), 0o700); err != nil {
				t.Fatal(err)
			}
			if tc.locked {
				if err := os.Mkdir(config, 0o700); err != nil {
					t.Fatal(err)
				}
				lock := flock.New(filepath.Join(config, "repos.json.lock"))
				if err := lock.Lock(); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := lock.Unlock(); err != nil {
						t.Error(err)
					}
				})
			}
			var ws *workspace.Workspace
			if tc.folder != "" {
				ws, err = workspace.Open(filepath.Join(base, tc.folder))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := ws.Close(); err != nil {
						t.Error(err)
					}
				})
			}

			done := rememberCheckout(ChatOptions{NoDeepLinks: tc.noDeepLinks}, ws)
			if err := awaitRemember(done, nil); err != nil {
				t.Fatal(err)
			}
			got, err := deeplink.Clones("acme/widgets")
			if err != nil {
				t.Fatal(err)
			}
			var want []string
			for _, rel := range tc.want {
				want = append(want, filepath.Join(base, rel))
			}
			if !slices.Equal(got, want) {
				t.Fatalf("clones = %q, want %q", got, want)
			}
			if tc.want == nil {
				if _, err := os.Stat(filepath.Join(config, "repos.json")); !errors.Is(err, fs.ErrNotExist) {
					t.Fatalf("index stat = %v, want no index", err)
				}
			}
		})
	}
}

func TestAwaitRemember(t *testing.T) {
	failed := errors.New("disk full")
	expired := make(chan time.Time)
	close(expired)
	ready := func(err error) <-chan error {
		done := make(chan error, 1)
		done <- err
		return done
	}
	cases := []struct {
		name    string
		done    <-chan error
		timeout <-chan time.Time
		want    error
	}{
		// A nil timeout never fires, so these rows hang, not fail, if
		// awaitRemember stops returning on its own.
		{name: "nothing recorded", done: nil, timeout: nil, want: nil},
		{name: "recorded", done: ready(nil), timeout: nil, want: nil},
		{name: "failed", done: ready(failed), timeout: nil, want: failed},
		{name: "abandoned after the timeout", done: make(chan error), timeout: expired, want: nil},
	}
	for _, tc := range cases {
		if got := awaitRemember(tc.done, tc.timeout); !errors.Is(got, tc.want) || (got == nil) != (tc.want == nil) {
			t.Errorf("%s: awaitRemember = %v, want %v", tc.name, got, tc.want)
		}
	}
}
