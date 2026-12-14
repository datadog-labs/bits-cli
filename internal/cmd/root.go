// Package cmd owns the Bits command tree and its interactive and headless runs.
package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/auth"
	"github.com/datadog-labs/bits-cli/internal/version"
	"github.com/spf13/cobra"
)

// ChatOptions carries the user-supplied root command flags resolved before
// chat starts.
type ChatOptions struct {
	SkillPaths         []string
	ConversationID     string
	Model              string
	InferenceMode      string
	AuthMode           auth.Mode
	Org                string
	OrgExplicit        bool
	NoInteractiveLogin bool
	Site               string
	PermissionsMode    agent.PermissionsMode
	// DisableLocalAccess opens no workspace, so the session reaches only Datadog.
	DisableLocalAccess     bool
	NoUpdateCheck          bool
	NoDeepLinkRegistration bool
	InitialPrompt          string
	// ExternalPrompt was written outside Bits, such as by a deep link. The user
	// did not write it, so it only fills the composer, under a warning, and is
	// sent as text when they press Enter.
	ExternalPrompt string
	// reconnect follows a turn whose response stream broke, as the TUI
	// does; a headless run fails instead.
	reconnect bool
}

// Execute builds a fresh command tree for args and runs it with ctx, writing
// output to stdout and stderr. A new tree per call keeps parsing state isolated.
func Execute(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	invoked := false
	root := newRootCommand(&invoked, stdout, stderr)
	if args == nil {
		args = []string{}
	}
	// Explorer starts the link handler for links opened from Run or File
	// Explorer, and cobra refuses to run a command Explorer started. A
	// double-clicked bits keeps cobra's message.
	//
	// NOTE: the mousetrap text is global, so this assumes one Execute at a
	// time, as in main and the tests.
	if len(args) > 0 && args[0] == "deep-link" {
		defer func(text string) { cobra.MousetrapHelpText = text }(cobra.MousetrapHelpText)
		cobra.MousetrapHelpText = ""
	}
	root.SetArgs(args)
	root.SetOut(stdout)
	root.SetErr(stderr)
	err := root.ExecuteContext(ctx)
	if err != nil && !invoked {
		return &ExitError{Code: ExitUsage, Err: err}
	}
	return err
}

func newRootCommand(invoked *bool, stdout, stderr io.Writer) *cobra.Command {
	opts := ChatOptions{AuthMode: auth.ModeAuto, PermissionsMode: agent.ModeManual}
	var authMode string
	var permissionsMode string
	var turbo bool
	root := &cobra.Command{
		Use:           "bits [prompt]",
		Short:         "Datadog Assistant in your terminal",
		Example:       `  bits "why is checkout latency up?"`,
		SilenceErrors: true,
		SilenceUsage:  true,
		Version:       version.Build(),
		Args:          promptArgs,
		RunE: func(command *cobra.Command, args []string) error {
			if len(args) == 1 {
				opts.InitialPrompt = args[0]
			}
			mode, err := parseAuthenticationMode(authMode)
			if err != nil {
				return err
			}
			permissions, err := parsePermissionsMode(permissionsMode)
			if err != nil {
				return err
			}
			org, orgExplicit, err := validateOrgSelection(mode, opts.Org, command.Flags().Changed("org"))
			if err != nil {
				return err
			}
			site, err := resolveSiteSelection(mode, opts.Site, command.Flags().Changed("site"), org)
			if err != nil {
				return err
			}
			opts.Site = site
			if err := validateLocalAccess(opts); err != nil {
				return err
			}
			opts.AuthMode = mode
			opts.Org = org
			opts.OrgExplicit = orgExplicit
			opts.PermissionsMode = permissions
			opts = withEnvironment(opts)
			if turbo {
				opts.InferenceMode = assistant.InferenceModeFast
			}
			*invoked = true
			return runChat(command.Context(), opts, stdout, stderr)
		},
	}
	root.CompletionOptions.DisableDefaultCmd = true
	root.SetFlagErrorFunc(func(command *cobra.Command, err error) error {
		return fmt.Errorf("%w\nRun '%s --help' for usage", err, command.CommandPath())
	})
	root.Flags().StringArrayVar(&opts.SkillPaths, "skill", nil, "additional skill directory to discover (repeatable)")
	root.Flags().StringVar(&authMode, "auth", string(auth.ModeAuto), "authentication mode: auto or api-key")
	root.Flags().StringVar(&opts.Org, "org", "", orgFlagUsage)
	root.Flags().StringVar(&permissionsMode, "permissions", string(agent.ModeManual), "permissions mode: manual or skip-permissions")
	root.Flags().BoolVar(&opts.DisableLocalAccess, disableLocalAccessFlag, false, disableLocalAccessUsage)
	root.Flags().BoolVar(&turbo, "turbo", false, "start in turbo mode: faster responses that cost more")
	root.Flags().StringVar(&opts.Site, "site", "", "Datadog API site for api-key authentication")
	root.Flags().StringVar(
		&opts.ConversationID,
		"conversation",
		"",
		"resume an existing conversation by ID or Datadog link",
	)
	root.AddCommand(newRunCommand(invoked, stdout), newACPCommand(invoked, stdout, stderr), newLoginCommand(invoked, stderr), newLogoutCommand(invoked, stderr), newAuthCommand(invoked, stdout), newUpdateCommand(invoked, stdout, stderr), newDeepLinkCommand(invoked, stdout, stderr))
	return root
}

