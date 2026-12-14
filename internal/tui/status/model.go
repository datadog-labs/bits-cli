// Package status owns the native /status screen and its presentation state.
package status

import (
	"fmt"
	"strconv"
	"strings"

	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"

	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tui/components"
	"github.com/datadog-labs/bits-cli/internal/tui/escape"
	"github.com/datadog-labs/bits-cli/internal/tui/styles"
	"github.com/datadog-labs/bits-cli/internal/tui/textwrap"
	workspacepkg "github.com/datadog-labs/bits-cli/internal/workspace"
)

// Connectivity is observed Assistant transport state. The separate current-user
// lookup never changes this value.
type Connectivity string

const (
	ConnectivityNotChecked Connectivity = "not checked"
	ConnectivityConnecting Connectivity = "connecting"
	ConnectivityConnected  Connectivity = "connected"
	ConnectivityOffline    Connectivity = "offline"
	ConnectivityError      Connectivity = "service error"
)

// Runtime is the non-secret live state owned by the root TUI model.
type Runtime struct {
	Org                 string
	Site                string
	Shell               string
	AuthenticationMode  string
	AuthenticationState string
	Identity            string
	ConversationID      string
	Sharing             string
	Profile             string
	Model               string
	PermissionsMode     string
	Turbo               bool
	// LocalAccessOff means the session opened no workspace on this machine.
	LocalAccessOff bool
	Phase          string
	Connectivity   Connectivity
	Usage          *assistant.Usage
}

// ClosedMsg asks the root TUI to return to chat.
type ClosedMsg struct{}

// Model renders a responsive shared panel whose document body scrolls within
// the available terminal height.
type Model struct {
	viewport       viewport.Model
	panel          *components.Panel
	theme          styles.Theme
	runtime        Runtime
	workspace      workspacepkg.Environment
	workspaceReady bool
	width          int
	height         int
	bodyWidth      int
	dirty          bool
}

// New creates a status model using the same theme and panel component as the
// conversation picker.
func New(width, height int, themes ...styles.Theme) Model {
	theme := styles.Default(true)
	if len(themes) > 0 {
		theme = themes[0]
	}
	vp := viewport.New()
	vp.SoftWrap = true
	vp.FillHeight = true
	vp.MouseWheelEnabled = true
	m := Model{
		viewport: vp,
		panel:    components.NewPanel(theme.Panel),
		theme:    theme,
		width:    max(1, width),
		height:   max(1, height),
		dirty:    true,
	}
	m.resizeBody(m.panel.BodySize(m.width, m.height, true))
	return m
}

// Open resets scroll position and starts a fresh workspace collection.
func (m *Model) Open(runtime Runtime) {
	m.runtime = runtime
	m.workspace = workspacepkg.Environment{}
	m.workspaceReady = false
	m.dirty = true
	m.viewport.GotoTop()
}

// SetRuntime refreshes fields that can change while the status screen is open.
func (m *Model) SetRuntime(runtime Runtime) {
	m.runtime = runtime
	m.dirty = true
}

// SetWorkspace installs the completed local snapshot.
func (m *Model) SetWorkspace(snapshot workspacepkg.Environment) {
	m.workspace = snapshot
	m.workspaceReady = true
	m.dirty = true
}

// SetSize updates the full-screen bounds.
func (m *Model) SetSize(width, height int) {
	m.width = max(1, width)
	m.height = max(1, height)
	m.resizeBody(m.panel.BodySize(m.width, m.height, true))
}

// SetStyles applies a complete theme change to the panel and document.
func (m *Model) SetStyles(theme styles.Theme) {
	m.theme = theme
	m.panel.SetStyles(theme.Panel)
	m.resizeBody(m.panel.BodySize(m.width, m.height, true))
	m.dirty = true
}

// Update routes document navigation and closes on Escape.
func (m Model) Update(msg tea.Msg) (Model, tea.Cmd) {
	if key, ok := msg.(tea.KeyPressMsg); ok && key.String() == "esc" {
		return m, func() tea.Msg { return ClosedMsg{} }
	}
	m.ensureBuilt()
	var command tea.Cmd
	m.viewport, command = m.viewport.Update(msg)
	return m, command
}

