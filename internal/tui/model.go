// Package tui is the Bubble Tea front end: it owns UI state, runs the turn-event
// pump, and maps agent events onto the transcript store and renderer.
package tui

import (
	"context"
	"image"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/browser"
	"github.com/datadog-labs/bits-cli/internal/tools"
	"github.com/datadog-labs/bits-cli/internal/tui/cards"
	"github.com/datadog-labs/bits-cli/internal/tui/chat"
	conversationview "github.com/datadog-labs/bits-cli/internal/tui/conversations"
	"github.com/datadog-labs/bits-cli/internal/tui/editor"
	statusview "github.com/datadog-labs/bits-cli/internal/tui/status"
	"github.com/datadog-labs/bits-cli/internal/tui/styles"
	"github.com/datadog-labs/bits-cli/internal/update"
	"github.com/datadog-labs/bits-cli/internal/viz"
	"github.com/datadog-labs/bits-cli/internal/workspace"
)

// Mode is the top-level screen the model shows.
type Mode int

const (
	ModeTermInit Mode = iota
	ModeChat
	ModeConversations
	ModeStatus
)

// LogoutFunc removes the durable OAuth session and best-effort revokes its
// grant. It matches auth.Logout without coupling the TUI to a concrete store.
type LogoutFunc func(context.Context) (hadSession bool, revokeErr, err error)

// EntitySearcher is the narrow autocomplete dependency used by the TUI.
type EntitySearcher interface {
	SearchEntities(context.Context, assistant.SearchEntitiesInput) (assistant.SearchEntitiesResponse, error)
}

// AttentionSource reads the welcome screen's live incidents and alerting monitors.
type AttentionSource interface {
	CurrentUser(context.Context) (assistant.CurrentUser, error)
	ActiveIncidents(ctx context.Context, handle string, limit int, now time.Time) ([]assistant.Incident, error)
	UserTeamHandles(ctx context.Context) ([]string, error)
	RecentAlertingMonitors(ctx context.Context, handle string, teams []string, limit int) ([]assistant.AlertingMonitor, error)
}

// SkillsLister lists server-side skills for the Skills Library picker.
type SkillsLister interface {
	ListSkills(context.Context) ([]assistant.Skill, error)
}

type Config struct {
	// Engine runs the conversation; required. The model keeps it for its
	// lifetime.
	Engine *agent.Engine
	// The Datadog reads of the engine's backend; each is nil when the backend
	// lacks it.
	Entities  EntitySearcher
	Catalog   cards.Catalog
	Attention AttentionSource
	Skills    SkillsLister
	// Visualization renders widgets; nil leaves them as links to the web app.
	Visualization viz.Client
	Tools         *agent.ToolSet
	ToolUI        *tools.UI
	// Commands runs the commands the assistant leaves in the background; nil
	// when it cannot run commands.
	Commands  Commands
	Version   string
	Workspace *workspace.Workspace
	// PrepareDirectory loads dir with the tools, instructions, and skills
	// the session needs there, off the event loop, and returns the commit
	// that makes it the session's workspace for engine's later turns.
	// Nothing changes until commit, nor when either fails. Nil when the
	// session cannot change directory.
	PrepareDirectory func(dir string) (commit func(*agent.Engine) (Directory, error), err error)
	OpenURL          func(context.Context, string) error
	Logout           LogoutFunc
	Upgrade          *update.Offer // nil when this installation cannot update itself
	// InitialPrompt is sent verbatim as the first message once chat is ready.
	InitialPrompt string
	// ResumeCommand constructs a terminal restart command for the active conversation.
	ResumeCommand func(string) *tea.ProgramResume
	// ExternalPrompt was written outside Bits, such as by a deep link. The user
	// did not write it, so it only fills the composer, under a warning, and is
	// sent as text when they press Enter.
	ExternalPrompt string
}

