package cmd

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/x/ansi"
	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/auth"
	"github.com/datadog-labs/bits-cli/internal/site"
	exectool "github.com/datadog-labs/bits-cli/internal/tools/exec"
	"github.com/datadog-labs/bits-cli/internal/workspace"
)

type observedStore struct {
	loads   int
	saves   int
	deletes int
	session auth.Session
	err     error
	saveErr error
}

func (s *observedStore) Load() (auth.Session, error) {
	s.loads++
	return s.session, s.err
}

func (s *observedStore) Save(session auth.Session) error {
	s.saves++
	if s.saveErr != nil {
		return s.saveErr
	}
	s.session = session
	s.err = nil
	return nil
}

func (s *observedStore) Delete() error {
	s.deletes++
	s.session = auth.Session{}
	s.err = auth.ErrNoSession
	return nil
}

func validSession() auth.Session {
	return auth.Session{
		Site:         "https://api.datadoghq.com",
		ClientID:     "oauth-client",
		AccessToken:  "oauth-access",
		RefreshToken: "oauth-refresh",
		TokenType:    "Bearer",
		Expiry:       time.Now().Add(time.Hour),
	}
}

func TestNewAuthenticatedClientAPIKeyBypassesOAuthStore(t *testing.T) {
	clearStagingEnv(t)
	for _, store := range []*observedStore{
		{session: validSession()},
		{err: errors.New("keyring unavailable")},
	} {
		client, err := NewAuthenticatedClient(context.Background(), ClientOptions{
			Mode: auth.ModeAPIKey, Store: store, APIKey: "api-key", AppKey: "app-key", APISite: "api.datadoghq.eu",
		})
		if err != nil {
			t.Fatal(err)
		}
		if store.loads != 0 || store.saves != 0 || store.deletes != 0 {
			t.Fatalf("OAuth store operations = load %d, save %d, delete %d", store.loads, store.saves, store.deletes)
		}
		if client.TokenSource != nil || client.APIKey != "api-key" || client.AppKey != "app-key" || client.BaseURL != "https://api.datadoghq.eu" {
			t.Fatalf("API-key client = %#v", client)
		}
	}
}

func TestConfiguredClientToolsReadsExecExclusionList(t *testing.T) {
	ws, err := workspace.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.Close() }()
	t.Setenv(ansi.ProgramResumeTokenEnv, "pane-resume-secret")
	t.Setenv("BITS_EXEC_TEST_VISIBLE", "visible")
	command := `printf '%s|%s' "$OSC7577_TOKEN" "$BITS_EXEC_TEST_VISIBLE"`
	if runtime.GOOS == "windows" {
		command = `[Console]::Out.Write("$env:OSC7577_TOKEN|$env:BITS_EXEC_TEST_VISIBLE")`
	}
	for _, exclude := range []string{"", "PRIVATE_TOKEN, SESSION_KEY"} {
		t.Setenv(EnvExecExcludeEnv, exclude)
		svc, err := newExecService(ws)
		if err != nil {
			t.Fatalf("exclusion list %q: %v", exclude, err)
		}
		outcome := svc.Start(context.Background(), exectool.ExecRequest{Command: command, CWD: ws.Path()}, 5*time.Second)
		svc.Close()
		if outcome.Status != exectool.ExecSucceeded || outcome.Output.Stdout != "|visible" {
			t.Fatalf("exclusion list %q: outcome = %+v, want stdout %q", exclude, outcome, "|visible")
		}
	}
	for _, raw := range []string{"PRIVATE_TOKEN,", "PRIVATE_TOKEN=secret", "1INVALID"} {
		t.Setenv(EnvExecExcludeEnv, raw)
		if _, err := newExecService(ws); err == nil || !strings.Contains(err.Error(), EnvExecExcludeEnv) {
			t.Fatalf("invalid exclusion list %q: %v", raw, err)
		}
	}
}

