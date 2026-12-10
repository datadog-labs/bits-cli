package tui

import (
	"context"
	"errors"
	"net"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tui/chat"
	statusview "github.com/datadog-labs/bits-cli/internal/tui/status"
	"github.com/datadog-labs/bits-cli/internal/workspace"
)

type statusWorkspaceMsg struct {
	generation uint64
	snapshot   workspace.Environment
}

type statusIdentityMsg struct {
	generation uint64
	identity   assistant.CurrentUser
	err        error
}

type statusClosedMsg struct{ generation uint64 }

// openStatus switches to the status surface and collects fresh workspace and
// identity state asynchronously. Active engine events continue through the
// root Update loop while the surface is open.
func (m *Model) openStatus() tea.Cmd {
	statusContext, generation := m.statusTask.start(context.Background(), 0)
	m.statusIdentity = "collecting…"
	m.status.SetSize(m.width, m.height)
	m.status.Open(m.statusRuntime())
	m.setMode(ModeStatus)
	// Read on the event loop: /cd replaces the workspace there.
	engine, ws := m.engine, m.workspace
	workspaceCommand := func() tea.Msg {
		snapshot := workspace.Environment{}
		if ws != nil {
			snapshot = ws.Snapshot(statusContext)
		}
		return statusWorkspaceMsg{
			generation: generation,
			snapshot:   snapshot,
		}
	}
	identityCommand := func() tea.Msg {
		if engine == nil {
			return statusIdentityMsg{generation: generation, err: agent.ErrCurrentUserUnsupported}
		}
		identity, err := engine.CurrentUser(statusContext)
		return statusIdentityMsg{generation: generation, identity: identity, err: err}
	}
	return tea.Batch(workspaceCommand, identityCommand)
}

func (m *Model) closeStatus() {
	m.statusTask.stop()
	m.setMode(ModeChat)
}

// Status results carry the generation openStatus stamped; closeStatus
// advances it, so results for a closed screen drop.
func (m *Model) applyStatusWorkspace(message statusWorkspaceMsg) {
	if message.generation != m.statusTask.gen {
		return
	}
	m.status.SetWorkspace(message.snapshot)
}

func (m *Model) applyStatusIdentity(message statusIdentityMsg) {
	if message.generation != m.statusTask.gen {
		return
	}
	switch {
	case message.err == nil:
		m.markAuthenticated()
	case errors.Is(message.err, assistant.ErrUnauthorized):
		m.markAuthenticationFailed()
	case errors.Is(message.err, assistant.ErrForbidden):
		m.markAuthenticated()
	}
	if message.err != nil {
		m.statusIdentity = unavailableIdentity(message.err)
	} else {
		m.statusIdentity = identityLabel(message.identity)
	}
	m.status.SetRuntime(m.statusRuntime())
}

func (m *Model) updateStatus(message tea.Msg) tea.Cmd {
	generation := m.statusTask.gen
	next, command := m.status.Update(message)
	m.status = next
	if command == nil {
		return nil
	}
	return func() tea.Msg {
		message := command()
		if _, ok := message.(statusview.ClosedMsg); ok {
			return statusClosedMsg{generation: generation}
		}
		return message
	}
}

func (m *Model) syncStatus() {
	if m.mode == ModeStatus {
		m.status.SetRuntime(m.statusRuntime())
	}
}

func (m *Model) statusRuntime() statusview.Runtime {
	var runtime agent.RuntimeStatus
	if m.engine != nil {
		runtime = m.engine.Status()
	}
	authenticationState := runtime.Backend.AuthenticationState
	if m.authStateOverride != "" {
		authenticationState = m.authStateOverride
	}
	permissionsMode := ""
	if m.engine != nil && m.tools != nil {
		permissionsMode = string(m.engine.PermissionsMode())
	}
	return statusview.Runtime{
		Site:                runtime.Backend.Site,
		Shell:               defaultShellPath(m.workspace),
		AuthenticationMode:  runtime.Backend.AuthenticationMode,
		AuthenticationState: authenticationState,
		Identity:            m.statusIdentity,
		ConversationID:      m.state.ConversationID,
		Sharing:             m.statusSharing(),
		Profile:             string(runtime.Profile),
		Model:               runtime.Model,
		PermissionsMode:     permissionsMode,
		Turbo:               m.turbo(),
		LocalAccessOff:      m.workspace == nil,
		Phase:               phaseName(m.chatPhase),
		Connectivity:        m.statusConnectivity(),
		Usage:               m.state.Usage,
	}
}

