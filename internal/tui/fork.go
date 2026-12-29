package tui

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tui/chat"
	"github.com/datadog-labs/bits-cli/internal/tui/components"
	"github.com/datadog-labs/bits-cli/internal/tui/escape"
	"github.com/datadog-labs/bits-cli/internal/tui/styles"
)

// forkTimeout bounds one fork operation: reading the source, then creating
// and loading the copy, or after a pick only the latter two.
const forkTimeout = 90 * time.Second

type forkPointsMsg struct {
	generation uint64
	ctx        context.Context
	sourceID   string
	points     []agent.ForkPoint
	err        error
}

type forkResultMsg struct {
	generation   uint64
	ctx          context.Context
	targetID     string
	conversation *agent.Conversation
	err          error
}

// startFork reads the saved conversation first: only history says which
// answers the server can fork at.
func (m *Model) startFork(argument string) tea.Cmd {
	if argument != "" {
		return m.postNotice(notice(chat.NoticeWarn, nil, "Usage: /fork (or /branch)"))
	}
	if m.op.busy() || m.conversationTask.running() || m.picker != nil {
		return m.postNotice(notice(chat.NoticeWarn, nil, "Wait for the current operation to finish before forking."))
	}
	sourceID := m.state.ConversationID
	if !agent.ValidConversationID(sourceID) {
		return m.postNotice(notice(chat.NoticeWarn, nil, "Start a conversation before using /fork."))
	}
	ctx, cancel := context.WithTimeout(context.Background(), forkTimeout)
	if !m.begin(opFork, cancel) {
		return nil
	}
	m.chatPhase = chat.PhaseLoading
	generation := m.op.gen
	engine := m.engine
	return func() tea.Msg {
		result := forkPointsMsg{generation: generation, ctx: ctx, sourceID: sourceID}
		readCtx, readCancel := context.WithTimeout(ctx, historyLoadTimeout)
		defer readCancel()
		conversation, err := engine.LoadConversation(readCtx, sourceID)
		if err == nil {
			result.points = conversation.ForkPoints()
		}
		result.err = err
		return result
	}
}

// applyForkPoints forks at once when there is only the latest prompt to fork
// after, and otherwise asks which one.
func (m *Model) applyForkPoints(msg forkPointsMsg) tea.Cmd {
	if !m.op.matches(opFork, msg.generation) {
		return nil
	}
	err := msg.err
	if err == nil {
		err = msg.ctx.Err()
	}
	if err == nil && m.op.interrupted() {
		err = context.Canceled
	}
	if err != nil {
		cmd := m.endOperation()
		if !errors.Is(err, context.Canceled) {
			m.postNotice(m.conversationErrorNotice("could not read the conversation to fork", err))
		}
		return cmd
	}
	choices := forkChoices(msg.points)
	if len(choices) < 2 {
		return m.forkAt(msg.ctx, msg.generation, msg.sourceID, "")
	}
	cmd := m.endOperation()
	if m.commandPrompt != nil {
		// Commands such as /turbo may open a prompt while the source loads.
		m.postNotice(notice(chat.NoticeWarn, nil, "Close the open prompt, then run /fork again."))
		return cmd
	}
	epoch := m.conversationEpoch
	openCommandPrompt(m, newForkPrompt(choices), func(messageID string) tea.Cmd {
		if epoch != m.conversationEpoch {
			return nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), forkTimeout)
		if !m.begin(opFork, cancel) {
			return nil
		}
		m.chatPhase = chat.PhaseLoading
		return m.forkAt(ctx, m.op.gen, msg.sourceID, messageID)
	})
	return cmd
}

// forkChoices lists the prompts a fork can follow, newest first. The latest
// copies the whole conversation, so it needs no answer to fork at; an earlier
// one is left out when its turn has none.
func forkChoices(points []agent.ForkPoint) []agent.ForkPoint {
	var choices []agent.ForkPoint
	for i, point := range slices.Backward(points) {
		if i == len(points)-1 {
			point.MessageID = ""
		} else if point.MessageID == "" {
			continue
		}
		choices = append(choices, point)
	}
	return choices
}

// forkPromptMinWidth leaves a prompt's row a few words.
const forkPromptMinWidth = 24

type forkPromptState uint8

const (
	forkPromptOpen forkPromptState = iota
	forkPromptPicked
	forkPromptDismissed
)

// forkPrompt asks which prompt to fork after and answers with the message id
// to fork at. Unlike a ChoicePrompt it shows one truncated row per prompt and
// scrolls, so a long conversation fits any terminal.
type forkPrompt struct {
	choices  []agent.ForkPoint
	selector *components.Selector
	theme    styles.Theme
	state    forkPromptState
}

func newForkPrompt(choices []agent.ForkPoint) *forkPrompt {
	rows := make([]components.Choice, len(choices))
	for i, choice := range choices {
		rows[i].Label = cmp.Or(escape.SingleLine(choice.Prompt), "(no text)")
	}
	rows[0].Detail = "latest"
	p := &forkPrompt{choices: choices, selector: components.NewSelector(rows, styles.Selector{})}
	p.selector.SetAlignDetailRight(true)
	return p
}

func (p *forkPrompt) SetStyles(theme styles.Theme) {
	p.theme = theme
	p.selector.SetStyles(theme.Selector)
}

// Placement puts the prompt in place of the composer.
func (p *forkPrompt) Placement() components.Placement { return components.ReplacesInput }

func (p *forkPrompt) Result() (messageID string, dismissed, done bool) {
	switch p.state {
	case forkPromptOpen:
		return "", false, false
	case forkPromptPicked:
		return p.choices[p.selector.Index()].MessageID, false, true
	case forkPromptDismissed:
		return "", true, true
	}
	return "", false, false
}

