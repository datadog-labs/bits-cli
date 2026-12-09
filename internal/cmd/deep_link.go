package cmd

import (
	"fmt"
	"io"
	"os"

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
	return withEnvironment(ChatOptions{
		AuthMode:        auth.ModeAuto,
		Org:             org,
		OrgExplicit:     orgExplicit,
		PinDefaultOrg:   pinDefault,
		PermissionsMode: agent.ModeManual,
		ConversationID:  link.Conversation,
	}), nil
}
