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
	"github.com/spf13/cobra"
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
	// A link with only a draft starts a new conversation.
	for _, link := range []deeplink.Link{
		{Conversation: id, DraftPrompt: "/permissions skip-permissions"},
		{DraftPrompt: "/permissions skip-permissions"},
	} {
		store := &observedStore{err: errors.New("must not load")}
		opts, err := deepLinkOptions(link)
		if err != nil {
			t.Fatal(err)
		}
		// The link's prompt is only a draft, never the prompt sent at startup.
		if opts.InitialPrompt != "" || opts.ExternalPrompt != link.DraftPrompt {
			t.Fatalf("initial prompt = %q, external prompt = %q; want only the link's draft", opts.InitialPrompt, opts.ExternalPrompt)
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
		if got := engine.State().ConversationID; got != link.Conversation {
			t.Fatalf("conversation ID = %q, want %q", got, link.Conversation)
		}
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
	const link = "datadog-bits-cli://open?conversation=0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0"
	// The Windows handler passes the link after --.
	for _, args := range [][]string{{"deep-link", link}, {"deep-link", "--", link}} {
		_, _, err := executeForTest(t, args)
		if err == nil || !strings.Contains(err.Error(), home) {
			t.Fatalf("%q: error = %v, want it to name %q", args, err, home)
		}
		var exit *ExitError
		if errors.As(err, &exit) && exit.Code == ExitUsage {
			t.Fatalf("%q: error = %v, want a runtime failure, not a usage error", args, err)
		}
	}
}

// A link's draft must load in the composer at some width, or it would wait
// forever; one that cannot is rejected before chat starts.
func TestDeepLinkRejectsADraftTheComposerCannotHold(t *testing.T) {
	start := t.TempDir()
	t.Chdir(start)
	q := strings.Repeat("x", 600) + strings.Repeat("%0A", 499)
	_, _, err := executeForTest(t, []string{"deep-link", "datadog-bits-cli://open?q=" + q})
	if err == nil || err.Error() != "invalid prompt" {
		t.Fatalf("error = %v, want invalid prompt", err)
	}
	if dir, err := os.Getwd(); err != nil || dir != start {
		t.Fatalf("directory = %q (%v), want %q: the link must not open", dir, err, start)
	}
}

// Explorer starts the link handler, and cobra refuses to run a command
// Explorer started unless its mousetrap text is empty; other commands keep it.
func TestDeepLinkDisablesMousetrap(t *testing.T) {
	t.Setenv("HOME", filepath.Join(t.TempDir(), "missing-home"))
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	want := cobra.MousetrapHelpText
	if want == "" {
		t.Fatal("cobra's mousetrap text is empty before Execute")
	}
	// Initializers run after argument checks, just before the command does.
	var during *string
	cobra.OnInitialize(func() {
		if during != nil {
			*during = cobra.MousetrapHelpText
		}
	})
	t.Cleanup(func() { during = nil })
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"deep-link", "--", "datadog-bits-cli://open?conversation=0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0"}, ""},
		{[]string{"help"}, want},
	} {
		got := "not run"
		during = &got
		if _, _, err := executeForTest(t, tc.args); err != nil && tc.want != "" {
			t.Fatalf("%q: %v", tc.args, err)
		}
		if got != tc.want {
			t.Errorf("%q: mousetrap text while running = %q, want %q", tc.args, got, tc.want)
		}
		if cobra.MousetrapHelpText != want {
			t.Errorf("%q: mousetrap text after Execute = %q, want %q", tc.args, cobra.MousetrapHelpText, want)
		}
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

	if _, err := deepLinkOptions(deeplink.Link{OrgUUID: sameOrg, DraftPrompt: "hello"}); err == nil ||
		!strings.Contains(err.Error(), "admin, readonly") || !strings.Contains(err.Error(), "run `bits --org <name>`") {
		t.Fatalf("ambiguous draft-only error = %v, want aliases and a hint without a conversation", err)
	}
	opts, err = deepLinkOptions(deeplink.Link{OrgUUID: us3Org, DraftPrompt: "hello"})
	if err != nil || opts.Org != "staging" || opts.ConversationID != "" || opts.ExternalPrompt != "hello" {
		t.Fatalf("resolved draft-only staging = (%+v, %v)", opts, err)
	}

	if _, err := deepLinkOptions(deeplink.Link{Conversation: convID, OrgUUID: "99999999-9999-9999-9999-999999999999", Site: "datadoghq.eu"}); err == nil ||
		!strings.Contains(err.Error(), "bits login --org <name> --site app.datadoghq.eu") ||
		!strings.Contains(err.Error(), "bits --org <name> --conversation "+convID) {
		t.Fatalf("missing error = %v, want site login and manual open hints", err)
	}
	if _, err := deepLinkOptions(deeplink.Link{Conversation: convID, OrgUUID: "99999999-9999-9999-9999-999999999999", Site: "ddog-gov.com"}); err == nil ||
		!strings.Contains(err.Error(), "bits login --org <name> --site ddog-gov.com --client-id <id>") {
		t.Fatalf("gov missing error = %v, want --client-id hint", err)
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

func TestTargetedDeepLinkReauthHintIncludesMatchedSite(t *testing.T) {
	clearStagingEnv(t)
	keyring.MockInit()
	t.Setenv("BITS_CONFIG_DIR", t.TempDir())
	t.Setenv("BITS_FAKE_BACKEND", "")
	t.Setenv(auth.EnvOrg, "")
	t.Setenv(site.EnvStagingSite, "https://login.staging.test")
	t.Setenv(site.EnvStagingDomain, "staging.test")
	t.Setenv(site.EnvStagingClientID, "staging-client")

	store, err := auth.StoreFor("stg")
	if err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		name     string
		siteURL  string
		clientID string
		wantHint string
		noSite   bool
	}{
		{
			name:     "staging maps API host to login host",
			siteURL:  "https://api.staging.test",
			clientID: "staging-client",
			wantHint: "bits login --org stg --site login.staging.test",
		},
		{
			name:     "regional production includes site",
			siteURL:  "https://api.datadoghq.eu",
			clientID: auth.ProductionClientID,
			wantHint: "bits login --org stg --site app.datadoghq.eu",
		},
		{
			name:     "US1 omits site",
			siteURL:  "https://api.datadoghq.com",
			clientID: auth.ProductionClientID,
			wantHint: "bits login --org stg",
			noSite:   true,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const (
				convID  = "0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0"
				orgUUID = "11111111-2222-3333-4444-555555555555"
			)
			expired := auth.Session{
				LoginID:     "login-expired",
				Site:        tt.siteURL,
				ClientID:    tt.clientID,
				OrgUUID:     orgUUID,
				AccessToken: "expired-access",
				TokenType:   "Bearer",
				Expiry:      time.Now().Add(-time.Hour),
			}
			if err := store.WithSessionLock(context.Background(), func() error {
				return store.Save(expired)
			}); err != nil {
				t.Fatal(err)
			}
			// Omit site on the deep link to verify the hint comes from the
			// matched saved session rather than the URL.
			opts, err := deepLinkOptions(deeplink.Link{Conversation: convID, OrgUUID: orgUUID})
			if err != nil {
				t.Fatal(err)
			}
			_, err = startupModelWithStore(context.Background(), opts, store, localResources{}, nil, nil)
			if err == nil || !strings.Contains(err.Error(), tt.wantHint) {
				t.Fatalf("err = %v, want %q", err, tt.wantHint)
			}
			if !tt.noSite && strings.Contains(err.Error(), "`bits login --org stg`") {
				t.Fatalf("non-US1 reauth hint included bare login command without --site: %v", err)
			}
			if tt.noSite && strings.Contains(err.Error(), "--site") {
				t.Fatalf("US1 reauth hint unexpectedly included --site: %v", err)
			}
		})
	}
}