func defaultShellPath(ws *workspace.Workspace) string {
	if ws == nil {
		return ""
	}
	return ws.DefaultShellPath()
}

func identityLabel(identity assistant.CurrentUser) string {
	user := firstNonEmpty(identity.Name, identity.Handle, identity.Email)
	organization := firstNonEmpty(identity.Organization, identity.OrganizationID)
	switch {
	case user != "" && organization != "":
		return user + " · " + organization
	case user != "":
		return user
	case organization != "":
		return organization
	default:
		return "unavailable — identity response did not include a user or organization"
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

func unavailableIdentity(err error) string {
	switch {
	case errors.Is(err, agent.ErrCurrentUserUnsupported):
		return "unavailable — authenticated identity is not exposed by this backend"
	case errors.Is(err, assistant.ErrUnauthorized):
		return "unavailable — Datadog login must be refreshed"
	case errors.Is(err, assistant.ErrForbidden):
		return "unavailable — current login does not grant profile access"
	default:
		return "unavailable — identity could not be loaded"
	}
}

func phaseName(phase chat.Phase) string {
	switch phase {
	case chat.PhaseLoading:
		return "loading"
	case chat.PhaseWaiting:
		return "waiting"
	case chat.PhaseStreaming:
		return "streaming"
	case chat.PhaseError:
		return "error"
	default:
		return "idle"
	}
}

func (m *Model) statusConnectivity() statusview.Connectivity {
	switch m.chatPhase {
	case chat.PhaseLoading, chat.PhaseWaiting:
		return statusview.ConnectivityConnecting
	case chat.PhaseStreaming:
		return statusview.ConnectivityConnected
	case chat.PhaseIdle, chat.PhaseError:
		break
	}
	if m.connectivity == "" {
		return statusview.ConnectivityNotChecked
	}
	return m.connectivity
}

// observeEvent retains only a coarse transport/auth outcome. Error strings are
// never copied into status state.
func (m *Model) observeEvent(event agent.Event) {
	switch event.Kind {
	case agent.EventState, agent.EventConversation:
		// Outside any round, the engine reports what it knows locally, such
		// as a new conversation's id before the first request.
		if event.Round > 0 { // the backend answered
			m.markConnected()
		}
	case agent.EventUsage, agent.EventDone:
		m.markConnected()
	case agent.EventCanceled:
	case agent.EventError:
		if !event.BackendFailure {
			return
		}
		if errors.Is(event.Err, assistant.ErrUnauthorized) {
			m.markAuthenticationFailed()
		} else if errors.Is(event.Err, assistant.ErrForbidden) {
			m.markAuthenticated()
		}
		var networkError net.Error
		if errors.As(event.Err, &networkError) {
			m.connectivity = statusview.ConnectivityOffline
		} else {
			m.connectivity = statusview.ConnectivityError
		}
	}
}

// Observed authentication outcomes override the backend's configured state.
const (
	authStateAuthenticated = "authenticated"
	authStateFailed        = "authentication failed"
)

func (m *Model) markConnected() {
	m.connectivity = statusview.ConnectivityConnected
	// A failure outlives successes from the operation that observed it.
	if m.authStateOverride == authStateFailed && m.op.gen <= m.authFailureGeneration {
		return
	}
	if m.engine == nil {
		return
	}
	backend := m.engine.Status().Backend
	if backend.HasCredentials {
		m.markAuthenticated()
	}
}

func (m *Model) markAuthenticationFailed() {
	m.authStateOverride = authStateFailed
	m.authFailureGeneration = m.op.gen
}

func (m *Model) markAuthenticated() {
	m.authStateOverride = authStateAuthenticated
}
