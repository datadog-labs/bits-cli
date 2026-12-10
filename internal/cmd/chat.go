package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"sync"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/agent/env"
	"github.com/datadog-labs/bits-cli/internal/auth"
	"github.com/datadog-labs/bits-cli/internal/deeplink"
	"github.com/datadog-labs/bits-cli/internal/tools"
	"github.com/datadog-labs/bits-cli/internal/tui"
	loginui "github.com/datadog-labs/bits-cli/internal/tui/login"
	"github.com/datadog-labs/bits-cli/internal/update"
	"github.com/datadog-labs/bits-cli/internal/version"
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
	links := newDeepLinks(ctx, opts.NoDeepLinkRegistration, version.Build(), deeplink.Register)
	start := local.workspace
	root, err := startupModel(ctx, opts, &local, checker.Offer(ctx, !opts.NoUpdateCheck), links)
	if err != nil {
		return err
	}
	defer root.Detach()

	// Login and chat are modes of one Bubble Tea program. Keeping the same
	// renderer alive prevents an alt-screen teardown flash after OAuth succeeds.
	program := tea.NewProgram(root, tea.WithContext(ctx))
	stopWatchingJobControl := watchJobControlStops(ctx, program)
	model, err := program.Run()
	stopWatchingJobControl()
	// Every exit after the TUI reports here, so no registration failure is
	// recorded as reported without being printed.
	if links != nil {
		err = errors.Join(err, links.report(stderr))
	}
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
	// After /cd the conversation resumes where it left off, not where it began.
	resumeDir := ""
	if local.workspace != start {
		resumeDir = local.workspace.Path()
	}
	if err := printResumeHint(stdout, opts, resumeDir); err != nil {
		return err
	}
	return upgradeErr
}

// printResumeHint prints the command that resumes opts.ConversationID, only for
// a backend-shaped id. The command keeps the options the conversation must not
// lose: resuming with local access on would open the workspace in a
// conversation the user meant to keep Datadog only. A non-empty dir, the
// directory the chat ended in, is changed into first.
func printResumeHint(w io.Writer, opts ChatOptions, dir string) error {
	if !agent.ValidConversationID(opts.ConversationID) {
		return nil
	}
	command := "bits --conversation " + opts.ConversationID
	if opts.DisableLocalAccess {
		command += " --" + disableLocalAccessFlag
	}
	if dir != "" {
		command = inDirectory(runtime.GOOS, dir, command)
	}
	_, err := fmt.Fprintf(w, "Resume this conversation with: %s\n", command)
	return err
}

// inDirectory returns a shell line that runs command in dir, and not at all
// when dir cannot be entered: PowerShell on Windows, where Windows PowerShell
// 5.1 has no &&, and a POSIX shell elsewhere. dir is single-quoted for that
// shell, and control characters become ?, so a directory name cannot write
// terminal escapes into the hint.
func inDirectory(goos, dir, command string) string {
	dir = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return '?'
		}
		return r
	}, dir)
	if goos == "windows" {
		// PowerShell reads the curly single quotes as quotes too; doubling
		// one keeps it literal.
		var quoted strings.Builder
		for _, r := range dir {
			if strings.ContainsRune("'\u2018\u2019\u201a\u201b", r) {
				quoted.WriteRune(r)
			}
			quoted.WriteRune(r)
		}
		return "Set-Location -LiteralPath '" + quoted.String() + "'; if ($?) { " + command + " }"
	}
	return "cd '" + strings.ReplaceAll(dir, "'", `'\''`) + "' && " + command
}

// deepLinks registers the link handler once a chat has sent to the backend,
// so a chat closed before its first message, such as at the login screen,
// does not register.
type deepLinks struct {
	register func(context.Context) error
	// ctx ends registration when the chat ends; report cancels it.
	ctx    context.Context
	cancel context.CancelFunc
	// once runs registration, or, once report took it first, nothing.
	once sync.Once
	done chan error // holds the one registration result
}