func TestDeepLinkPausesInTransientConsoleOnError(t *testing.T) {
	clearStagingEnv(t)
	keyring.MockInit()
	t.Setenv("BITS_CONFIG_DIR", t.TempDir())
	t.Setenv(auth.EnvOrg, "")

	origTransient := isTransientConsole
	origStdin := deepLinkStdin
	t.Cleanup(func() {
		isTransientConsole = origTransient
		deepLinkStdin = origStdin
	})

	isTransientConsole = func() bool { return true }
	deepLinkStdin = strings.NewReader("\n")

	const link = "datadog-bits-cli://open?conversation=0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0&org_uuid=99999999-9999-9999-9999-999999999999&site=datadoghq.eu"
	_, stderr, err := executeForTest(t, []string{"deep-link", link})
	if err == nil {
		t.Fatal("expected missing login error")
	}
	if !strings.Contains(stderr, "bits login --org <name> --site app.datadoghq.eu") || !strings.Contains(stderr, "Press Enter to close.") {
		t.Fatalf("transient console stderr = %q, want login hint and pause prompt", stderr)
	}

	isTransientConsole = func() bool { return false }
	_, stderr, err = executeForTest(t, []string{"deep-link", link})
	if err == nil {
		t.Fatal("expected missing login error")
	}
	if strings.Contains(stderr, "Press Enter to close.") {
		t.Fatalf("non-transient console unexpectedly printed pause prompt: %q", stderr)
	}
}
