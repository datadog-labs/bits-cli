package cmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/auth"
	"github.com/zalando/go-keyring"
)

func TestValidateOrgSelection(t *testing.T) {
	tests := []struct {
		name         string
		mode         auth.Mode
		envOrg       string
		flagValue    string
		flagChanged  bool
		wantOrg      string
		wantExplicit bool
		wantPin      bool
		wantErr      string
	}{
		{
			name:    "default when unset",
			mode:    auth.ModeAuto,
			wantOrg: auth.DefaultOrg,
		},
		{
			name:         "env sets org",
			mode:         auth.ModeAuto,
			envOrg:       "staging",
			wantOrg:      "staging",
			wantExplicit: true,
			wantPin:      true,
		},
		{
			name:         "flag overrides env",
			mode:         auth.ModeAuto,
			envOrg:       "staging",
			flagValue:    "prod-admin",
			flagChanged:  true,
			wantOrg:      "prod-admin",
			wantExplicit: true,
			wantPin:      true,
		},
		{
			name:         "explicit default overrides env and pins default",
			mode:         auth.ModeAuto,
			envOrg:       "staging",
			flagValue:    "default",
			flagChanged:  true,
			wantOrg:      auth.DefaultOrg,
			wantExplicit: true,
			wantPin:      true,
		},
		{
			name:        "empty explicit flag fails",
			mode:        auth.ModeAuto,
			flagValue:   "",
			flagChanged: true,
			wantErr:     "--org",
		},
		{
			name:    "whitespace env fails",
			mode:    auth.ModeAuto,
			envOrg:  "   ",
			wantErr: EnvOrg,
		},
		{
			name:        "uppercase flag fails",
			mode:        auth.ModeAuto,
			flagValue:   "Staging",
			flagChanged: true,
			wantErr:     "--org",
		},
		{
			name:        "org flag rejected with api-key mode",
			mode:        auth.ModeAPIKey,
			flagValue:   "staging",
			flagChanged: true,
			wantErr:     "--org cannot be used with --auth api-key",
		},
		{
			name:    "ambient env ignored with api-key mode",
			mode:    auth.ModeAPIKey,
			envOrg:  "staging",
			wantOrg: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(EnvOrg, tt.envOrg)
			gotOrg, gotExplicit, gotPin, err := validateOrgSelection(tt.mode, tt.flagValue, tt.flagChanged)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want substring %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if gotOrg != tt.wantOrg || gotExplicit != tt.wantExplicit || gotPin != tt.wantPin {
				t.Fatalf("got (%q, %v, %v), want (%q, %v, %v)", gotOrg, gotExplicit, gotPin, tt.wantOrg, tt.wantExplicit, tt.wantPin)
			}
		})
	}
}

func seedSavedLogin(t *testing.T, org, site, webOrigin string, expiry time.Time) {
	t.Helper()
	store, err := auth.StoreFor(org)
	if err != nil {
		t.Fatalf("StoreFor(%q): %v", org, err)
	}
	sess := auth.Session{
		LoginID:      "login-" + org,
		Site:         site,
		WebOrigin:    webOrigin,
		ClientID:     auth.ProductionClientID,
		AccessToken:  "access-" + org,
		TokenType:    "Bearer",
		RefreshToken: "refresh-" + org,
		Expiry:       expiry,
	}
	if err := store.Save(sess); err != nil {
		t.Fatalf("Save(%q): %v", org, err)
	}
}

func TestAuthStatusAndRunMissingNamedOrg(t *testing.T) {
	keyring.MockInit()
	dir := t.TempDir()
	t.Setenv("BITS_CONFIG_DIR", dir)
	t.Setenv(EnvOrg, "")
	clearStagingEnv(t)

	seedSavedLogin(t, auth.DefaultOrg, "https://api.datadoghq.com", "https://app.datadoghq.com", time.Now().Add(time.Hour))
	seedSavedLogin(t, "staging", "https://api.us3.datadoghq.com", "https://staging.us3.datadoghq.com\n\x1b[31mred\u202e", time.Now().Add(30*time.Minute))
	seedSavedLogin(t, "prod-admin", "https://api.datadoghq.com", "https://app.datadoghq.com", time.Now().Add(-time.Minute))

	// auth status via BITS_ORG notes its source and sanitizes terminal controls.
	t.Setenv(EnvOrg, "staging")
	var out, errOut bytes.Buffer
	if err := Execute(context.Background(), []string{"auth", "status"}, &out, &errOut); err != nil {
		t.Fatalf("auth status via env: %v", err)
	}
	statusText := out.String()
	for _, want := range []string{"staging (from BITS_ORG)", "https://api.us3.datadoghq.com", "https://staging.us3.datadoghq.com", "valid (expires in"} {
		if !strings.Contains(statusText, want) {
			t.Errorf("auth status missing %q:\n%s", want, statusText)
		}
	}
	if strings.Contains(statusText, "\x1b[") || strings.Contains(statusText, "\u202e") {
		t.Fatalf("auth status leaked terminal controls: %q", statusText)
	}

	// auth status for expired token reports refresh available.
	out.Reset()
	if err := Execute(context.Background(), []string{"auth", "status", "--org", "prod-admin"}, &out, &errOut); err != nil {
		t.Fatalf("auth status expired: %v", err)
	}
	if !strings.Contains(out.String(), "expired (refresh available)") {
		t.Errorf("expired status = %q", out.String())
	}

	// auth status for missing org fails fast without falling back to default.
	out.Reset()
	err := Execute(context.Background(), []string{"auth", "status", "--org", "typo"}, &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), `no saved login named "typo"`) || !strings.Contains(err.Error(), "bits login --org typo") {
		t.Fatalf("missing auth status err = %v", err)
	}

	// Missing default slot when BITS_ORG=staging is set pins --org default in hint.
	defStore, err := auth.StoreFor(auth.DefaultOrg)
	if err != nil {
		t.Fatal(err)
	}
	if err := defStore.Delete(); err != nil {
		t.Fatal(err)
	}
	err = Execute(context.Background(), []string{"auth", "status", "--org", "default"}, &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "bits login --org default") {
		t.Fatalf("missing default under BITS_ORG err = %v, want bits login --org default", err)
	}

	// Corrupt default slot pins --org default in recovery commands even with BITS_ORG unset.
	t.Setenv(EnvOrg, "")
	if err := os.WriteFile(filepath.Join(dir, "oauth-session.json"), []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	err = Execute(context.Background(), []string{"auth", "status"}, &out, &errOut)
	if !errors.Is(err, auth.ErrSessionCorrupt) || !strings.Contains(err.Error(), "bits logout --org default") || !strings.Contains(err.Error(), "bits login --org default") {
		t.Fatalf("corrupt auth status err = %v, want pinned default recovery commands", err)
	}

	// --site in OAuth mode preserves --org in the suggested login command.
	err = Execute(context.Background(), []string{"--org", "staging", "--site", "us3.datadoghq.com"}, &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "bits login --org staging --site") {
		t.Fatalf("--org staging --site err = %v, want bits login --org staging --site", err)
	}

	// bits run with missing named org fails fast and never falls back to default.
	t.Setenv("BITS_FAKE_BACKEND", "")
	err = Execute(context.Background(), []string{"run", "--org", "missing", "--prompt", "hi", "--delivery", "adeep"}, &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "bits login --org missing") {
		t.Fatalf("bits run missing org err = %v", err)
	}
	var exitErr *ExitError
	if errors.As(err, &exitErr) && exitErr.Code == ExitUsage {
		t.Fatalf("missing session should not be ExitUsage: %v", err)
	}
}