func TestNewAuthenticatedClientRequiresResponseHeader(t *testing.T) {
	t.Setenv(EnvRequiredResponseHeader, "X-Request-Accepted=expected-value")
	opts := ClientOptions{Mode: auth.ModeAPIKey, APIKey: "api-key", AppKey: "app-key", APISite: "api.datadoghq.com"}
	client, err := NewAuthenticatedClient(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if client.RequiredStreamHeaderName != "X-Request-Accepted" || client.RequiredStreamHeaderValue != "expected-value" {
		t.Fatalf("required response header = %q=%q", client.RequiredStreamHeaderName, client.RequiredStreamHeaderValue)
	}
	t.Setenv(EnvRequiredResponseHeader, "X-Request-Accepted=")
	if _, err := NewAuthenticatedClient(context.Background(), opts); err == nil {
		t.Fatal("empty required response header value was accepted")
	}
	t.Setenv(EnvRequiredResponseHeader, "X-One=1,X-Two=2")
	if _, err := NewAuthenticatedClient(context.Background(), opts); err == nil {
		t.Fatal("multiple required response headers were accepted")
	}
	t.Setenv(EnvRequiredResponseHeader, "Content-Type=text/event-stream")
	client, err = NewAuthenticatedClient(context.Background(), opts)
	if err != nil || client.RequiredStreamHeaderName != "Content-Type" {
		t.Fatalf("managed response header requirement: client = %+v, error = %v", client, err)
	}
}

func TestRequiredResponseHeaderValidatedBeforeAuthentication(t *testing.T) {
	t.Setenv(EnvRequiredResponseHeader, "bad name=value")
	store := &observedStore{session: validSession()}
	_, err := NewAuthenticatedClient(context.Background(), ClientOptions{Mode: auth.ModeAuto, Store: store})
	if err == nil || !strings.Contains(err.Error(), EnvRequiredResponseHeader) {
		t.Fatalf("configuration error = %v, want %s validation", err, EnvRequiredResponseHeader)
	}
	if store.loads != 0 || store.saves != 0 {
		t.Fatalf("invalid configuration touched OAuth store: load %d, save %d", store.loads, store.saves)
	}
}

func TestSkillValidatedBeforeAuthentication(t *testing.T) {
	clearStagingEnv(t)
	t.Setenv("BITS_FAKE_BACKEND", "")
	ws, err := workspace.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := ws.Close(); err != nil {
			t.Error(err)
		}
	})
	// A signed-out user learns about the bad flag, not that they must sign in.
	store := &observedStore{err: auth.ErrNoSession}
	_, err = newEngine(context.Background(), ChatOptions{AuthMode: auth.ModeAuto, SkillPaths: []string{filepath.Join(t.TempDir(), "missing")}}, ws, store)
	if err == nil || !strings.Contains(err.Error(), "--skill") || store.loads != 0 {
		t.Fatalf("error = %v after %d store loads, want the --skill error first", err, store.loads)
	}
}

func TestNewAuthenticatedClientAPIKeyRequiresSecretsAndTrustedSite(t *testing.T) {
	clearStagingEnv(t)
	for _, test := range []struct {
		name    string
		apiKey  string
		appKey  string
		site    string
		wantErr string
	}{
		{name: "missing keys", site: "api.datadoghq.com", wantErr: "DD_API_KEY and DD_APP_KEY must both be set"},
		{name: "partial keys", apiKey: "api-key", site: "api.datadoghq.com", wantErr: "DD_API_KEY and DD_APP_KEY must both be set"},
		{name: "missing site", apiKey: "api-key", appKey: "app-key", wantErr: "requires a Datadog site"},
		{name: "external site", apiKey: "api-key", appKey: "app-key", site: "https://example.com", wantErr: "Datadog-owned hostname"},
		{name: "login site", apiKey: "api-key", appKey: "app-key", site: "app.datadoghq.com", wantErr: "api-prefixed hostname"},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := &observedStore{session: validSession()}
			_, err := NewAuthenticatedClient(context.Background(), ClientOptions{
				Mode: auth.ModeAPIKey, Store: store, APIKey: test.apiKey, AppKey: test.appKey, APISite: test.site,
			})
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("error = %v, want %q", err, test.wantErr)
			}
			if store.loads != 0 || store.saves != 0 || store.deletes != 0 {
				t.Fatalf("OAuth store operations = load %d, save %d, delete %d", store.loads, store.saves, store.deletes)
			}
		})
	}
}

func TestNewAuthenticatedClientAutoUsesOAuthAndIgnoresAmbientKeys(t *testing.T) {
	clearStagingEnv(t)
	store := &observedStore{session: validSession()}
	client, err := NewAuthenticatedClient(context.Background(), ClientOptions{
		Mode: auth.ModeAuto, Store: store, APIKey: "ignored-api", AppKey: "ignored-app", APISite: "api.datadoghq.eu",
	})
	if err != nil {
		t.Fatal(err)
	}
	if client.TokenSource == nil || client.APIKey != "" || client.AppKey != "" {
		t.Fatalf("client auth = token source %v, API key %q, app key %q", client.TokenSource != nil, client.APIKey, client.AppKey)
	}
	if client.BaseURL != "https://api.datadoghq.com" {
		t.Fatalf("BaseURL = %q", client.BaseURL)
	}
}