// Model is the root Bubble Tea model. All state lives here and is mutated only
// on the tea thread; engine and entity-search work return typed messages.
type Model struct {
	// Collaborators the model drives.
	engine               *agent.Engine
	events               <-chan agent.Event // the engine subscription, pumped for the model's lifetime
	unsubscribe          func()
	tools                *agent.ToolSet
	openURL              func(context.Context, string) error
	editor               *editor.Editor
	quitConfirm          quitConfirm
	picker               *conversationview.Model
	status               statusview.Model
	workspace            *workspace.Workspace
	workspaceDisplayPath string
	prepareDirectory     func(string) (func(*agent.Engine) (Directory, error), error)
	changingDirectory    bool     // a /cd target is being prepared
	workspacesLeft       []string // workspaces /cd moved away from, for file links
	fileSearchSession    *workspace.FileSearchSession
	fileSearchQuery      string
	fileSearchGeneration uint64
	fileSearchWaiting    bool
	entitySearcher       EntitySearcher
	catalog              cards.Catalog
	attentionSource      AttentionSource
	skills               SkillsLister
	searchSessionID      string
	entitySearchQuery    string
	entitySearchActive   bool
	entitySearchTask     task
	entitySearchCache    expiringCache[string, assistant.SearchEntitiesResponse]
	preview              entityPreview

	skillMenu     skillMenu
	skillsLibrary skillsLibrary

	statusTask     task
	statusIdentity string
	// currentUser is the login the welcome panel names; zero until fetched.
	currentUser assistant.CurrentUser

	// state is the conversation's latest state, as the engine published it.
	state agent.State

	// op is the one exclusive session operation; see operation.
	op operation

	// /logout stops active work before deleting credentials; Update then drops
	// every message until the program exits.
	logout    LogoutFunc
	loggedOut bool

	// Tool calls waiting on the user, by source, and the one shown (see ask).
	toolUI *tools.UI
	// Commands the assistant left running in the background.
	backgroundCommands backgroundCommands
	approvals          map[string]*approvalAsk // mirrors the transcript, by call ID
	toolUIs            []*toolAsk              // requests from the tools.UI channel
	shown              ask
	// promptFocused means a docked prompt holds the keyboard; otherwise the
	// user writes a message over it in the composer. A prompt that replaces
	// the composer holds the keyboard regardless (see promptHasKeyboard).
	// reshow focuses each ask it shows unless the user was drafting.
	promptFocused bool
	// The prompt a slash command opened, shown over any ask.
	commandPrompt *commandPrompt
	// followUps shows below asks while the chat waits for a message.
	followUps followUps
	// entityCard shows the entity tag the user clicked, over asks.
	entityCard entityCard

	upgrade upgradePrompt

	// Top-level screen; transitions go through setMode.
	mode Mode

	// /resume operations are cancellable and generation-stamped. A late result
	// from a cancelled list/load can never mutate the current conversation.
	conversationTask     task
	conversationSwitchID string

	// Turn status, surfaced in the editor and local status view.
	chatPhase chat.Phase
	// Increments when the visible conversation changes; delayed local results
	// from an earlier conversation must not enter the new transcript.
	conversationEpoch uint64
	// connectivity is the last observed remote outcome. Active phases override
	// it with connecting/connected when building the status snapshot.
	connectivity          statusview.Connectivity
	authStateOverride     string
	authFailureGeneration uint64

	// Session-only UI messages are merged with the agent snapshot for display.
	notices      []chat.NoticeItem
	nextNoticeID uint64
	conn         connectionView

	// Transcript rendering. list owns the transcript's scroll position and
	// per-item render cache.
	list       *chat.List
	chatStyles chat.Styles

	// One repaint clock samples independent elapsed-time timelines. Activity
	// covers chat spinners and picker loading; the second timeline drives the
	// composer border sweep.
	animClock       animationClock
	animActivity    animationTimeline
	animBorderSweep animationTimeline

	// frame is the chat geometry derived at the end of the last Update.
	frame frame

	// Selection belongs to ModeChat; selection.go encapsulates its gesture and
	// auto-scroll state while the model supplies rendered pane frames.
	selection selection
	follow    followControl
	exitCard  exitCard

	// pendingAccordionToggle is the block a mouse-down landed on inside an
	// accordion zone: any row an expandable block renders, collapsed preview
	// rows included. Every left-click also begins a potential drag-select (see beginSelection), so the toggle stays pending until
	// finishSelection sees the gesture through: it fires only if the release
	// never turned it into a real selection range.
	pendingAccordionToggle    agent.BlockID
	hasPendingAccordionToggle bool
	pendingLink               *pendingLinkClick

	// pointerIsHand is the OS pointer shape last written to the terminal, so
	// reconcilePointerShape only emits an OSC 22 sequence on a real change.
	pointerIsHand bool
	// promptPointer is where the pointer rests on the shown prompt, nil while
	// it is elsewhere.
	promptPointer *image.Point
	terminal      terminal

	// chatMouseMode is the chat surface's mouse tracking, resolved once from
	// the environment (see chatMouseMode()).
	chatMouseMode tea.MouseMode

	widgets widgets
	splash  splashCache

	// resume is the startup conversation offer shown under the splash panel.
	resume resume
	// tray lists the background work running apart from the turn.
	tray tray
	// externalPrompt is a draft from outside Bits, shown under a warning.
	externalPrompt externalPrompt

	// attention lists live incidents and recently alerting monitors below the
	// resume offer, read alongside it.
	attention attention

	// version is injected so the TUI stays independent of the command layer.
	version string

	// initialPrompt is sent as plain text, never as a command. A restore
	// clears the engine queue, so the prompt joins it only once the restore
	// ends, and an interrupted restore leaves it there, paused.
	initialPrompt string
	resumeCommand func(string) *tea.ProgramResume
}

