package cmd

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/auth"
	"github.com/datadog-labs/bits-cli/internal/viz"
)

func TestFrameURL(t *testing.T) {
	for base, want := range map[string]struct {
		frame string
		hosts []string
	}{
		"https://api.datadoghq.com":            {"https://api.datadoghq.com/api/unstable/dataviz-mcp-ui", []string{"api.datadoghq.com", "app.datadoghq.com"}},
		"https://api.datadoghq.com/v1?q=1#top": {"https://api.datadoghq.com/api/unstable/dataviz-mcp-ui", []string{"api.datadoghq.com", "app.datadoghq.com"}},
		"https://api.example.org":              {},
		"http://api.datadoghq.com":             {},
		"https://user@api.datadoghq.com":       {},
	} {
		frame, hosts, ok := frameURL(base)
		if frame != want.frame || !slices.Equal(hosts, want.hosts) || ok != (want.frame != "") {
			t.Errorf("%s: %q, %q, %v; want %q, %q", base, frame, hosts, ok, want.frame, want.hosts)
		}
	}
}

func TestVizMode(t *testing.T) {
	for value, want := range map[string]viz.Mode{"": viz.Browser, "AUTO": viz.Browser, " snapshot ": viz.Snapshots, "Off": viz.Links} {
		if got, err := vizMode(value); got != want || err != nil {
			t.Errorf("%q: %v, %v; want %v", value, got, err, want)
		}
	}
	if _, err := vizMode("none"); err == nil {
		t.Error("accepted an unknown renderer")
	}
}

type stubTokenSource string

func (t stubTokenSource) AccessToken(context.Context) (string, error) { return string(t), nil }

// Widgets keep the chat engine's login, and authenticate on their own only
// without one, as with the fake backend. A site outside the catalog keeps
// snapshots but has no local frame or direct MCP.
func TestConnect(t *testing.T) {
	bound := func(base string) *assistant.Client {
		client, err := assistant.NewOAuthClient(base, stubTokenSource("tok"))
		if err != nil {
			t.Fatal(err)
		}
		return client
	}
	for name, tc := range map[string]struct {
		opts   ChatOptions
		bound  *assistant.Client
		frame  string
		legacy bool
	}{
		"bound":            {opts: ChatOptions{AuthMode: auth.ModeAuto}, bound: bound("https://api.us3.datadoghq.com"), frame: "https://api.us3.datadoghq.com/api/unstable/dataviz-mcp-ui", legacy: true},
		"outside catalog":  {opts: ChatOptions{AuthMode: auth.ModeAuto}, bound: bound("https://api.example.org")},
		"without a client": {opts: ChatOptions{AuthMode: auth.ModeAPIKey, Site: "https://api.datadoghq.eu"}, frame: "https://api.datadoghq.eu/api/unstable/dataviz-mcp-ui", legacy: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(EnvViz, "")
			t.Setenv("DD_API_KEY", "api")
			t.Setenv("DD_APP_KEY", "app")
			store := &observedStore{err: errors.New("widgets must not reload the credential store")}
			widgets, err := newChatWidgets(tc.opts, store)
			if err != nil {
				t.Fatal(err)
			}
			widgets.bind(tc.bound)
			backend, err := widgets.connect(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if tc.bound != nil && backend.API != tc.bound {
				t.Fatal("widgets did not use the engine's client")
			}
			if backend.FrameURL != tc.frame || (backend.CallLegacyTool != nil) != tc.legacy || store.loads != 0 {
				t.Fatalf("frame = %q, legacy = %v, store loads = %d", backend.FrameURL, backend.CallLegacyTool != nil, store.loads)
			}
			if again, err := widgets.connect(context.Background()); err != nil || again.API != backend.API {
				t.Fatalf("a second connect changed login: %v", err)
			}
			if err := widgets.Close(); err != nil {
				t.Fatal(err)
			}
			if tc.legacy {
				if _, err := backend.CallLegacyTool(context.Background(), "get_widget", nil); err == nil {
					t.Fatal("the direct MCP connection outlived the widgets")
				}
			}
		})
	}
}
