package cmd

import (
	"fmt"
	"io"
	"os"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/auth"
	"github.com/datadog-labs/bits-cli/internal/deeplink"
	"github.com/datadog-labs/bits-cli/internal/tui/editor"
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
			// A draft the composer cannot hold at any width would wait
			// forever for one.
			if !editor.Holds(link.DraftPrompt) {
				return deeplink.ErrInvalidPrompt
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
			return runChat(command.Context(), deepLinkOptions(link), stdout, stderr)
		},
	}
}

func deepLinkOptions(link deeplink.Link) ChatOptions {
	return withEnvironment(ChatOptions{
		AuthMode:        auth.ModeAuto,
		PermissionsMode: agent.ModeManual,
		ConversationID:  link.Conversation,
		ExternalPrompt:  link.DraftPrompt,
	})
}