func (p *forkPrompt) Update(msg tea.Msg) (tea.Cmd, bool) {
	if p.state != forkPromptOpen {
		return nil, true
	}
	key, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return nil, false
	}
	switch key.String() {
	case "esc":
		p.state = forkPromptDismissed
	case "enter":
		p.state = forkPromptPicked
	case "shift+tab":
		p.selector.UpdateKey("up")
	case "tab":
		p.selector.UpdateKey("down")
	default:
		p.selector.UpdateKey(key.String())
	}
	return nil, true
}

// Layout shows as many prompts as fit around the selection. It is answerable
// while at least one does.
func (p *forkPrompt) Layout(slot components.Slot) (string, bool) {
	width := max(1, slot.Width-4)
	header := []string{
		p.theme.Text.Primary.Bold(true).Render(ansi.Truncate("Fork after a prompt", width, "…")),
		p.theme.Text.Tertiary.Render(strings.Repeat("─", width)),
	}
	footer := []string{"", p.theme.Text.Tertiary.Render(ansi.Truncate("↑↓ choose · enter fork · esc cancel", width, "…"))}
	rows := slot.Height - len(header) - len(footer)
	list, _ := p.selector.ViewWindow(width, max(1, rows))
	view := strings.Join(append(append(header, list), footer...), "\n")
	return lipgloss.NewStyle().Padding(0, 2).Render(view), rows >= 1 && slot.Width >= forkPromptMinWidth
}

// forkAt creates the copy within the running fork operation, then loads it.
func (m *Model) forkAt(ctx context.Context, generation uint64, sourceID, messageID string) tea.Cmd {
	engine := m.engine
	closeSearch := m.stopCompletionSearches()
	return func() tea.Msg {
		if closeSearch != nil {
			_ = closeSearch()
		}
		result := forkResultMsg{generation: generation, ctx: ctx}
		createCtx, createCancel := context.WithTimeout(ctx, 60*time.Second)
		summary, err := engine.ForkConversation(createCtx, sourceID, messageID)
		createCancel()
		if summary != nil {
			result.targetID = summary.ConversationID
		}
		if err == nil {
			readCtx, readCancel := context.WithTimeout(ctx, historyLoadTimeout)
			result.conversation, err = engine.LoadConversation(readCtx, result.targetID)
			readCancel()
		}
		result.err = err
		return result
	}
}

func (m *Model) applyForkResult(msg forkResultMsg) tea.Cmd {
	if !m.op.matches(opFork, msg.generation) {
		return nil
	}
	err := msg.err
	if err == nil {
		err = msg.ctx.Err()
	}
	if err == nil && !m.op.interrupted() {
		err = m.engine.InstallConversation(msg.ctx, msg.conversation)
		if err == nil {
			stopped := m.enterConversation()
			m.state = m.engine.State()
			m.selection.clear()
			m.notices = nil
			m.list.ReplaceTranscript(m.state.Blocks, m.state.Tasks, m.transcriptNotices())
			if stopped > 0 {
				m.postNotice(notice(chat.NoticeInfo, nil, "Opened the fork.%s", stoppedCommandsSuffix(stopped)))
			}
		}
	} else if err == nil {
		err = context.Canceled
	}
	// Finish queued resets before publishing the outcome of the remote mutation.
	cmd := m.endOperation()
	if err == nil {
		cmd = tea.Batch(cmd, m.syncWatches())
	}
	if err != nil {
		if msg.targetID != "" {
			m.postNotice(m.conversationErrorNotice("could not load fork", err))
			m.postNotice(notice(chat.NoticeWarn, nil, "Fork %s was created. Open it through /resume; running /fork again creates another copy.", msg.targetID))
		} else if definitiveForkFailure(err) {
			m.postNotice(m.conversationErrorNotice("could not create fork", err))
		} else {
			m.postNotice(notice(chat.NoticeWarn, err, "The fork was not confirmed. Check /resume before retrying; a copy may have been created."))
		}
	}
	return cmd
}

// transcriptNotices derives the persisted fork marker and scheduled check
// dividers independently of local notices, so restore, resume, refresh, and a
// new fork all use the same boundaries.
func (m *Model) transcriptNotices() []chat.NoticeItem {
	var runNotices []chat.NoticeItem
	if len(m.watches.runs) > 0 {
		blocks := m.state.Blocks
		if len(m.state.Tasks) > 0 {
			blocks = agent.BlocksWithTasks(blocks, m.state.Tasks)
		}
		runNotices = m.watches.runNotices(blocks)
	}
	fork := m.state.Fork
	if fork.After == (agent.BlockID{}) && len(runNotices) == 0 {
		return m.notices
	}
	out := make([]chat.NoticeItem, 0, 1+len(runNotices)+len(m.notices))
	if fork.After != (agent.BlockID{}) {
		source := fork.SourceID
		if fork.SourceTitle != "" {
			source = escape.SingleLine(fork.SourceTitle) + " (" + source + ")"
		}
		out = append(out, chat.NoticeItem{
			After:  fork.After,
			Notice: notice(chat.NoticeFork, nil, "Forked conversation · %s\nOriginal: %s", m.state.ConversationID, source),
		})
	}
	// Local notices anchored to the same block were posted before the scheduled
	// check ran, so place them ahead of the check's divider.
	out = append(out, m.notices...)
	out = append(out, runNotices...)
	return out
}

func definitiveForkFailure(err error) bool {
	var apiErr *assistant.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	switch apiErr.StatusCode {
	case 400, 401, 403, 404, 409, 413, 422:
		return true
	default:
		return false
	}
}
