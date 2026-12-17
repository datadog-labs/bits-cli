package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"sync"

	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/auth"
	"github.com/datadog-labs/bits-cli/internal/datadogmcp"
	"github.com/datadog-labs/bits-cli/internal/site"
	"github.com/datadog-labs/bits-cli/internal/version"
	"github.com/datadog-labs/bits-cli/internal/viz"
)

// chatWidgets shows the transcript's Datadog views with the chat's login. It
// embeds the client the TUI drives, and closes the direct MCP connection,
// which the client's tabs call, after the client.
type chatWidgets struct {
	*viz.Client
	opts  ChatOptions
	store auth.CredentialStore

	mu     sync.Mutex
	bound  *assistant.Client  // the engine's client, so widgets keep its login
	legacy *datadogmcp.Client // opened by the first connect that can
}

const (
	// EnvViz selects the renderer: auto (the default) tries a local Chromium
	// browser, then Datadog snapshots; snapshot uses snapshots; off shows
	// links.
	EnvViz = "BITS_VIZ"
	// EnvBrowser overrides Chromium discovery with an executable path or a
	// command name on PATH.
	EnvBrowser = "BITS_BROWSER"
)

func newChatWidgets(opts ChatOptions, store auth.CredentialStore) (*chatWidgets, error) {
	mode, err := vizMode(os.Getenv(EnvViz))
	if err != nil {
		return nil, err
	}
	w := &chatWidgets{opts: opts, store: store}
	w.Client = viz.New(viz.Config{Mode: mode, Connect: w.connect, BrowserPath: os.Getenv(EnvBrowser), Version: version.Build()})
	return w, nil
}

func vizMode(value string) (viz.Mode, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "auto":
		return viz.Browser, nil
	case "snapshot":
		return viz.Snapshots, nil
	case "off":
		return viz.Links, nil
	}
	return viz.Links, fmt.Errorf("%s: unknown renderer %q; use auto, snapshot, or off", EnvViz, value)
}

// bind pins widgets to the chat engine's client, so they cannot diverge onto
// another login after startup.
func (w *chatWidgets) bind(client *assistant.Client) {
	if client == nil {
		return
	}
	w.mu.Lock()
	w.bound = client
	w.mu.Unlock()
}

// connect runs on the client's connector goroutine.
func (w *chatWidgets) connect(ctx context.Context) (viz.Backend, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	api := w.bound
	if api == nil { // the fake backend has no Assistant client: use the stored login
		var err error
		if api, err = NewAuthenticatedClient(ctx, clientOptions(w.opts, w.store)); err != nil {
			return viz.Backend{}, err
		}
		w.bound = api
	}
	backend := viz.Backend{API: api}
	// A site outside the frame catalog may still serve snapshots.
	if frame, hosts, ok := frameURL(api.BaseURL); ok {
		backend.FrameURL, backend.TrustedHosts = frame, hosts
	}
	if w.legacy == nil {
		// Without a direct MCP endpoint, legacy charts use snapshots.
		legacy, err := datadogmcp.New(api)
		if err != nil {
			slog.Debug("legacy charts use snapshots", "error", err)
		}
		w.legacy = legacy
	}
	if w.legacy != nil {
		backend.CallLegacyTool = w.legacy.CallToolJSON
	}
	return backend, nil
}

// frameURL is the dataviz app the local browser frames: only catalog hosts,
// over https, and nothing else of the base URL. It also returns the exact API
// and web hostnames, so configured staging sites work without wildcards.
func frameURL(baseURL string) (string, []string, bool) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return "", nil, false
	}
	webHost, trusted := site.WebHostForAssistantHost(u.Hostname())
	if !trusted || u.Scheme != "https" || u.User != nil {
		return "", nil, false
	}
	hosts := []string{u.Hostname()}
	if webHost != "" && webHost != u.Hostname() {
		hosts = append(hosts, webHost)
	}
	return (&url.URL{Scheme: "https", Host: u.Host, Path: "/api/unstable/dataviz-mcp-ui"}).String(), hosts, true
}

// Close stops the client, whose tabs may still call the direct MCP
// connection, then closes that connection.
func (w *chatWidgets) Close() error {
	err := w.Client.Close()
	w.mu.Lock()
	legacy := w.legacy
	w.legacy = nil
	w.mu.Unlock()
	if legacy != nil {
		err = errors.Join(err, legacy.Close())
	}
	return err
}
