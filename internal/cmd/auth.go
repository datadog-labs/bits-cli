package cmd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/datadog-labs/bits-cli/internal/auth"
	"github.com/datadog-labs/bits-cli/internal/tui/escape"
	"github.com/spf13/cobra"
)

// EnvOrg selects the saved OAuth login session when --org is not passed.
const EnvOrg = "BITS_ORG"

const orgFlagUsage = "named login session (also BITS_ORG)"

func resolveOrgFlag(flagValue string, flagChanged bool) (org string, explicit bool, source string, err error) {
	if flagChanged {
		validated, err := auth.ValidateOrg(flagValue)
		if err != nil {
			return "", false, "", fmt.Errorf("--org: %w", err)
		}
		return validated, true, "flag", nil
	}
	if raw, ok := os.LookupEnv(EnvOrg); ok && raw != "" {
		validated, err := auth.ValidateOrg(raw)
		if err != nil {
			return "", false, "", fmt.Errorf("%s: %w", EnvOrg, err)
		}
		return validated, true, EnvOrg, nil
	}
	return auth.DefaultOrg, false, "", nil
}

func validateOrgSelection(mode auth.Mode, flagValue string, flagChanged bool) (org string, explicit, pinDefault bool, err error) {
	if mode == auth.ModeAPIKey {
		if flagChanged {
			return "", false, false, fmt.Errorf("--org cannot be used with --auth %s", auth.ModeAPIKey)
		}
		return "", false, false, nil
	}
	org, explicit, _, err = resolveOrgFlag(flagValue, flagChanged)
	if err != nil {
		return "", false, false, err
	}
	return org, explicit, shouldPinDefaultOrg(flagChanged), nil
}

// shouldPinDefaultOrg reports whether generated commands for the default OAuth
// slot must include "--org default" to avoid being redirected by BITS_ORG.
//
// NOTE: Human-facing hints (re-auth and resume commands) intentionally omit
// "--org default" when BITS_ORG is unset so single-login users are not shown
// redundant flags. Pasting such a command into a separate shell that exports
// BITS_ORG is an accepted ambient-environment limit. Destructive corrupt-slot
// recovery and machine-invoked ACP login commands always pin "--org".
func shouldPinDefaultOrg(flagChanged bool) bool {
	return flagChanged || os.Getenv(EnvOrg) != ""
}

func newAuthCommand(invoked *bool, stdout io.Writer) *cobra.Command {
	command := &cobra.Command{
		Use:   "auth",
		Short: "Inspect a saved Datadog login",
	}
	command.AddCommand(newAuthStatusCommand(invoked, stdout))
	return command
}

func newAuthStatusCommand(invoked *bool, stdout io.Writer) *cobra.Command {
	var orgFlag string
	command := &cobra.Command{
		Use:   "status",
		Short: "Show status for a saved Datadog login",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			flagChanged := command.Flags().Changed("org")
			org, _, source, err := resolveOrgFlag(orgFlag, flagChanged)
			if err != nil {
				return err
			}
			store, err := auth.StoreFor(org)
			if err != nil {
				return err
			}
			*invoked = true
			return runAuthStatus(org, source, shouldPinDefaultOrg(flagChanged), store, stdout)
		},
	}
	command.Flags().StringVar(&orgFlag, "org", "", orgFlagUsage)
	return command
}

func runAuthStatus(org, source string, pinDefault bool, store auth.Store, stdout io.Writer) error {
	session, location, err := store.LoadWithLocation()
	if err != nil {
		if errors.Is(err, auth.ErrNoSession) {
			return missingOrgError(org, pinDefault)
		}
		if errors.Is(err, auth.ErrSessionCorrupt) {
			return fmt.Errorf("stored Bits login (%s) is unreadable; run `%s`, then `%s`: %w",
				org, auth.LogoutCommand(org, true), auth.LoginCommand(org, true), err)
		}
		return err
	}

	orgLabel := org
	if source == EnvOrg {
		orgLabel += " (from " + EnvOrg + ")"
	}
	siteStatus := ""
	if _, cfgErr := auth.ConfigForSite(session.Site, session.ClientID); cfgErr != nil {
		siteStatus = " (requires matching staging configuration)"
	}

	lines := []string{
		fmt.Sprintf("%-14s %s", "Org:", orgLabel),
		fmt.Sprintf("%-14s %s%s", "Site:", escape.SingleLine(session.Site), siteStatus),
	}
	if webOrigin := escape.SingleLine(session.WebOrigin); webOrigin != "" {
		lines = append(lines, fmt.Sprintf("%-14s %s", "Web origin:", webOrigin))
	}
	if ddOrg := formatDatadogOrg(session.OrgName, session.OrgUUID); ddOrg != "" {
		lines = append(lines, fmt.Sprintf("%-14s %s", "Datadog org:", ddOrg))
	}
	lines = append(lines,
		fmt.Sprintf("%-14s %s", "Token status:", formatTokenStatus(session, time.Now())),
		fmt.Sprintf("%-14s %s", "Storage:", location),
	)
	_, err = fmt.Fprintln(stdout, strings.Join(lines, "\n"))
	return err
}

func formatDatadogOrg(name, uuid string) string {
	cleanName := escape.SingleLine(name)
	cleanUUID := escape.SingleLine(uuid)
	switch {
	case cleanName != "" && cleanUUID != "":
		return fmt.Sprintf("%s (%s)", cleanName, cleanUUID)
	case cleanName != "":
		return cleanName
	default:
		return cleanUUID
	}
}

func missingOrgError(org string, pinDefault bool) error {
	loginCmd := auth.LoginCommand(org, pinDefault)
	if auth.IsDefaultOrg(org) {
		return fmt.Errorf("no saved Bits CLI login; run `%s`", loginCmd)
	}
	return fmt.Errorf("no saved login named %q; run `%s` to sign in", org, loginCmd)
}

func formatTokenStatus(session auth.Session, now time.Time) string {
	if !session.NeedsRefresh(now) {
		return fmt.Sprintf("valid (expires in %s)", formatRemaining(session.Expiry.Sub(now)))
	}
	if session.Expiry.IsZero() {
		if session.RefreshToken != "" {
			return "unknown expiry (refresh available)"
		}
		return "unknown expiry (re-login required)"
	}
	if remaining := session.Expiry.Sub(now); remaining > 0 {
		if session.RefreshToken != "" {
			return fmt.Sprintf("expiring soon (expires in %s, refresh available)", formatRemaining(remaining))
		}
		return fmt.Sprintf("expiring soon (expires in %s, re-login required)", formatRemaining(remaining))
	}
	if session.RefreshToken != "" {
		return "expired (refresh available)"
	}
	return "expired (re-login required)"
}

func formatRemaining(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", max(1, int(d.Seconds())))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	hours := int(d.Hours())
	mins := int(d.Minutes()) % 60
	if mins == 0 {
		return fmt.Sprintf("%dh", hours)
	}
	return fmt.Sprintf("%dh%dm", hours, mins)
}
