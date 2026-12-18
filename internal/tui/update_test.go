package tui

import (
	"context"
	"slices"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tui/chat"
	loginui "github.com/datadog-labs/bits-cli/internal/tui/login"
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
	} {
		t.Run(test.name, func(t *testing.T) {
			var opened []string
			m := New(Config{
				Engine:  agent.New(&spyBackend{t: t, webOrigin: test.origin}, agent.Config{}),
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

// ctrl+z suspends from login and chat alike, even where the chat drops input.
func TestCtrlZSuspends(t *testing.T) {
	ctrlZ := tea.KeyPressMsg{Code: 'z', Mod: tea.ModCtrl}
	tests := []struct {
		name string
		size tea.WindowSizeMsg
		root func(*testing.T) tea.Model
	}{
		{"login", tea.WindowSizeMsg{Width: 96, Height: 40}, func(*testing.T) tea.Model {
			return NewStartup(context.Background(), nil, loginui.New(context.Background(), nil), newFakeChat)
		}},
		{"chat", tea.WindowSizeMsg{Width: 96, Height: 40}, func(t *testing.T) tea.Model { return newModelWithSpy(t) }},
		{"chat too small", tea.WindowSizeMsg{Width: 30, Height: 3}, func(t *testing.T) tea.Model { return newModelWithSpy(t) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := tt.root(t)
			root.Update(tt.size)
			_, cmd := root.Update(ctrlZ)
			if !slices.Contains(flattenMsgs(t, cmd), tea.Msg(tea.SuspendMsg{})) {
				t.Fatal("ctrl+z did not suspend")
			}
		})
	}
}
