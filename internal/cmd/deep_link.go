package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/auth"
	"github.com/datadog-labs/bits-cli/internal/deeplink"
	"github.com/datadog-labs/bits-cli/internal/tui/editor"
	loginui "github.com/datadog-labs/bits-cli/internal/tui/login"
	"github.com/spf13/cobra"
)

var deepLinkStdin io.Reader = os.Stdin

// newDeepLinkCommand opens a deep link. It has no flags so a link cannot be
// paired with options that widen what the session may do: permissions stay
// manual.
func newDeepLinkCommand(invoked *bool, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:    "deep-link <url>",
		Short:  "Open a datadog-bits-cli:// link",
		Hidden: true,
		Args:   cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) (err error) {
			defer func() {
				pauseOnTransientConsole(command.Context(), stderr, err)
			}()
			link, err := deeplink.Parse(args[0])
			if err != nil {
				if errors.Is(err, auth.ErrSiteConfiguration) {
					*invoked = true
				}
				return err
			}
			// A draft the composer cannot hold at any width would wait
			// forever for one.
			if !editor.Holds(link.DraftPrompt) {
				return deeplink.ErrInvalidPrompt
			}
			org, orgExplicit, err := validateOrgSelection(auth.ModeAuto, "", false)
			if err != nil {
				return err
			}
			// Mark invoked once link syntax and BITS_ORG are valid so runtime
			// login lookup errors are not misclassified as CLI usage errors.
			*invoked = true
			opts, err := resolveDeepLinkOptions(link, org, orgExplicit)
			if err != nil {
				return err
			}
			// A link carries no directory, so the session opens in home rather
			// than wherever the launcher happened to start.
			home, err := os.UserHomeDir()
			if err != nil {
				return err
			}
			if err := os.Chdir(home); err != nil {
				return fmt.Errorf("open home directory: %w", err)
			}
			return runChat(command.Context(), opts, stdout, stderr)
		},
	}
}

func deepLinkOptions(link deeplink.Link) (ChatOptions, error) {
	org, orgExplicit, err := validateOrgSelection(auth.ModeAuto, "", false)
	if err != nil {
		return ChatOptions{}, err
	}
	return resolveDeepLinkOptions(link, org, orgExplicit)
}

func resolveDeepLinkOptions(link deeplink.Link, org string, orgExplicit bool) (ChatOptions, error) {
	targeted := link.OrgUUID != ""
	if targeted {
		preferred := ""
		if orgExplicit {
			preferred = org
		}
		resolved, matches, err := auth.ResolveOrgByUUID(link.OrgUUID, preferred)
		if err != nil {
			// A link with only a draft opens a new conversation.
			open := "bits --org <name>"
			if link.Conversation != "" {
				open += " --conversation " + link.Conversation
			}
			switch {
			case errors.Is(err, auth.ErrAmbiguousOrg):
				return ChatOptions{}, fmt.Errorf("multiple saved logins match this link (%s); run `%s`",
					strings.Join(matches, ", "), open)
			case errors.Is(err, auth.ErrNoMatchingOrg):
				manualOpen := fmt.Sprintf("If you already have a login for this org, run `%s`.", open)
				if link.Site != "" {
					loginSite := auth.LoginHintSite(link.Site)
					if loginSite == "" {
						loginSite = link.Site
					}
					loginCommand := fmt.Sprintf("bits login --org <name> --site %s", loginSite)
					if _, cfgErr := auth.ConfigForSite(loginSite, ""); cfgErr != nil {
						loginCommand += " --client-id <id>"
					}
					return ChatOptions{}, fmt.Errorf("no saved login matches this Datadog org on %s; run `%s`. %s",
						link.Site, loginCommand, manualOpen)
				}
				return ChatOptions{}, fmt.Errorf("no saved login matches this Datadog org; run `bits login --org <name>`. %s", manualOpen)
			default:
				return ChatOptions{}, err
			}
		}
		org = resolved
		orgExplicit = !auth.IsDefaultOrg(resolved)
	}
	return withEnvironment(ChatOptions{
		AuthMode:           auth.ModeAuto,
		Org:                org,
		OrgExplicit:        orgExplicit,
		NoInteractiveLogin: targeted,
		PermissionsMode:    agent.ModeManual,
		ConversationID:     link.Conversation,
		ExternalPrompt:     link.DraftPrompt,
	}), nil
}

// pauseOnTransientConsole keeps early deep-link errors visible when Windows
// launched bits directly in a console window that closes on process exit.
func pauseOnTransientConsole(ctx context.Context, stderr io.Writer, err error) {
	if err == nil || ctx.Err() != nil || errors.Is(err, loginui.ErrCanceled) || !isTransientConsole() {
		return
	}
	if _, writeErr := fmt.Fprintf(stderr, "bits: %v\n\nPress Enter to close.\n", err); writeErr != nil {
		return
	}
	in := deepLinkStdin
	done := make(chan struct{})
	go func() {
		defer close(done)
		var buf [1]byte
		for {
			n, readErr := in.Read(buf[:])
			if (n > 0 && (buf[0] == '\n' || buf[0] == '\r')) || readErr != nil {
				return
			}
		}
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}
