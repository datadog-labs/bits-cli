package tui

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/agent/fake"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tui/chat"

	tea "charm.land/bubbletea/v2"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/text"
)

func exportText(role assistant.Role, content string) agent.Block {
	return agent.Block{Role: role, Kind: assistant.KindText, Complete: true, Markdown: &assistant.MarkdownPayload{Content: content}}
}

func TestConversationMarkdown(t *testing.T) {
	table := "| a | b |\n|---|---|\n| 1 | 2 |"
	code := "```go\nfmt.Println(1)\n```"
	for _, tc := range []struct {
		name   string
		blocks []agent.Block
		user   string
		link   string
		want   string
		ok     bool
	}{
		{name: "empty", ok: false},
		{name: "only empty bodies", blocks: []agent.Block{exportText(assistant.RoleUser, "  "), exportText(assistant.RoleAssistant, "")}, ok: false},
		{
			name: "a turn's error is not part of the answer",
			blocks: []agent.Block{
				exportText(assistant.RoleUser, "hi"),
				exportText(assistant.RoleAssistant, "partial"),
				{Role: assistant.RoleAssistant, Kind: assistant.KindText, Error: true, Markdown: &assistant.MarkdownPayload{Content: "Token rate limit exceeded."}},
			},
			want: "**You:** hi\n\n**Bits:** partial",
			ok:   true,
		},
		{
			name: "every message is prefixed and markdown kept",
			user: "  ",
			blocks: []agent.Block{
				exportText(assistant.RoleUser, "show **me**"),
				{Role: assistant.RoleAssistant, Kind: assistant.KindReasoning, Thinking: &assistant.ThinkingPayload{}},
				{Role: assistant.RoleAssistant, Kind: assistant.KindToolCall, Tool: &agent.ToolBlock{}},
				exportText(assistant.RoleAssistant, code),
				exportText(assistant.RoleAssistant, table),
				exportText(assistant.RoleUser, "thanks"),
				exportText(assistant.RoleAssistant, ""),
			},
			want: "**You:** show **me**\n\n**Bits:**\n\n" + code + "\n\n**Bits:**\n\n" + table + "\n\n**You:** thanks",
			ok:   true,
		},
		{
			name: "block-level bodies get the label on its own line",
			blocks: []agent.Block{
				exportText(assistant.RoleAssistant, code),
				exportText(assistant.RoleUser, "# Title\ntext"),
				exportText(assistant.RoleAssistant, table),
				exportText(assistant.RoleAssistant, "- one\n- two"),
				exportText(assistant.RoleAssistant, "#hashtag and 3.5 is not a list"),
				exportText(assistant.RoleUser, "plain *text*"),
			},
			link: "https://app.datadoghq.com/bits/chat/c1",
			want: "**Bits:**\n\n" + code +
				"\n\n**You:**\n\n# Title\ntext" +
				"\n\n**Bits:**\n\n" + table +
				"\n\n**Bits:**\n\n- one\n- two" +
				"\n\n**Bits:** #hashtag and 3.5 is not a list" +
				"\n\n**You:** plain *text*" +
				"\n\n> _🟪 Conversation from Bits AI ([link](https://app.datadoghq.com/bits/chat/c1))_",
			ok: true,
		},
		{
			name: "second-line block constructs",
			blocks: []agent.Block{
				exportText(assistant.RoleAssistant, "Title\n==="),
				exportText(assistant.RoleAssistant, "Title\ncontinued\n==="),
				exportText(assistant.RoleAssistant, "Title\n---"),
				exportText(assistant.RoleAssistant, "a | b\n--- | ---\n1 | 2"),
				exportText(assistant.RoleAssistant, "~~~\nraw ```\n~~~"),
				exportText(assistant.RoleUser, "after"),
				exportText(assistant.RoleAssistant, "one\ntwo"),
			},
			link: "https://app.datadoghq.com/bits/chat/c1",
			want: "**Bits:**\n\nTitle\n===" +
				"\n\n**Bits:**\n\nTitle\ncontinued\n===" +
				"\n\n**Bits:**\n\nTitle\n---" +
				"\n\n**Bits:**\n\na | b\n--- | ---\n1 | 2" +
				"\n\n**Bits:**\n\n~~~\nraw ```\n~~~" +
				"\n\n**You:** after" +
				"\n\n**Bits:** one\ntwo" +
				"\n\n> _🟪 Conversation from Bits AI ([link](https://app.datadoghq.com/bits/chat/c1))_",
			ok: true,
		},
		{
			name: "inline look-alikes stay on the label line",
			blocks: []agent.Block{
				exportText(assistant.RoleAssistant, "```x``` inline"),
				exportText(assistant.RoleAssistant, "**x**"),
				exportText(assistant.RoleAssistant, "-1"),
				exportText(assistant.RoleAssistant, "1234567890. x"),
			},
			want: "**Bits:** ```x``` inline\n\n**Bits:** **x**\n\n**Bits:** -1\n\n**Bits:** 1234567890. x",
			ok:   true,
		},
		{
			name: "breaks, items, and indented fences are blocks",
			blocks: []agent.Block{
				exportText(assistant.RoleAssistant, "***"),
				exportText(assistant.RoleAssistant, "* * *"),
				exportText(assistant.RoleAssistant, "1. item"),
				exportText(assistant.RoleAssistant, "````\n```\n````"),
				exportText(assistant.RoleAssistant, "x\n\n   ~~~\ncode\n   ~~~"),
			},
			link: "https://app.datadoghq.com/bits/chat/c1",
			want: "**Bits:**\n\n***\n\n**Bits:**\n\n* * *\n\n**Bits:**\n\n1. item" +
				"\n\n**Bits:**\n\n````\n```\n````\n\n**Bits:** x\n\n   ~~~\ncode\n   ~~~" +
				"\n\n> _🟪 Conversation from Bits AI ([link](https://app.datadoghq.com/bits/chat/c1))_",
			ok: true,
		},
		{
			name: "indentation before the first line is trimmed",
			blocks: []agent.Block{
				exportText(assistant.RoleAssistant, "   ~~~\ncode\n~~~"),
				exportText(assistant.RoleAssistant, "    indented code"),
			},
			want: "**Bits:**\n\n~~~\ncode\n~~~\n\n**Bits:** indented code",
			ok:   true,
		},
		{
			name:   "user label",
			user:   " Ladi ",
			blocks: []agent.Block{exportText(assistant.RoleUser, "hi")},
			want:   "**Ladi:** hi",
			ok:     true,
		},
		{
			name: "apps",
			blocks: []agent.Block{
				exportApp(`{"structuredContent":{"widget_definition":{"type":"timeseries","title":"CPU"}}}`),
				exportApp(`{"structuredContent":{"widget_definition":{"type":"timeseries","title":" "}}}`),
				exportApp(`{"_meta":{"datadog/show_ui":{"view_spec":{"view":{"name":"incident_detail"}}}}}`),
				exportApp(""), // saved, not yet restored
				{Role: assistant.RoleAssistant, Kind: assistant.KindWidget, Widget: &assistant.LegacyWidget{Title: "Earlier chart"}},
			},
			want: "**Bits:** _[Chart: CPU]_\n\n**Bits:** _[Chart]_\n\n**Bits:** _[View: Incident detail]_\n\n**Bits:** _[View]_\n\n**Bits:** _[Chart: Earlier chart]_",
			ok:   true,
		},
		{
			name: "execute_code apps",
			blocks: []agent.Block{
				exportApp(`{"_meta":{"datadog/inline-chart-collection":{"version":1,"id":"b1","entries":[{"id":"c1","payload":{"widget_definition":{"type":"timeseries","title":"avg:system.cpu.user{*}"},"from_ts":10,"to_ts":20}}]}}}`),
				exportApp(`{"_meta":{"datadog/code-exec-views":{"version":1,"id":"v1","entries":[{"id":"view-1","source_tool":"search_datadog_monitors","result":{"_meta":{"datadog/show_ui":{"view_spec":{"view":{"name":"monitor_list"}}}}}}]},"datadog/inline-chart-collection":{"version":1,"id":"b1","entries":[{"id":"c1","payload":{"widget_definition":{"type":"timeseries","title":"CPU"},"from_ts":10,"to_ts":20}}]}}}`),
				exportApp(`{"_meta":{"datadog/code-exec-details":{"version":1,"id":"d1","code":"return 1","calls":[],"outline":{"version":1,"goal":"Investigate error spike"}}}}`),
				exportApp(`{"_meta":{"datadog/code-exec-details":{"version":1,"id":"d2","code":"return 2","calls":[]}}}`),
			},
			want: "**Bits:** _[Chart: avg:system.cpu.user{*}]_" +
				"\n\n**Bits:**\n\n- _[View: Monitor list]_\n- _[Chart: CPU]_" +
				"\n\n**Bits:** _[View: Investigate error spike]_" +
				"\n\n**Bits:** _[View: Code execution]_",
			ok: true,
		},
		{
			name: "related entities and footer",
			blocks: []agent.Block{
				{
					Role: assistant.RoleUser, Kind: assistant.KindText, Complete: true,
					Markdown: &assistant.MarkdownPayload{Content: "why?"},
					Context: []assistant.ContextEntity{
						{Type: assistant.EntityDashboard, ID: "abc", Label: "Board", URL: "https://app.datadoghq.com/dashboard/abc"},
						{Type: assistant.EntityMonitor, ID: "123", URL: "https://app.datadoghq.com/monitors/123"},
						{Type: assistant.EntityService, ID: "https://not-a-url-field", Label: "no url"},
					},
				},
				{
					Role: assistant.RoleUser, Kind: assistant.KindText, Complete: true,
					Markdown: &assistant.MarkdownPayload{Content: " "},
					Context:  []assistant.ContextEntity{{ID: "x", URL: "https://example.com/x"}},
				},
			},
			link: "https://app.datadoghq.com/bits/chat/c1",
			want: "**You:** why?\n_Related: [Board](https://app.datadoghq.com/dashboard/abc), [123](https://app.datadoghq.com/monitors/123)_\n\n> _🟪 Conversation from Bits AI ([link](https://app.datadoghq.com/bits/chat/c1))_",
			ok:   true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := conversationMarkdown(tc.blocks, tc.user, tc.link)
			if ok != tc.ok || got != tc.want {
				t.Fatalf("got (%q, %v), want (%q, %v)", got, ok, tc.want, tc.ok)
			}
			if !ok {
				return
			}
			// Parse as the renderer does: every speaker label must start a
			// top-level paragraph and the footer must be the last block, so
			// no body swallowed a label, a later turn, or the footer.
			doc := goldmark.New(goldmark.WithExtensions(extension.GFM, extension.DefinitionList)).Parser().Parse(text.NewReader([]byte(got)))
			labels := 0
			for node := doc.FirstChild(); node != nil; node = node.NextSibling() {
				if strong, isStrong := node.FirstChild().(*ast.Emphasis); node.Kind() == ast.KindParagraph && isStrong && strong.Level == 2 {
					labels++
				}
			}
			if want := strings.Count(got, ":**"); labels != want {
				t.Fatalf("%d of %d speaker labels start a top-level paragraph in %q", labels, want, got)
			}
			if tc.link != "" && doc.LastChild().Kind() != ast.KindBlockquote {
				t.Fatalf("footer is not the last top-level block in %q", got)
			}
		})
	}
}

