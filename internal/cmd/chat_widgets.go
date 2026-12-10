package cmd

import (
	"context"
	"errors"
	"fmt"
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

// chatWidgets owns the renderer and authenticates with the chat's credentials
// on the operation worker. The renderer uses ddviz or Datadog snapshots.
type chatWidgets struct {
	mu        sync.Mutex
	opts      ChatOptions
	store     auth.CredentialStore
	bound     *assistant.Client // shared with the chat engine so widgets stay pinned to the same login
	local     bool              // ddviz runs here; otherwise Datadog renders snapshots
	client    viz.Client
	legacyMCP *datadogmcp.Client
	closed    bool
}

// EnvViz selects the widget renderer: auto (the default) prefers ddviz, which
// also opens the interactive panel; snapshot always uses Datadog snapshots;
// off shows widgets as links.
const EnvViz = "BITS_VIZ"

func newChatWidgets(opts ChatOptions, store auth.CredentialStore) (*chatWidgets, error) {
	renderer, err := vizRenderer(os.Getenv(EnvViz))
	if err != nil || renderer == "off" {
		return nil, err
	}
	return &chatWidgets{opts: opts, store: store, local: renderer == "auto" && viz.Supported()}, nil
}

// bind pins widget requests to the chat engine's authenticated Assistant
// client so widgets cannot diverge onto a different login after startup.
func (c *chatWidgets) bind(client *assistant.Client) {
	if c == nil || client == nil {
		return
	}
	c.mu.Lock()
	c.bound = client
	c.mu.Unlock()
}

func vizRenderer(value string) (string, error) {
	switch renderer := strings.ToLower(strings.TrimSpace(value)); renderer {
	case "", "auto":
		return "auto", nil
	case "snapshot", "off":
		return renderer, nil
	default:
		return "", fmt.Errorf("%s: unknown renderer %q; use auto, snapshot, or off", EnvViz, value)
	}
}

// errUnsupportedSite marks a site that serves no visualizations: a reason to
// fall back to links, not a failure to report.
var errUnsupportedSite = errors.New("site does not serve visualizations")

func (c *chatWidgets) get(ctx context.Context) (viz.Client, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil, context.Canceled
	}
	if c.client != nil {
		return c.client, nil
	}
	api := c.bound
	if api == nil {
		var err error
		api, err = NewAuthenticatedClient(ctx, clientOptions(c.opts, c.store))
		if err != nil {
			return nil, err
		}
	}
	if !c.local {
		c.client = viz.NewRemote(api)
		return c.client, nil
	}
	frame, err := frameURL(api.BaseURL)
	if err != nil {
		return nil, err
	}
	config := viz.Config{API: api, FrameURL: frame, Version: version.Build()}
	// The direct MCP connection is only used by legacy charts and opens lazily.
	// Sites without a direct MCP endpoint can still serve relayed apps.
	if legacy, err := datadogmcp.New(api); err == nil {
		c.legacyMCP = legacy
		config.CallLegacyTool = legacy.CallToolJSON
	}
	c.client = viz.New(config)
	return c.client, nil
}

// frameURL is the dataviz app ddviz frames. ddviz trusts only the hosts in
// the site catalog, over https, and nothing else of the base URL reaches it.
func frameURL(baseURL string) (string, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return "", errors.Join(errUnsupportedSite, err)
	}
	if _, trusted := site.WebHostForAssistantHost(u.Hostname()); !trusted || u.Scheme != "https" || u.User != nil {
		return "", errUnsupportedSite
	}
	return (&url.URL{Scheme: "https", Host: u.Host, Path: "/api/unstable/dataviz-mcp-ui"}).String(), nil
}

func widgetsFailure(err error) viz.Status {
	switch {
	case errors.Is(err, context.Canceled):
		return viz.Status{Phase: viz.Canceled}
	case errors.Is(err, errUnsupportedSite):
		return viz.Status{Phase: viz.Unavailable, Reason: "Visualizations are not available on this site."}
	}
	return viz.Status{Phase: viz.Failed, Reason: "Visualization access could not be initialized.", Retry: viz.RetryAllowed}
}

// Render and Open rely on viz to bound each operation once connected.
func (c *chatWidgets) Render(ctx context.Context, r viz.Request) viz.Result {
	client, err := c.get(ctx)
	if err != nil {
		return viz.Result{Status: widgetsFailure(err)}
	}
	return client.Render(ctx, r)
}

func (c *chatWidgets) Open(ctx context.Context, r viz.Request) viz.Result {
	client, err := c.get(ctx)
	if err != nil {
		return viz.Result{Status: widgetsFailure(err)}
	}
	return client.Open(ctx, r)
}

func (c *chatWidgets) Interactive() bool { return c.local }

func (c *chatWidgets) Close() error {
	c.mu.Lock()
	c.closed = true
	client, legacy := c.client, c.legacyMCP
	c.mu.Unlock()
	if client == nil {
		return nil
	}
	if legacy == nil {
		return client.Close()
	}
	// Viewers may still be making calls through the direct connection.
	return errors.Join(client.Close(), legacy.Close())
}
