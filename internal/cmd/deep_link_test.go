package cmd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/deeplink"
)

// A link comes from outside Bits, so the chat it opens must ask before running
// tools.
func TestDeepLinkStartsInManualPermissions(t *testing.T) {
	clearStagingEnv(t)
	t.Setenv("BITS_FAKE_BACKEND", "1")
	t.Setenv("DD_API_KEY", "")
	t.Setenv("DD_APP_KEY", "")
	const id = "0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0"
	store := &observedStore{err: errors.New("must not load")}
	opts := deepLinkOptions(deeplink.Link{Conversation: id, Prompt: "/permissions skip-permissions"})
	// The link's prompt is only a draft, never the prompt sent at startup.
	if opts.InitialPrompt != "" || opts.ExternalPrompt != "/permissions skip-permissions" {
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