// newDeepLinks returns nil when registration is off. Prerelease and
// development builds never register: a development build is often a go run
// binary that is deleted when it exits.
func newDeepLinks(ctx context.Context, disabled bool, build string, register func(context.Context) error) *deepLinks {
	if disabled || !version.IsStable(build) {
		return nil
	}
	ctx, cancel := context.WithCancel(ctx)
	return &deepLinks{register: register, ctx: ctx, cancel: cancel, done: make(chan error, 1)}
}

// watch registers once engine first hears from the backend.
func (d *deepLinks) watch(engine *agent.Engine) {
	events, unsubscribe := engine.Subscribe()
	go func() {
		sent := sentToBackend(events)
		unsubscribe()
		if sent {
			d.once.Do(func() { d.done <- d.register(d.ctx) })
		}
	}()
}

// sentToBackend reports whether an event of a backend round arrives before
// events closes.
func sentToBackend(events <-chan agent.Event) bool {
	for ev := range events {
		if ev.Round > 0 {
			return true
		}
	}
	return false
}

// report ends registration and prints its failure. A failure is recorded as
// reported once registration returns it, so report waits for a registration
// still running rather than lose its result; cancellation keeps that wait
// short, and the next chat retries what it cut off. Registration never starts
// after report: once does not run it after report's empty call.
func (d *deepLinks) report(w io.Writer) error {
	d.cancel()
	d.once.Do(func() {})
	select {
	case err := <-d.done:
		if err == nil {
			return nil
		}
		_, writeErr := fmt.Fprintf(w, "Could not register datadog-bits-cli:// links: %v\nSet BITS_NO_DEEP_LINK_REGISTRATION=1 to stop registering them.\n", err)
		return writeErr
	default:
		return nil
	}
}

func startupModel(ctx context.Context, opts ChatOptions, local *localResources, upgrade *update.Offer, links *deepLinks) (*tui.Model, error) {
	return startupModelWithStore(ctx, opts, auth.DefaultStore(), local, upgrade, links)
}

// startupModelWithStore watches every engine it builds with links, unless
// links is nil.
// /cd changes local to the new directory, so the caller closes the workspace
// the chat ended in.
func startupModelWithStore(ctx context.Context, opts ChatOptions, store auth.CredentialStore, local *localResources, upgrade *update.Offer, links *deepLinks) (*tui.Model, error) {
	toolUI := tools.NewUI()
	toolSetOn := func(l localResources) (*agent.ToolSet, error) {
		return agent.NewToolSet(append(l.tools(), tools.NewAskUserQuestionTool(toolUI), tools.NewHandoffTool())...)
	}
	toolSet, err := toolSetOn(*local)
	if err != nil {
		return nil, err
	}
	if local.workspace != nil {
		// Resolved once, so /cd keeps the directories the flags named at
		// startup rather than resolving them again in each new directory.
		if opts.SkillPaths, err = env.SkillDirs(local.workspace.Path(), opts.SkillPaths); err != nil {
			return nil, fmt.Errorf("--skill: %w", err)
		}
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
		PrepareDirectory: func(dir string) (func(*agent.Engine) (tui.Directory, error), error) {
			return local.prepareDirectory(ctx, dir, opts.SkillPaths, toolSetOn)
		},
		Upgrade:       upgrade,
		InitialPrompt: opts.InitialPrompt,
		Logout: func(logoutCtx context.Context) (bool, error, error) {
			return auth.Logout(logoutCtx, store, nil)
		},
	}
	// An engine lives as long as the chat: runChat cancels ctx on every exit
	// path, including logout and errors, which closes it.
	bound := func(engine *agent.Engine, err error) (*agent.Engine, error) {
		if err != nil {
			return engine, err
		}
		context.AfterFunc(ctx, engine.Close)
		if links != nil {
			links.watch(engine)
		}
		return engine, nil
	}
	opts.reconnect = true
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
