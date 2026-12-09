package cmd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/auth"
	"github.com/datadog-labs/bits-cli/internal/deeplink"
	"github.com/spf13/cobra"
)

// A link comes from outside Bits, so the chat it opens must ask before running
// tools.
func TestDeepLinkStartsInManualPermissions(t *testing.T) {
	clearStagingEnv(t)
	t.Setenv("BITS_FAKE_BACKEND", "1")
	t.Setenv(EnvOrg, "")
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
		env     string
		wantOrg string
		wantPin bool
		wantErr bool
	}{
		{env: "", wantOrg: auth.DefaultOrg},
		{env: "staging", wantOrg: "staging", wantPin: true},
		{env: "InvalidOrg", wantErr: true},
	}
	for _, tt := range tests {
		t.Setenv(EnvOrg, tt.env)
		opts, err := deepLinkOptions(deeplink.Link{Conversation: id})
		if tt.wantErr {
			if err == nil || !strings.Contains(err.Error(), EnvOrg) {
				t.Fatalf("env=%q err = %v, want %s error", tt.env, err, EnvOrg)
			}
			continue
		}
		if err != nil || opts.Org != tt.wantOrg || opts.OrgExplicit != tt.wantPin || opts.PinDefaultOrg != tt.wantPin {
			t.Fatalf("env=%q got (%q, %v, %v, %v)", tt.env, opts.Org, opts.OrgExplicit, opts.PinDefaultOrg, err)
		}
	}
}