// New builds the root model on c.Engine. When the engine is bound to a
// conversation, the model shows its id immediately and restores its history
// on Init.
func New(c Config) *Model {
	m := newShell()
	m.configure(c)
	m.attach(c.Engine)
	return m
}

// attach binds the model to its engine and subscribes to the engine's events
// before any operation starts, so the pump started by initChat misses none.
func (m *Model) attach(engine *agent.Engine) {
	m.engine = engine
	m.widgets.origin = engine.WebOrigin()
	m.list.SetLinks(m.links())
	m.state = engine.State()
	m.events, m.unsubscribe = engine.Subscribe()
}

// links resolves transcript links: app routes on the engine's site, files in
// the workspace.
func (m *Model) links() browser.Links {
	links := browser.Links{Origin: m.engine.WebOrigin()}
	if m.workspace != nil {
		links.Workspace = m.workspace.Path()
	}
	links.Left = m.workspacesLeft
	return links
}

// Detach ends the model's engine subscription once the program has stopped.
// Closing the engine is not enough: its subscriptions deliver their queued
// events first, and nothing reads them anymore.
func (m *Model) Detach() {
	m.op.cancelOnce()
	if closeFiles := m.stopBackgroundTasks(); closeFiles != nil {
		_ = closeFiles()
	}
	m.widgets.close()
	if m.unsubscribe != nil {
		m.unsubscribe()
	}
}

func (m *Model) configure(c Config) {
	m.entitySearcher = c.Entities
	m.catalog = c.Catalog
	m.attentionSource = c.Attention
	m.skills = c.Skills
	m.widgets.client = c.Visualization
	m.tools = c.Tools
	m.toolUI = c.ToolUI
	m.backgroundCommands.source = c.Commands
	m.workspace = c.Workspace
	m.prepareDirectory = c.PrepareDirectory
	if m.workspace != nil {
		m.workspaceDisplayPath = m.workspace.DisplayPath()
	}
	m.openURL = c.OpenURL
	m.logout = c.Logout
	m.version = c.Version
	m.upgrade = newUpgradePrompt(c.Upgrade)
	m.initialPrompt = c.InitialPrompt
	m.resumeCommand = c.ResumeCommand
	m.externalPrompt.pending = c.ExternalPrompt
	if m.openURL == nil {
		m.openURL = browser.Open
	}
}

