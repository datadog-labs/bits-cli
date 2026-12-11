package tui

import (
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/text"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/browser"
	"github.com/datadog-labs/bits-cli/internal/tui/chat"
)

// exportConversation copies the loaded transcript as Markdown.
func (m *Model) exportConversation() tea.Cmd {
	link := ""
	if m.engine != nil && strings.TrimSpace(m.state.ConversationID) != "" {
		if target, err := browser.ConversationURL(m.engine.WebOrigin(), m.state.ConversationID); err == nil {
			link = target
		}
	}
	text, ok := conversationMarkdown(m.state.Blocks, m.currentUser.Name, link)
	if !ok {
		return m.postNotice(notice(chat.NoticeWarn, nil, "This conversation has no messages to export."))
	}
	return tea.Batch(
		m.postNotice(notice(chat.NoticeInfo, nil, "Copied conversation to clipboard.")),
		tea.SetClipboard(text),
	)
}

// conversationMarkdown serializes user prompts, assistant answers, and chart
// placeholders, each prefixed with its speaker, dropping thinking, tools, and
// empty bodies. The user label falls back to "You".
func conversationMarkdown(blocks []agent.Block, userLabel, link string) (string, bool) {
	userLabel = strings.TrimSpace(userLabel)
	if userLabel == "" {
		userLabel = "You"
	}
	var turns []string
	for _, block := range blocks {
		if turn := exportTurn(block, userLabel); turn != "" {
			turns = append(turns, turn)
		}
	}
	if len(turns) == 0 {
		return "", false
	}
	if link != "" {
		turns = append(turns, "> _🟪 Conversation from Bits AI ([link]("+link+"))_")
	}
	return strings.Join(turns, "\n\n"), true
}

func exportTurn(block agent.Block, userLabel string) string {
	switch block.Role {
	case assistant.RoleUser:
		if block.Kind != assistant.KindText || block.Markdown == nil {
			return ""
		}
		body := strings.TrimSpace(ansi.Strip(block.Markdown.Content))
		if body == "" {
			return ""
		}
		turn := withSpeaker(userLabel, body)
		if related := relatedLinks(block.Context); related != "" {
			turn += "\n" + related
		}
		return turn
	case assistant.RoleAssistant:
		switch block.Kind {
		case assistant.KindText:
			answer, ok := block.Answer()
			if !ok {
				return ""
			}
			if body := strings.TrimSpace(ansi.Strip(answer)); body != "" {
				return withSpeaker("Bits", body)
			}
		case assistant.KindWidget:
			var title string
			if block.Widget != nil {
				title = block.Widget.Title
			}
			return withSpeaker("Bits", viewPlaceholder("Chart", title))
		case assistant.KindApp:
			if block.App != nil {
				// NOTE: a saved app exports untitled: what the TUI restores stays in
				// its widgets, not in the transcript.
				return withSpeaker("Bits", appPlaceholder(block.App.Summary()))
			}
		case assistant.KindUnknown, assistant.KindReasoning, assistant.KindToolCall, assistant.KindToolResult,
			assistant.KindDashboard, assistant.KindProgress, assistant.KindMemory, assistant.KindTurnMarker, assistant.KindStop, assistant.KindInternal:
		}
	case assistant.RoleSystem:
	}
	return ""
}

// appPlaceholder stands in for an app, which an export cannot embed.
func appPlaceholder(summary assistant.ViewSummary) string {
	if len(summary.Items) > 0 {
		lines := make([]string, len(summary.Items))
		for i, item := range summary.Items {
			lines[i] = "- " + appPlaceholder(item)
		}
		return strings.Join(lines, "\n")
	}
	label := "View"
	if summary.Chart != nil {
		label = "Chart"
	}
	return viewPlaceholder(label, summary.Title)
}

func viewPlaceholder(label, title string) string {
	if title = strings.TrimSpace(title); title != "" {
		return "_[" + label + ": " + title + "]_"
	}
	return "_[" + label + "]_"
}

func relatedLinks(entities []assistant.ContextEntity) string {
	var links []string
	for _, entity := range entities {
		if entity.URL == "" {
			continue
		}
		label := entity.Label
		if label == "" {
			label = entity.ID
		}
		links = append(links, "["+label+"]("+entity.URL+")")
	}
	if len(links) == 0 {
		return ""
	}
	return "_Related: " + strings.Join(links, ", ") + "_"
}

var exportMarkdown = goldmark.New(goldmark.WithExtensions(extension.GFM, extension.DefinitionList))

// withSpeaker prefixes a turn with its speaker on the same line, as the web UI
// does, when the body opens with a paragraph. Any other opening block (code
// fence, heading, table, list, quote, break) would stop being one behind the
// label, so the label then gets its own paragraph.
func withSpeaker(label, body string) string {
	first := exportMarkdown.Parser().Parse(text.NewReader([]byte(body))).FirstChild()
	if first != nil && first.Kind() != ast.KindParagraph {
		return "**" + label + ":**\n\n" + body
	}
	return "**" + label + ":** " + body
}