func TestNewAuthenticatedClientClassifiesOnlyReplaceableOAuthFailures(t *testing.T) {
	clearStagingEnv(t)
	for _, test := range []struct {
		name          string
		store         *observedStore
		wantCause     error
		loginRequired bool
	}{
		{name: "no session", store: &observedStore{err: auth.ErrNoSession}, wantCause: auth.ErrNoSession, loginRequired: true},
		{name: "corrupt session", store: &observedStore{err: errors.Join(auth.ErrSessionCorrupt, errors.New("truncated"))}, wantCause: auth.ErrSessionCorrupt, loginRequired: true},
		{name: "invalid decoded session", store: &observedStore{session: auth.Session{Site: "https://api.datadoghq.com"}}, wantCause: auth.ErrSessionCorrupt, loginRequired: true},
		{name: "store failure", store: &observedStore{err: errors.New("keyring unavailable")}},
		{name: "login ID not saved", store: &observedStore{session: validSession(), saveErr: errors.New("keyring unavailable")}, wantCause: auth.ErrSessionNotDurable},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := NewAuthenticatedClient(context.Background(), ClientOptions{Mode: auth.ModeAuto, Store: test.store})
			if err == nil {
				t.Fatal("NewAuthenticatedClient succeeded")
			}
			if got := errors.Is(err, ErrLoginRequired); got != test.loginRequired {
				t.Fatalf("errors.Is(ErrLoginRequired) = %v, want %v: %v", got, test.loginRequired, err)
			}
			if test.wantCause != nil && !errors.Is(err, test.wantCause) {
				t.Fatalf("error = %v, want cause %v", err, test.wantCause)
			}
			if !test.loginRequired && !strings.Contains(err.Error(), "keyring unavailable") {
				t.Fatalf("error = %v, want store failure", err)
			}
		})
	}
}

func TestNewAuthenticatedClientMarksExpiredUnrefreshableOAuthForLogin(t *testing.T) {
	clearStagingEnv(t)
	session := validSession()
	session.Expiry = time.Now().Add(-time.Hour)
	session.RefreshToken = ""
	store := &observedStore{session: session}

	_, err := NewAuthenticatedClient(context.Background(), ClientOptions{Mode: auth.ModeAuto, Store: store})
	if err == nil || !errors.Is(err, ErrLoginRequired) || !errors.Is(err, auth.ErrReauthRequired) {
		t.Fatalf("error = %v, want login-required reauthentication", err)
	}
}

func TestNewAuthenticatedClientRejectsInvalidConfiguration(t *testing.T) {
	for _, opts := range []ClientOptions{
		{Mode: auth.ModeAuto},
		{Mode: auth.Mode("future")},
	} {
		if _, err := NewAuthenticatedClient(context.Background(), opts); err == nil {
			t.Fatalf("NewAuthenticatedClient(%+v) succeeded", opts)
		}
	}
}

func TestNewEngineSelectionAndConfiguration(t *testing.T) {
	clearStagingEnv(t)
	t.Setenv("BITS_FAKE_BACKEND", "1")
	t.Setenv("DD_API_KEY", "")
	t.Setenv("DD_APP_KEY", "")
	t.Run("automatic fake bypasses OAuth", func(t *testing.T) {
		const id = "11111111-1111-4111-8111-111111111111"
		// A link opens its conversation; a script instead of an id pushes the
		// conversation it opens.
		for _, conversation := range []string{id, "https://app.datadoghq.com/bits/chat/" + id, "https://app.datadoghq.eu/ask/" + id + "/?tab=1", `say("earlier")`} {
			store := &observedStore{err: errors.New("must not load")}
			engine, err := newEngine(context.Background(), ChatOptions{
				AuthMode: auth.ModeAuto, ConversationID: conversation,
			}, nil, store)
			if err != nil {
				t.Fatal(err)
			}
			if store.loads != 0 {
				t.Fatalf("store loads = %d", store.loads)
			}
			got := engine.State().ConversationID
			if strings.Contains(conversation, id) != (got == id) || !agent.ValidConversationID(got) {
				t.Fatalf("conversation ID = %q", got)
			}
			if _, err := engine.LoadConversation(context.Background(), got); err != nil {
				t.Fatalf("load %q: %v", got, err)
			}
		}
	})

	t.Run("API key takes precedence over fake", func(t *testing.T) {
		_, err := newEngine(context.Background(), ChatOptions{
			AuthMode: auth.ModeAPIKey, Site: "api.datadoghq.com",
		}, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "DD_API_KEY and DD_APP_KEY") {
			t.Fatalf("error = %v", err)
		}
	})

	t.Run("unsupported mode cannot select fake", func(t *testing.T) {
		_, err := newEngine(context.Background(), ChatOptions{AuthMode: auth.Mode("future")}, nil, nil)
		if err == nil || !strings.Contains(err.Error(), "unsupported authentication mode") {
			t.Fatalf("error = %v", err)
		}
	})
}