func TestExportCommand(t *testing.T) {
	m := New(agent.New(&spyBackend{t: t}, agent.Config{}))
	_, _ = m.dispatchCommand("export", "")
	if latestNotice(m).Level != chat.NoticeWarn || !strings.Contains(latestNotice(m).Text, "no messages") {
		t.Fatalf("empty notice = %+v", latestNotice(m))
	}

	m.state.Blocks = []agent.Block{exportText(assistant.RoleUser, "hi"), exportText(assistant.RoleAssistant, "hello")}
	m.op = operation{kind: opTurn, run: 1}
	_, _ = m.dispatchCommand("export", "")
	if !strings.Contains(latestNotice(m).Text, "before using /export") {
		t.Fatalf("busy notice = %+v", latestNotice(m))
	}

	m.op = operation{}
	m.currentUser.Name = "Ladi"
	if !clipboardContains(t, m, "**Ladi:** hi\n\n**Bits:** hello") {
		t.Fatal("clipboard payload mismatch")
	}
}

func clipboardContains(t *testing.T, m *Model, want string) bool {
	t.Helper()
	_, cmd := m.dispatchCommand("export", "")
	expected := tea.SetClipboard(want)()
	for _, msg := range flattenMsgs(t, cmd) {
		if msg == expected {
			return true
		}
	}
	return false
}