// withEnvironment applies the environment settings every chat reads.
func withEnvironment(opts ChatOptions) ChatOptions {
	if model, ok := os.LookupEnv("BITS_ASSISTANT_MODEL"); ok {
		opts.Model = model
	}
	if inferenceMode, ok := os.LookupEnv("BITS_ASSISTANT_INFERENCE_MODE"); ok {
		opts.InferenceMode = inferenceMode
	}
	opts.NoUpdateCheck = os.Getenv("BITS_NO_UPDATE_CHECK") == "1"
	// Deep links are opt-in until the feature is complete: set
	// BITS_NO_DEEP_LINK_REGISTRATION=0 to register.
	opts.NoDeepLinkRegistration = os.Getenv("BITS_NO_DEEP_LINK_REGISTRATION") != "0"
	return opts
}

// promptArgs accepts one quoted prompt. Setting Args turns off Cobra's
// unknown-command check, so a lone unknown word is a prompt.
func promptArgs(_ *cobra.Command, args []string) error {
	if len(args) > 1 {
		return fmt.Errorf("bits takes a single prompt; quote it: bits %q", strings.Join(args, " "))
	}
	return nil
}

func resolveSiteSelection(mode auth.Mode, raw string, siteChanged bool, org string) (string, error) {
	siteSet := siteChanged && strings.TrimSpace(raw) != ""
	switch {
	case mode == auth.ModeAPIKey && !siteSet:
		return "", fmt.Errorf("--auth %s requires --site", auth.ModeAPIKey)
	case mode == auth.ModeAuto && siteChanged:
		return "", fmt.Errorf("--site requires --auth %s; use `%s --site` for OAuth", auth.ModeAPIKey, auth.LoginCommand(org))
	case mode == auth.ModeAPIKey:
		return auth.NormalizeAPISite(raw)
	}
	return "", nil
}

func parseAuthenticationMode(raw string) (auth.Mode, error) {
	mode := auth.Mode(raw)
	switch mode {
	case auth.ModeAuto, auth.ModeAPIKey:
		return mode, nil
	default:
		return "", fmt.Errorf("invalid authentication mode %q; expected auto or api-key", raw)
	}
}

func parsePermissionsMode(raw string) (agent.PermissionsMode, error) {
	mode := agent.PermissionsMode(raw)
	switch mode {
	case agent.ModeManual, agent.ModeSkipPermissions:
		return mode, nil
	default:
		return "", fmt.Errorf("invalid permissions mode %q; expected manual or skip-permissions", raw)
	}
}
