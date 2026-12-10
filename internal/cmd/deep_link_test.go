package cmd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/auth"
	"github.com/datadog-labs/bits-cli/internal/deeplink"
	"github.com/datadog-labs/bits-cli/internal/site"
	"github.com/zalando/go-keyring"
)

// A link comes from outside Bits, so the chat it opens must ask before running
// tools.
func TestDeepLinkStartsInManualPermissions(t *testing.T) {
	clearStagingEnv(t)
	t.Setenv("BITS_FAKE_BACKEND", "1")
	t.Setenv(auth.EnvOrg, "")
	t.Setenv("DD_API_KEY", "")
	t.Setenv("DD_APP_KEY", "")
	const id = "0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0"
	store := &observedStore{err: errors.New("must not load")}
	opts, err := deepLinkOptions(deeplink.Link{Conversation: id})
	if err != nil {
		t.Fatal(err)
	}
	engine, err := newEngine(context.Background(), opts, nil, store)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(engine.Close)
	if store.loads != 0 {
		t.Fatalf("store loads = %d, want the fake backend", store.loads)
	}
	if got := engine.PermissionsMode(); got != agent.ModeManual {
		t.Fatalf("permissions mode = %q, want %q", got, agent.ModeManual)
	}
	if got := engine.State().ConversationID; got != id {
		t.Fatalf("conversation ID = %q, want %q", got, id)
	}
}

func TestDeepLinkChangesToHomeOnlyAfterValidLink(t *testing.T) {
	start := t.TempDir()
	t.Chdir(start)
	cwd := func() string {
		t.Helper()
		dir, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		return dir
	}
	before := cwd()

	if _, _, err := executeForTest(t, []string{"deep-link", "datadog-bits-cli://open?conversation=not-a-uuid"}); err == nil {
		t.Fatal("invalid link opened")
	}
	if got := cwd(); got != before {
		t.Fatalf("invalid link changed directory to %q, want %q", got, before)
	}

	home := filepath.Join(start, "missing-home")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	_, _, err := executeForTest(t, []string{"deep-link", "datadog-bits-cli://open?conversation=0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0"})
	if err == nil || !strings.Contains(err.Error(), home) {
		t.Fatalf("error = %v, want it to name %q", err, home)
	}
	var exit *ExitError
	if errors.As(err, &exit) && exit.Code == ExitUsage {
		t.Fatalf("error = %v, want a runtime failure, not a usage error", err)
	}
}

func TestDeepLinkHonorsBitsOrgEnv(t *testing.T) {
	const id = "0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0"
	tests := []struct {
		env          string
		wantOrg      string
		wantExplicit bool
		wantErr      bool
	}{
		{env: "", wantOrg: auth.DefaultOrg},
		{env: "staging", wantOrg: "staging", wantExplicit: true},
		{env: "InvalidOrg", wantErr: true},
	}
	for _, tt := range tests {
		t.Setenv(auth.EnvOrg, tt.env)
		opts, err := deepLinkOptions(deeplink.Link{Conversation: id})
		if tt.wantErr {
			if err == nil || !strings.Contains(err.Error(), auth.EnvOrg) {
				t.Fatalf("env=%q err = %v, want %s error", tt.env, err, auth.EnvOrg)
			}
			continue
		}
		if err != nil || opts.Org != tt.wantOrg || opts.OrgExplicit != tt.wantExplicit {
			t.Fatalf("env=%q got (%q, %v, %v)", tt.env, opts.Org, opts.OrgExplicit, err)
		}
	}
}

func TestDeepLinkResolvesOrgTarget(t *testing.T) {
	clearStagingEnv(t)
	keyring.MockInit()
	dir := t.TempDir()
	t.Setenv("BITS_CONFIG_DIR", dir)
	t.Setenv(auth.EnvOrg, "")

	const (
		convID  = "0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0"
		us3Org  = "11111111-2222-3333-4444-555555555555"
		sameOrg = "22222222-3333-4444-5555-666666666666"
	)
	seed := func(alias string, sess auth.Session) {
		t.Helper()
		store, err := auth.StoreFor(alias)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.WithSessionLock(context.Background(), func() error {
			return store.Save(sess)
		}); err != nil {
			t.Fatal(err)
		}
	}
	base := auth.Session{
		LoginID:     "login-1",
		ClientID:    auth.ProductionClientID,
		AccessToken: "tok",
		TokenType:   "Bearer",
		Expiry:      time.Now().Add(time.Hour),
	}
	stg := base
	stg.Site = "https://api.us3.datadoghq.com"
	stg.OrgUUID = us3Org
	seed("staging", stg)

	adm := base
	adm.Site = "https://api.datadoghq.com"
	adm.OrgUUID = sameOrg
	seed("admin", adm)
	seed("readonly", adm)

	opts, err := deepLinkOptions(deeplink.Link{Conversation: convID, OrgUUID: us3Org, Site: "us3.datadoghq.com"})
	if err != nil || opts.Org != "staging" || !opts.OrgExplicit || !opts.NoInteractiveLogin {
		t.Fatalf("resolved staging = (%+v, %v)", opts, err)
	}

	if _, err := deepLinkOptions(deeplink.Link{Conversation: convID, OrgUUID: sameOrg, Site: "datadoghq.com"}); err == nil ||
		!strings.Contains(err.Error(), "admin, readonly") || !strings.Contains(err.Error(), "--conversation "+convID) {
		t.Fatalf("ambiguous error = %v, want aliases and conversation hint", err)
	}

	if _, err := deepLinkOptions(deeplink.Link{Conversation: convID, OrgUUID: "99999999-9999-9999-9999-999999999999", Site: "datadoghq.eu"}); err == nil ||
		!strings.Contains(err.Error(), "bits login --org <name> --site datadoghq.eu") {
		t.Fatalf("missing error = %v, want site login hint", err)
	}

	// Staging callback domain uses the configured login host in recovery hints.
	t.Setenv(site.EnvStagingSite, "https://login.staging.test")
	t.Setenv(site.EnvStagingDomain, "staging.test")
	t.Setenv(site.EnvStagingClientID, "staging-client")
	_, _, err = executeForTest(t, []string{"deep-link", "datadog-bits-cli://open?conversation=" + convID + "&org_uuid=99999999-9999-9999-9999-999999999999&site=staging.test"})
	if err == nil || !strings.Contains(err.Error(), "bits login --org <name> --site login.staging.test") {
		t.Fatalf("staging missing error = %v, want login.staging.test hint", err)
	}
	var exit *ExitError
	if errors.As(err, &exit) && exit.Code == ExitUsage {
		t.Fatalf("missing login returned ExitUsage: %v", err)
	}
}