// View renders the shared bordered panel with compact fallbacks at small sizes.
func (m *Model) View() string {
	content := components.PanelContent{
		Title:          "Bits status",
		Dismiss:        "ESC x",
		Body:           m.panelBody,
		FooterLeft:     "↑/↓ scroll   pgup/pgdown page",
		CompactTitle:   "Bits status",
		CompactMessage: "Resize the terminal to view session status.",
		TinyMessage:    "Resize to view status",
	}
	return m.panel.View(m.width, m.height, content)
}

func (m *Model) panelBody(width, height int) string {
	m.resizeBody(width, height)
	m.ensureBuilt()
	return m.viewport.View()
}

func (m *Model) resizeBody(width, height int) {
	width = max(1, width)
	widthChanged := width != m.bodyWidth
	m.bodyWidth = width
	m.viewport.SetWidth(width)
	m.viewport.SetHeight(max(1, height))
	if widthChanged {
		m.dirty = true
	}
}

// ensureBuilt defers wrapping and styling the status document until the screen
// is actually rendered or scrolled, avoiding wasted work on startup and resize.
func (m *Model) ensureBuilt() {
	if !m.dirty {
		return
	}
	m.rebuild()
	m.dirty = false
}

func (m *Model) rebuild() {
	model := escape.SingleLine(m.runtime.Model)
	if model == "" {
		// TODO(BCLI-36): Replace this fallback with the backend-selected model
		// once /api/v2/assistant exposes it in the public response contract.
		model = "default"
	}
	turbo := "off"
	if m.runtime.Turbo {
		turbo = "on"
	}
	datadog := make([]statusRow, 0, 4)
	if m.runtime.Org != "" {
		datadog = append(datadog, statusRow{label: "Login", value: m.runtime.Org})
	}
	datadog = append(datadog,
		statusRow{label: "Site", value: available(m.runtime.Site, "no remote Datadog site is configured")},
		statusRow{label: "Authentication", value: authentication(m.runtime)},
		statusRow{label: "User / org", value: available(m.runtime.Identity, "authenticated identity is not exposed by this client")},
	)
	assistantRows := []statusRow{
		{label: "Conversation", value: available(m.runtime.ConversationID, "no conversation has been created")},
		{label: "Sharing", value: available(m.runtime.Sharing, "no conversation has been created")},
		{label: "Profile", value: available(m.runtime.Profile, "assistant profile is not known")},
		{label: "Model", value: model},
		{label: "Permissions", value: available(m.runtime.PermissionsMode, "permissions mode is not known")},
		{label: "Turbo", value: turbo},
		{label: "Turn", value: available(m.runtime.Phase, "turn state is not known")},
		{label: "Connectivity", value: available(string(m.runtime.Connectivity), "no backend activity has been observed")},
		{label: "Context tokens", value: usage(m.runtime.Usage)},
	}
	workspace := m.workspaceRows()
	content := strings.Join([]string{
		m.renderSection("Datadog", datadog),
		m.renderSection("Assistant", assistantRows),
		m.renderSection("Workspace", workspace),
	}, "\n\n")
	m.viewport.SetContent(content)
}

type statusRow struct {
	label string
	value string
}

func (m Model) renderSection(title string, rows []statusRow) string {
	lines := []string{m.theme.Text.Primary.Bold(true).Render(title)}
	for _, row := range rows {
		const labelWidth = 18
		label := m.theme.Text.Secondary.Render(fmt.Sprintf("  %-16s", row.label))
		value := escape.SingleLine(row.value)
		style := m.theme.Text.Primary
		if strings.HasPrefix(value, "unavailable") || value == "not applicable" || value == "not a Git repository" || value == "collecting…" {
			style = m.theme.Text.Secondary
		}
		lines = append(lines, textwrap.Wrap(textwrap.Options{
			Width:       m.bodyWidth,
			FirstPrefix: label,
			RestPrefix:  strings.Repeat(" ", labelWidth),
			Breakpoints: textwrap.Prose,
			TrimSpace:   true,
		}, textwrap.Styled(value, style))...)
	}
	return strings.Join(lines, "\n")
}

