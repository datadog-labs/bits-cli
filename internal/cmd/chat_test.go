package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/auth"
	"github.com/datadog-labs/bits-cli/internal/site"
	exectool "github.com/datadog-labs/bits-cli/internal/tools/exec"
	"github.com/datadog-labs/bits-cli/internal/tui"
	"github.com/datadog-labs/bits-cli/internal/version"
	"github.com/datadog-labs/bits-cli/internal/workspace"
)

func TestPrintLoggedOutUsesOneSuccessMessage(t *testing.T) {
	var out bytes.Buffer
	if err := printLoggedOut(&out, ""); err != nil {
		t.Fatal(err)
	}
	if got, want := out.String(), "Logged out of Bits.\n"; got != want {
		t.Fatalf("logout output = %q, want %q", got, want)
	}

	out.Reset()
	if err := printLoggedOut(&out, "staging"); err != nil {
		t.Fatal(err)
	}
	if got, want := out.String(), "Logged out of Bits (org \"staging\").\n"; got != want {
		t.Fatalf("named logout output = %q, want %q", got, want)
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
	t.Setenv("OSC7577_TOKEN", "")
	const id = "3f0d2b1c-9a4e-4f8b-b7c2-1d2e3f4a5b6c"
	model, err := startupModelWithStore(
		context.Background(),
		ChatOptions{AuthMode: auth.ModeAuto, ConversationID: id, PermissionsMode: agent.ModeManual},
		&recordingCredentialStore{session: validOAuthSession()},
		localResources{workspace: testWorkspace(t), commands: exectool.NewExecService("")},
		nil,
		forbidDeepLinks(t),
	)
	if err != nil {
		t.Fatal(err)
	}
	if got := model.(*tui.Model).ConversationID(); got != id {
		t.Fatalf("conversation ID = %q", got)
	}
	if got := model.View().ProgramResume; got != nil {
		t.Fatalf("terminal without resume support advertises a restart: %+v", got)
	}
	if got := model.View().Content; strings.Contains(got, "Choose your Datadog site") {
		t.Fatalf("stored OAuth unexpectedly entered login:\n%s", got)
	}
}

func TestStartupReportsTerminalResumeCommand(t *testing.T) {
	clearStagingEnv(t)
	t.Setenv(auth.EnvOrg, "")
	t.Setenv("BITS_FAKE_BACKEND", "")
	t.Setenv("DD_API_KEY", "test-api-key")
	t.Setenv("DD_APP_KEY", "test-app-key")
	t.Setenv("OSC7577_TOKEN", "test-resume-token")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	const id = "3f0d2b1c-9a4e-4f8b-b7c2-1d2e3f4a5b6c"
	skill := filepath.Join(t.TempDir(), "skills with spaces")
	for _, tt := range []struct {
		name string
		opts ChatOptions
		want []string
	}{
		{"new conversation", ChatOptions{}, nil},
		{"invalid conversation", ChatOptions{ConversationID: "conversation-1"}, nil},
		{"saved conversation", ChatOptions{ConversationID: id, InitialPrompt: "do not replay me"}, []string{"--org", auth.DefaultOrg, "--conversation", id}},
		{"named org", ChatOptions{ConversationID: id, Org: "staging"}, []string{"--org", "staging", "--conversation", id}},
		{"explicit default org", ChatOptions{ConversationID: id, Org: auth.DefaultOrg, OrgExplicit: true}, []string{"--org", auth.DefaultOrg, "--conversation", id}},
		{"Datadog only", ChatOptions{ConversationID: id, DisableLocalAccess: true}, []string{"--org", auth.DefaultOrg, "--conversation", id, "--disable-local-access"}},
		{"API keys", ChatOptions{ConversationID: id, AuthMode: auth.ModeAPIKey, Site: "https://api.datadoghq.eu"}, []string{"--auth", "api-key", "--site", "https://api.datadoghq.eu", "--conversation", id}},
		{"skills and fresh session settings", ChatOptions{ConversationID: id, SkillPaths: []string{skill}, PermissionsMode: agent.ModeSkipPermissions, InferenceMode: assistant.InferenceModeFast}, []string{"--skill", skill, "--org", auth.DefaultOrg, "--conversation", id}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tt.opts.AuthMode == "" {
				tt.opts.AuthMode = auth.ModeAuto
			}
			model, err := startupModelWithStore(ctx, tt.opts, &recordingCredentialStore{session: validOAuthSession()}, localResources{}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer model.Detach()
			resume := model.View().ProgramResume
			if tt.want == nil {
				if resume != nil {
					t.Fatalf("unexpected restart command: %+v", resume)
				}
				return
			}
			if want := append([]string{executable}, tt.want...); resume == nil || !slices.Equal(resume.Args, want) || resume.Dir != dir {
				t.Fatalf("restart command = %+v, want args %q in %q", resume, want, dir)
			}
		})
	}
	if runtime.GOOS != "windows" {
		t.Run("deleted working directory skips resume without failing startup", func(t *testing.T) {
			gone := filepath.Join(t.TempDir(), "gone")
			if err := os.Mkdir(gone, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Chdir(gone)
			if err := os.Remove(gone); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Getwd(); err == nil {
				t.Skip("platform still resolves a removed working directory")
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			model, err := startupModelWithStore(ctx, ChatOptions{
				AuthMode:           auth.ModeAuto,
				ConversationID:     id,
				DisableLocalAccess: true,
			}, &recordingCredentialStore{session: validOAuthSession()}, localResources{}, nil, nil)
			if err != nil {
				t.Fatalf("Datadog-only startup failed in removed working directory: %v", err)
			}
			defer model.Detach()
			if got := model.View().ProgramResume; got != nil {
				t.Fatalf("removed working directory advertised restart command: %+v", got)
			}
		})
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

func TestPrintResumeHintPreservesOrg(t *testing.T) {
	const id = "3fa85f64-5717-4562-b3fc-2c963f66afa6"
	tests := []struct {
		name   string
		envOrg string
		opts   ChatOptions
		want   string
	}{
		{
			name: "default org omitted when BITS_ORG unset",
			opts: ChatOptions{AuthMode: auth.ModeAuto, Org: auth.DefaultOrg, ConversationID: id},
			want: "Resume this conversation with: bits --conversation " + id + "\n",
		},
		{
			name:   "default org preserved when BITS_ORG set",
			envOrg: "staging",
			opts:   ChatOptions{AuthMode: auth.ModeAuto, Org: auth.DefaultOrg, ConversationID: id},
			want:   "Resume this conversation with: bits --org default --conversation " + id + "\n",
		},
		{
			name: "named org preserved",
			opts: ChatOptions{AuthMode: auth.ModeAuto, Org: "staging", ConversationID: id},
			want: "Resume this conversation with: bits --org staging --conversation " + id + "\n",
		},
		{
			name: "api-key auth and site preserved",
			opts: ChatOptions{AuthMode: auth.ModeAPIKey, Site: "https://api.datadoghq.eu", ConversationID: id},
			want: "Resume this conversation with: bits --auth api-key --site https://api.datadoghq.eu --conversation " + id + "\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(auth.EnvOrg, tt.envOrg)
			var out bytes.Buffer
			if err := printResumeHint(&out, tt.opts); err != nil {
				t.Fatal(err)
			}
			if out.String() != tt.want {
				t.Fatalf("got %q, want %q", out.String(), tt.want)
			}
		})
	}
}

func TestStartupModelExplicitMissingNamedOrgFailsFast(t *testing.T) {
	clearStagingEnv(t)
	t.Setenv("BITS_FAKE_BACKEND", "")
	t.Setenv("BITS_VIZ", "off")
	store := stubCredentialStore{err: auth.ErrNoSession}
	_, err := startupModelWithStore(context.Background(), ChatOptions{
		AuthMode:    auth.ModeAuto,
		Org:         "typo",
		OrgExplicit: true,
	}, store, localResources{}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), `no saved login named "typo"`) || !strings.Contains(err.Error(), "bits login --org typo") {
		t.Fatalf("startupModelWithStore missing explicit org err = %v", err)
	}
}

func TestRecordRepo(t *testing.T) {
	cases := []struct {
		name string
		// folder is the workspace, relative to base; empty means none, as
		// with local access disabled.
		folder string
		// want are the checkouts of github.com/acme/widgets recorded, relative to base;
		// nil means no index.
		want []string
	}{
		{name: "no workspace"},
		// The test runs elsewhere, so this also checks that the workspace's
		// folder is recorded, not the process's.
		{name: "clone", folder: "widgets", want: []string{"widgets"}},
		{name: "not a clone", folder: "plain"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			config := filepath.Join(base, "config")
			t.Setenv("BITS_CONFIG_DIR", config)
			makeClone(t, filepath.Join(base, "widgets"), "git@github.com:acme/widgets.git")
			if err := os.Mkdir(filepath.Join(base, "plain"), 0o700); err != nil {
				t.Fatal(err)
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

			// A nil timeout never fires, so this hangs, not fails, if the
			// record never ends.
			if err := awaitRecord(recordRepo(ws), nil); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(filepath.Join(config, "repos.json"))
			if tc.want == nil {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("index read = %v, want no index", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var index struct {
				Repos map[string][]struct{ Path string }
			}
			if err := json.Unmarshal(raw, &index); err != nil {
				t.Fatal(err)
			}
			var got, want []string
			for _, c := range index.Repos["github.com/acme/widgets"] {
				got = append(got, c.Path)
			}
			for _, rel := range tc.want {
				want = append(want, filepath.Join(base, rel))
			}
			if !slices.Equal(got, want) {
				t.Fatalf("checkouts = %q, want %q", got, want)
			}
		})
	}
}

func TestAwaitRecord(t *testing.T) {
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
		// awaitRecord stops returning on its own.
		{name: "nothing recorded", done: nil, timeout: nil, want: nil},
		{name: "recorded", done: ready(nil), timeout: nil, want: nil},
		{name: "failed", done: ready(failed), timeout: nil, want: failed},
		{name: "abandoned after the timeout", done: make(chan error), timeout: expired, want: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := awaitRecord(tc.done, tc.timeout); !errors.Is(got, tc.want) || (got == nil) != (tc.want == nil) {
				t.Fatalf("awaitRecord = %v, want %v", got, tc.want)
			}
		})
	}
}

// makeClone writes the files of a clone at path whose only remote
// fetches from url, and returns path. Tests build checkouts from files so
// they never run git.
func makeClone(t *testing.T, path, url string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(path, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	config := "[remote \"origin\"]\n\turl = " + url + "\n"
	if err := os.WriteFile(filepath.Join(path, ".git", "config"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
