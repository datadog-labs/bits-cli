package tui

import (
	"context"
	"net/url"
	"slices"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tui/chat"
)

// A plain click opens only https Datadog pages; the terminal keeps the rest.
func TestMarkdownLinkClickOpensDatadogPages(t *testing.T) {
	for _, test := range []struct {
		name, origin, content string
		want                  []string
	}{
		{"app route", "https://acme.ap1.datadoghq.com", "[tile](/dashboard/abc?tile_focus=w1#g)", []string{"https://acme.ap1.datadoghq.com/dashboard/abc?tile_focus=w1#g"}},
		{"other datadog site", "https://app.datadoghq.com", "[docs](https://docs.datadoghq.com/bits)", []string{"https://docs.datadoghq.com/bits"}},
		{"staging origin", "https://dd.datad0g.com", "[home](https://dd.datad0g.com/apm)", []string{"https://dd.datad0g.com/apm"}},
		{"external", "https://app.datadoghq.com", "[dashboard](https://evil.example/login)", nil},
		{"http", "https://app.datadoghq.com", "[dashboard](http://app.datadoghq.com/apm)", nil},
		{"host marker", "https://acme.ap1.datadoghq.com", "On `host:i-0a4f`.", []string{"https://acme.ap1.datadoghq.com/infrastructure/hosts?sp=" + url.QueryEscape(`[{"i":"resource-catalog-main-panel","p":{"resourceType":"host","resourceId":"na","hostname":"i-0a4f"}}]`)}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var opened []string
			m := New(agent.New(&spyBackend{t: t, webOrigin: test.origin}, agent.Config{}), Config{
				OpenURL: func(_ context.Context, u string) error { opened = append(opened, u); return nil },
			})
			defer m.Detach()
			m.mode = ModeChat
			m.state.Blocks = []agent.Block{{
				ID: agent.BlockID{Key: "answer"}, Kind: assistant.KindText, Role: assistant.RoleAssistant,
				Complete: true, Markdown: &assistant.MarkdownPayload{Content: test.content},
			}}
			m.Update(tea.WindowSizeMsg{Width: 100, Height: 40})
			m.syncTranscript()
			flattenMsgs(t, clickWidget(t, m, chat.WidgetNone))
			if !slices.Equal(opened, test.want) {
				t.Fatalf("opened %q, want %q", opened, test.want)
			}
		})
	}
}