func (m Model) workspaceRows() []statusRow {
	if m.runtime.LocalAccessOff {
		return []statusRow{{label: "Local access", value: "off — no local files, commands, instructions, or skills"}}
	}
	if !m.workspaceReady {
		return []statusRow{
			{label: "Directory", value: "collecting…"},
			{label: "Shell", value: available(m.runtime.Shell, "no supported login shell is available")},
			{label: "Repository", value: "collecting…"},
			{label: "Branch", value: "collecting…"},
			{label: "Commit", value: "collecting…"},
			{label: "Working tree", value: "collecting…"},
		}
	}
	directory := available(m.workspace.Path, "working directory could not be read")
	repository := m.workspace.Repository
	switch repository.State {
	case workspacepkg.RepositoryAbsent:
		return []statusRow{
			{label: "Directory", value: directory},
			{label: "Shell", value: available(m.runtime.Shell, "no supported login shell is available")},
			{label: "Repository", value: "not a Git repository"},
			{label: "Branch", value: "not applicable"},
			{label: "Commit", value: "not applicable"},
			{label: "Working tree", value: "not applicable"},
		}
	case workspacepkg.RepositoryPresent:
		branch := repository.Branch
		if repository.Detached {
			branch = "detached HEAD"
		} else if branch == "" {
			branch = "unavailable — branch could not be determined"
		}
		commit := repository.Commit
		if repository.Unborn {
			commit = "unavailable — repository has no commits"
		} else if commit == "" {
			commit = "unavailable — HEAD commit could not be determined"
		}
		return []statusRow{
			{label: "Directory", value: directory},
			{label: "Shell", value: available(m.runtime.Shell, "no supported login shell is available")},
			{label: "Repository", value: repositoryLabel(repository)},
			{label: "Branch", value: branch},
			{label: "Commit", value: commit},
			{label: "Working tree", value: changesLabel(repository.Changes)},
		}
	default:
		return []statusRow{
			{label: "Directory", value: directory},
			{label: "Shell", value: available(m.runtime.Shell, "no supported login shell is available")},
			{label: "Repository", value: "unavailable — Git context could not be collected"},
			{label: "Branch", value: "unavailable — Git context could not be collected"},
			{label: "Commit", value: "unavailable — Git context could not be collected"},
			{label: "Working tree", value: "unavailable — Git context could not be collected"},
		}
	}
}

func authentication(runtime Runtime) string {
	mode := escape.SingleLine(runtime.AuthenticationMode)
	state := escape.SingleLine(runtime.AuthenticationState)
	switch {
	case mode != "" && state != "":
		return mode + " · " + state
	case mode != "":
		return mode + " · unavailable — authentication state is not known"
	case state != "":
		return "unavailable — authentication mode is not known · " + state
	default:
		return "unavailable — authentication mode and state are not known"
	}
}

func available(value, reason string) string {
	if value = escape.SingleLine(value); value != "" {
		return value
	}
	return "unavailable — " + reason
}

func usage(value *assistant.Usage) string {
	if value == nil {
		return "unavailable — no usage has been reported"
	}
	used := formatInteger(value.TokensUsed)
	if value.MaxTokens <= 0 {
		return used
	}
	return used + " / " + formatInteger(value.MaxTokens)
}

func repositoryLabel(repository workspacepkg.Repository) string {
	name := available(repository.Name, "repository name could not be determined")
	root := escape.SingleLine(repository.Root)
	if root == "" {
		return name
	}
	return name + " · " + root
}

func changesLabel(changes workspacepkg.Changes) string {
	if !changes.Known {
		return "unavailable — working-tree state could not be collected"
	}
	var states []string
	if changes.Staged {
		states = append(states, "staged")
	}
	if changes.Unstaged {
		states = append(states, "unstaged")
	}
	if changes.Untracked {
		states = append(states, "untracked")
	}
	if changes.Conflicted {
		states = append(states, "conflicts")
	}
	if len(states) == 0 {
		return "clean"
	}
	return strings.Join(states, ", ")
}

func formatInteger(value int) string {
	text := strconv.Itoa(value)
	start := 0
	if strings.HasPrefix(text, "-") {
		start = 1
	}
	for i := len(text) - 3; i > start; i -= 3 {
		text = text[:i] + "," + text[i:]
	}
	return text
}