func newShell() *Model {
	theme := styles.Default(true)
	m := &Model{
		terminal:          newTerminal(),
		editor:            editor.New(),
		list:              chat.NewList(),
		animActivity:      newAnimationTimeline(activityAnimInterval),
		animBorderSweep:   newAnimationTimeline(borderSweepInterval),
		status:            statusview.New(1, 1, theme),
		searchSessionID:   newSearchSessionID(),
		entitySearchCache: newExpiringCache[string, assistant.SearchEntitiesResponse](entitySearchCacheTTL, entitySearchCacheMax),
		preview:           entityPreview{found: newExpiringCache[cards.Ref, cards.Card](entityPreviewTTL, entityPreviewMax)},
		approvals:         make(map[string]*approvalAsk),
		resume:            resume{now: time.Now},
		attention:         attention{now: time.Now},
		chatMouseMode:     chatMouseMode(),
	}
	m.editor.SetMenuSide(editor.MenuSide{Width: entityPreviewWidth, Shows: entityPreviewShows, Draw: m.drawEntityPreview})
	m.editor.SetHistorySource(func() []editor.HistoryEntry { return historyEntries(m.state.UserPrompts()) })
	m.editor.SetQueueRemover(func(id uint64) {
		_ = m.engine.Unqueue(agent.QueueID(id)) // ErrStale: already sent
		m.state = m.engine.State()              // the event that publishes it follows
	})
	m.editor.SetCommands(commandCompletionSpecs())
	m.pushSkillsLibrary()
	m.applyStyles(m.terminal.styles)
	return m
}

// ConversationID returns the active conversation id, or "" when none has been
// established yet. main reads it after the program exits to print a resume hint.
func (m *Model) ConversationID() string { return m.state.ConversationID }

// LoggedOut show confirmation message after /logout is used
func (m *Model) LoggedOut() bool { return m.loggedOut }

// applyStyles propagates one complete theme to every component that copies
// style values. Keep this as the single fan-out point for theme changes.
func (m *Model) applyStyles(theme styles.Theme) {
	m.terminal.styles = theme
	m.splash = splashCache{}
	m.chatStyles = chat.StylesFor(theme)
	m.list.SetStyles(m.chatStyles)
	m.editor.SetInputStyles(theme.Input)
	m.editor.SetStyles(theme.Editor)
	for _, a := range m.approvals {
		a.panel.SetStyles(theme)
	}
	for _, t := range m.toolUIs {
		t.form.SetStyles(theme)
	}
	if m.commandPrompt != nil {
		m.commandPrompt.form.SetStyles(theme)
	}
	m.followUps.SetStyles(theme)
	m.entityCard.SetStyles(theme)
	if m.picker != nil {
		m.picker.SetStyles(theme)
	}
	m.status.SetStyles(theme)
}

// setMode switches the top-level screen. It is the single entry point for mode
// changes; Update relayouts after every handler.
func (m *Model) setMode(mode Mode) {
	if m.mode == ModeChat && mode != ModeChat {
		m.selection.clear()
		m.follow = followControl{}
		m.closeExitCard()
	}
	m.mode = mode
}

// Init starts chat on a direct start; after login, adopt starts it instead.
// The probe answers at once for a terminal that must not be asked, so
// graphics.Unknown always means an answer is on its way.
func (m *Model) Init() tea.Cmd {
	return tea.Batch(m.initChat(), m.terminal.graphics.Query())
}

// adopt starts chat on the terminal that startup login probed, in the order a
// direct start sees: Init, then the window size, which Bubble Tea sends only
// once. Startup returns the chat from Update, so Bubble Tea never calls Init.
func (m *Model) adopt(t terminal) tea.Cmd {
	m.terminal = t
	m.applyStyles(t.styles)
	start := m.initChat()
	_, resize := m.Update(tea.WindowSizeMsg{Width: t.width, Height: t.height})
	return tea.Batch(start, resize)
}

// initChat focuses the editor, starts the engine event pump and, when
// restoring a conversation, the history restore. It is called explicitly on
// login handoff because Bubble Tea calls Init only on the original model.
func (m *Model) initChat() tea.Cmd {
	requestBG := func() tea.Msg { return tea.RequestBackgroundColor() }
	commands := []tea.Cmd{m.editor.Focus(), requestBG, waitToolUI(m.toolUI), m.backgroundCommands.wait()}
	commands = append(commands, waitEvent(m.events), m.fetchCurrentUser())
	if m.engine.State().ConversationID == "" {
		// Fetch the startup offer only when there is no history to restore.
		return tea.Batch(append(commands, m.syncResume(), m.syncClientSkills(), m.sendInitialPrompt())...)
	}
	m.chatPhase = chat.PhaseLoading
	ctx, cancel := context.WithTimeout(context.Background(), historyLoadTimeout)
	if m.begin(opRestore, cancel) {
		run, err := m.engine.Restore(ctx)
		commands = append(commands, m.watchRun(run, err))
	}
	return tea.Batch(commands...)
}