// A resumed conversation exports the same turns, once each and in order, as
// the live conversation that produced them.
func TestExportNewAndResumedConversationMatch(t *testing.T) {
	backend := fake.New()
	backend.Delay = 0
	live := New(agent.New(backend, agent.Config{}))
	for _, prompt := range []string{`say("alpha")`, `say("bravo")`} {
		setConversationInput(live, prompt)
		_, _ = live.submit()
		drainConversationRemote(t, live)
	}
	want, ok := conversationMarkdown(live.state.Blocks, "", "")
	if !ok || strings.Index(want, "alpha") > strings.Index(want, "bravo") {
		t.Fatalf("live export = %q", want)
	}

	resumed := New(agent.New(backend, agent.Config{}))
	_, _ = resumed.Update(runResumeCmd(t, resumed.openConversationPicker()))
	_, _ = resumed.Update(runResumeCmd(t, resumed.startConversationSwitch(live.state.ConversationID)))
	got, _ := conversationMarkdown(resumed.state.Blocks, "", "")
	if got != want || strings.Count(got, "**Bits:** alpha") != 1 {
		t.Fatalf("resumed export = %q, want %q", got, want)
	}
}

func exportApp(result string) agent.Block {
	app := &assistant.AppPayload{ResourceURI: "ui://apps/dataviz"}
	if result != "" {
		app.Result = json.RawMessage(result)
	}
	return agent.Block{Role: assistant.RoleAssistant, Kind: assistant.KindApp, App: app}
}
