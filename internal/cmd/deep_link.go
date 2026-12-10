package cmd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/auth"
	"github.com/datadog-labs/bits-cli/internal/deeplink"
	"github.com/spf13/cobra"
)

// newDeepLinkCommand opens a deep link. It has no flags so a link cannot be
// paired with options that widen what the session may do: permissions stay
// manual.
func newDeepLinkCommand(invoked *bool, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:    "deep-link <url>",
		Short:  "Open a datadog-bits-cli:// link",
		Hidden: true,
		Args:   cobra.ExactArgs(1),
		RunE: func(command *cobra.Command, args []string) error {
			link, err := deeplink.Parse(args[0])
			if err != nil {
				return err
			}
			opts, err := deepLinkOptions(link)
			if err != nil {
				return err
			}
			*invoked = true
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
	org, orgExplicit, pinDefault, err := validateOrgSelection(auth.ModeAuto, "", false)
	if err != nil {
		return ChatOptions{}, err
	}
	if link.OrgUUID != "" || link.Site != "" {
		preferred := ""
		if orgExplicit {
			preferred = org
		}
		resolved, matches, err := auth.ResolveOrgForTarget(link.Site, link.OrgUUID, preferred)
		if err != nil {
			switch {
			case errors.Is(err, auth.ErrAmbiguousOrg):
				return ChatOptions{}, fmt.Errorf("multiple saved logins match this link (%s); run `bits --org <name> --conversation %s`",
					strings.Join(matches, ", "), link.Conversation)
			case errors.Is(err, auth.ErrNoMatchingOrg):
				if link.Site != "" {
					return ChatOptions{}, fmt.Errorf("no saved login matches this Datadog org on %s; run `bits login --org <name> --site %s`",
						link.Site, link.Site)
				}
				return ChatOptions{}, fmt.Errorf("no saved login matches this Datadog org; run `bits login --org <name>`")
			default:
				return ChatOptions{}, err
			}
		}
		org = resolved
		orgExplicit = !auth.IsDefaultOrg(resolved) || pinDefault
	}
	return withEnvironment(ChatOptions{
		AuthMode:        auth.ModeAuto,
		Org:             org,
		OrgExplicit:     orgExplicit,
		PinDefaultOrg:   pinDefault,
		PermissionsMode: agent.ModeManual,
		ConversationID:  link.Conversation,
	}), nil
}
