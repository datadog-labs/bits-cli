package tui

import (
	"context"
	"slices"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/agent/fake"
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
		{"host marker", "https://acme.ap1.datadoghq.com", "On `host:i-0a4f`.", []string{"https://acme.ap1.datadoghq.com/infrastructure?host=i-0a4f"}},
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

// The startup notice lands below any restored history, where it is on screen,
// and posts once even when chat starts again after login.
func TestStartupNoticePostsOnceAfterHistory(t *testing.T) {
	const earlier = `say("earlier reply")`
	want := chat.Notice{Level: chat.NoticeInfo, Text: "Opened /work from a link."}
	for _, tc := range []struct {
		name    string
		restore bool
	}{
		{name: "fresh chat"},
		{name: "restored chat", restore: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fake.New()
			config := agent.Config{}
			if tc.restore {
				id, err := f.PushConversation(t.Context(), "Earlier", earlier)
				if err != nil {
					t.Fatal(err)
				}
				config.ConversationID = id
			}
			m := New(agent.New(f, config), Config{StartupNotice: want})
			_, _ = m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
			_ = m.initChat()
			for m.op.run != 0 {
				_, _ = m.Update(runConversationCmd(t, waitEvent(m.events)))
			}
			if !tc.restore {
				_ = m.initChat()
			}
			if len(m.notices) != 1 || m.notices[0].Notice != want {
				t.Fatalf("notices = %+v, want only %+v", m.notices, want)
			}
			var last agent.BlockID
			if blocks := m.state.Blocks; len(blocks) > 0 {
				last = blocks[len(blocks)-1].ID
			}
			if tc.restore == (last == agent.BlockID{}) || m.notices[0].After != last {
				t.Fatalf("notice after block %+v, want after the last history block %+v", m.notices[0].After, last)
			}
		})
	}
}