// API-key authentication for a configured staging environment targets the
// canonical API host even when the caller names the login origin; production
// login hosts stay rejected.
func TestNewAuthenticatedClientAPIKeyCanonicalizesStagingLoginOrigin(t *testing.T) {
	clearStagingEnv(t)
	t.Setenv(site.EnvStagingSite, "https://login.staging.test")
	t.Setenv(site.EnvStagingDomain, "staging.test")
	for _, apiSite := range []string{"https://login.staging.test", "https://api.staging.test"} {
		client, err := NewAuthenticatedClient(context.Background(), ClientOptions{
			Mode: auth.ModeAPIKey, APIKey: "api-key", AppKey: "app-key", APISite: apiSite,
		})
		if err != nil {
			t.Fatal(err)
		}
		if client.BaseURL != "https://api.staging.test" {
			t.Errorf("API-key client for %q targets %q, want the canonical API host", apiSite, client.BaseURL)
		}
	}
	if _, err := NewAuthenticatedClient(context.Background(), ClientOptions{
		Mode: auth.ModeAPIKey, APIKey: "api-key", AppKey: "app-key", APISite: "app.datadoghq.com",
	}); err == nil {
		t.Error("production login host accepted as an API-key site")
	}
}

// A stored staging session without staging configuration fails closed: the
// error is the actionable configuration failure itself, not a login-required
// or corrupt-session state, and no store mutation or network fallback
// happens. Callers therefore surface it instead of opening a login picker.
func TestNewAuthenticatedClientMissingStagingConfigFailsClosed(t *testing.T) {
	clearStagingEnv(t)
	session := validSession()
	session.Site = "https://api.staging.test"
	session.ClientID = "saved-staging-client"
	store := &observedStore{session: session}

	_, err := NewAuthenticatedClient(context.Background(), ClientOptions{Mode: auth.ModeAuto, Store: store})
	if err == nil {
		t.Fatal("NewAuthenticatedClient succeeded without staging configuration")
	}
	if !errors.Is(err, auth.ErrSiteConfiguration) {
		t.Fatalf("error = %v, want ErrSiteConfiguration", err)
	}
	if errors.Is(err, ErrLoginRequired) || errors.Is(err, auth.ErrSessionCorrupt) {
		t.Fatalf("error = %v, must not be login-required or corrupt-session so callers do not suppress it into a login picker", err)
	}
	for _, want := range []string{site.EnvStagingSite, site.EnvStagingDomain, "bits login"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v, want it to name %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "logout") {
		t.Errorf("error advises deleting the stored credential: %v", err)
	}
	if store.loads != 1 || store.saves != 0 || store.deletes != 0 {
		t.Fatalf("OAuth store operations = load %d, save %d, delete %d", store.loads, store.saves, store.deletes)
	}
}

func TestAuthenticatedClientWebOrigin(t *testing.T) {
	clearStagingEnv(t)
	for _, tt := range []struct {
		name         string
		mode         auth.Mode
		origin, want string
	}{
		{"OAuth org", auth.ModeAuto, "https://demo.datadoghq.com", "https://demo.datadoghq.com"},
		{"old OAuth", auth.ModeAuto, "", "https://app.datadoghq.com"},
		{"API key", auth.ModeAPIKey, "https://demo.datadoghq.com", "https://us3.datadoghq.com"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			session := validSession()
			session.WebOrigin = tt.origin
			client, err := NewAuthenticatedClient(context.Background(), ClientOptions{
				Mode: tt.mode, Store: &observedStore{session: session}, APIKey: "api", AppKey: "app", APISite: "https://api.us3.datadoghq.com",
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := client.BackendStatus().WebOrigin; got != tt.want {
				t.Fatalf("origin = %q, want %q", got, tt.want)
			}
		})
	}
}