func TestFakeBackendDoesNotImplyDefaultLogin(t *testing.T) {
	t.Setenv("BITS_FAKE_BACKEND", "1")
	defBackend, err := newBackend(context.Background(), ChatOptions{AuthMode: auth.ModeAuto, Org: auth.DefaultOrg}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := defBackend.(interface {
		BackendStatus() assistant.BackendStatus
	}).BackendStatus().Org; got != "" {
		t.Fatalf("fake backend default Org = %q, want empty", got)
	}
	namedBackend, err := newBackend(context.Background(), ChatOptions{AuthMode: auth.ModeAuto, Org: "staging", OrgExplicit: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := namedBackend.(interface {
		BackendStatus() assistant.BackendStatus
	}).BackendStatus().Org; got != "staging" {
		t.Fatalf("fake backend named Org = %q, want staging", got)
	}
}

func TestAuthenticatedClientPinsDefaultOrgInRuntimeSourceHints(t *testing.T) {
	keyring.MockInit()
	t.Setenv("BITS_CONFIG_DIR", t.TempDir())
	clearStagingEnv(t)

	seedSavedLogin(t, auth.DefaultOrg, "https://api.datadoghq.com", "https://app.datadoghq.com", time.Now().Add(time.Hour))
	defStore, err := auth.StoreFor(auth.DefaultOrg)
	if err != nil {
		t.Fatal(err)
	}

	client, err := NewAuthenticatedClient(context.Background(), ClientOptions{
		Mode:          auth.ModeAuto,
		Store:         defStore,
		Org:           auth.DefaultOrg,
		PinDefaultOrg: true,
	})
	if err != nil {
		t.Fatalf("NewAuthenticatedClient: %v", err)
	}
	if err := defStore.Delete(); err != nil {
		t.Fatal(err)
	}
	if _, err := client.TokenSource.AccessToken(context.Background()); !errors.Is(err, auth.ErrReauthRequired) || !strings.Contains(err.Error(), "bits login --org default") {
		t.Fatalf("runtime AccessToken after delete = %v, want ErrReauthRequired mentioning bits login --org default", err)
	}
}

func TestFormatTokenStatus(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name    string
		session auth.Session
		want    string
	}{
		{
			name:    "valid beyond refresh window",
			session: auth.Session{AccessToken: "tok", Expiry: now.Add(30 * time.Minute)},
			want:    "valid (expires in 30m)",
		},
		{
			name:    "within refresh window without refresh token requires re-login",
			session: auth.Session{AccessToken: "tok", Expiry: now.Add(4 * time.Minute)},
			want:    "expiring soon (expires in 4m, re-login required)",
		},
		{
			name:    "within refresh window with refresh token reports refresh available",
			session: auth.Session{AccessToken: "tok", RefreshToken: "ref", Expiry: now.Add(4 * time.Minute)},
			want:    "expiring soon (expires in 4m, refresh available)",
		},
		{
			name:    "expired with refresh token",
			session: auth.Session{AccessToken: "tok", RefreshToken: "ref", Expiry: now.Add(-time.Minute)},
			want:    "expired (refresh available)",
		},
		{
			name:    "expired without refresh token",
			session: auth.Session{AccessToken: "tok", Expiry: now.Add(-time.Minute)},
			want:    "expired (re-login required)",
		},
		{
			name:    "unknown expiry with refresh token",
			session: auth.Session{AccessToken: "tok", RefreshToken: "ref"},
			want:    "unknown expiry (refresh available)",
		},
		{
			name:    "unknown expiry without refresh token requires re-login",
			session: auth.Session{AccessToken: "tok"},
			want:    "unknown expiry (re-login required)",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := formatTokenStatus(tt.session, now); got != tt.want {
				t.Fatalf("formatTokenStatus() = %q, want %q", got, tt.want)
			}
		})
	}
}
