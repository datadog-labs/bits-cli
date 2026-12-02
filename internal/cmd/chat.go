package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/auth"
	"github.com/datadog-labs/bits-cli/internal/deeplink"
	"github.com/datadog-labs/bits-cli/internal/tools"
	"github.com/datadog-labs/bits-cli/internal/tui"
	loginui "github.com/datadog-labs/bits-cli/internal/tui/login"
	"github.com/datadog-labs/bits-cli/internal/update"
	"github.com/datadog-labs/bits-cli/internal/version"
	"github.com/datadog-labs/bits-cli/internal/workspace"
)

func printLoggedOut(w io.Writer) error {
	_, err := fmt.Fprintln(w, "Logged out of Bits.")
	return err
}

func runChat(parent context.Context, opts ChatOptions, stdout, stderr io.Writer) (err error) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	checker := update.New()
	local, err := openLocal(opts.DisableLocalAccess, ".")
	if err != nil {
		return err
	}
	// Commands may outlive the turn that started them, never the chat.
	defer func() { err = errors.Join(err, local.Close()) }()
	root, err := startupModel(ctx, opts, local, checker.Offer(ctx, !opts.NoUpdateCheck))
	if err != nil {
		return err
	}
	defer root.Detach()
	remembered := rememberCheckout(opts, local.workspace)
	defer func() {
		if rememberErr := awaitRemember(remembered, time.After(rememberWait)); rememberErr != nil {
			if _, printErr := fmt.Fprintf(stderr, "Could not remember this folder for repo links: %v\n", rememberErr); printErr != nil {
				err = errors.Join(err, printErr)
			}
		}
	}()

	// Login and chat are modes of one Bubble Tea program. Keeping the same
	// renderer alive prevents an alt-screen teardown flash after OAuth succeeds.
	program := tea.NewProgram(root, tea.WithContext(ctx))
	stopWatchingJobControl := watchJobControlStops(ctx, program)
	model, err := program.Run()
	stopWatchingJobControl()
	if err != nil {
		return err
	}
	m, ok := model.(*tui.Model)
	if !ok {
		return errors.New("bits TUI returned an unexpected model")
	}
	if err := m.StartupError(); err != nil {
		if errors.Is(err, loginui.ErrCanceled) {
			return fmt.Errorf("sign in to Datadog: %w", err)
		}
		return err
	}
	if m.LoggedOut() {
		return printLoggedOut(stderr)
	}
	// The installer runs first so its output cannot scroll the resume hint away.
	var upgradeErr error
	if m.UpgradeRequested() {
		// parent, which Ctrl-C cancels: ctx ends with the TUI.
		upgradeErr = checker.Upgrade(parent, os.Stdin, stdout, stderr)
	}
	// On a clean exit with an active conversation, surface how to get back to it.
	// The conversation id is the server-side handle the Assistant API restores via
	// --conversation; there is no local session store yet.
	opts.ConversationID = m.ConversationID()
	if err := printResumeHint(stdout, opts); err != nil {
		return err
	}
	return upgradeErr
}

// rememberWait bounds how long exit waits for rememberCheckout. A record cut
// short leaves the previous index, since it is replaced atomically.
const rememberWait = 500 * time.Millisecond

// rememberCheckout records the workspace's clone in the background so a link
// naming its repository can open it later. It returns nil when nothing is
// recorded.
func rememberCheckout(opts ChatOptions, ws *workspace.Workspace) <-chan error {
	if opts.NoDeepLinks || ws == nil {
		return nil
	}
	done := make(chan error, 1)
	go func() { done <- deeplink.RememberCheckout(ws.Path(), time.Now()) }()
	return done
}

// awaitRemember returns the record's error, or nil once timeout fires
// first: a slow disk must not hold up exit.
func awaitRemember(done <-chan error, timeout <-chan time.Time) error {
	if done == nil {
		return nil
	}
	select {
	case err := <-done:
		return err
	case <-timeout:
		return nil
	}
}

// printResumeHint prints the command that resumes opts.ConversationID, only for
// a backend-shaped id. The command keeps the options the conversation must not
// lose: resuming with local access on would open the workspace in a
// conversation the user meant to keep Datadog only.
func printResumeHint(w io.Writer, opts ChatOptions) error {
	if !agent.ValidConversationID(opts.ConversationID) {
		return nil
	}
	command := "bits --conversation " + opts.ConversationID
	if opts.DisableLocalAccess {
		command += " --" + disableLocalAccessFlag
	}
	_, err := fmt.Fprintf(w, "Resume this conversation with: %s\n", command)
	return err
}

func startupModel(ctx context.Context, opts ChatOptions, local localResources, upgrade *update.Offer) (*tui.Model, error) {
	return startupModelWithStore(ctx, opts, auth.DefaultStore(), local, upgrade)
}

func startupModelWithStore(ctx context.Context, opts ChatOptions, store auth.CredentialStore, local localResources, upgrade *update.Offer) (*tui.Model, error) {
	toolUI := tools.NewUI()
	clientTools := append(local.tools(), tools.NewAskUserQuestionTool(toolUI), tools.NewHandoffTool())
	toolSet, err := agent.NewToolSet(clientTools...)
	if err != nil {
		return nil, err
	}
	widgets, err := newChatWidgets(opts, store)
	if err != nil {
		return nil, err
	}
	config := tui.Config{
		Visualization: widgets,
		Tools:         toolSet,
		ToolUI:        toolUI,
		Commands:      local.backgroundCommands(),
		Version:       version.Build(),
		Workspace:     local.workspace,
		Upgrade:       upgrade,
		InitialPrompt: opts.InitialPrompt,
		StartupNotice: opts.StartupNotice,
		Logout: func(logoutCtx context.Context) (bool, error, error) {
			return auth.Logout(logoutCtx, store, nil)
		},
	}
	// An engine lives as long as the chat: runChat cancels ctx on every exit
	// path, including logout and errors, which closes it.
	bound := func(engine *agent.Engine, err error) (*agent.Engine, error) {
		if err == nil {
			context.AfterFunc(ctx, engine.Close)
		}
		return engine, err
	}
	engine, err := bound(newEngine(ctx, opts, local.workspace, store))
	if err == nil {
		return tui.New(engine, config), nil
	}
	if !errors.Is(err, ErrLoginRequired) {
		return nil, err
	}

	loginModel := loginui.New(ctx, func(loginCtx context.Context, site string, callbacks <-chan string, report func(loginui.BrowserStatus)) error {
		_, loginErr := auth.Login(loginCtx, auth.LoginOptions{
			Site:         site,
			ClientID:     "",
			Store:        store,
			CallbackURLs: callbacks,
			OnCallbackError: func(err error) {
				report(loginui.BrowserStatus{InputError: err})
			},
			OnBrowserOpen: func(url string, openErr error) {
				report(loginui.BrowserStatus{AuthorizationURL: url, OpenError: openErr})
			},
			Out: io.Discard,
		})
		return loginErr
	})
	return tui.NewWithLogin(ctx, loginModel, func(factoryCtx context.Context) (*agent.Engine, error) {
		return bound(newEngine(factoryCtx, opts, local.workspace, store))
	}, config), nil
}
