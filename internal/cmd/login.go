package cmd

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/datadog-labs/bits-cli/internal/auth"
	"github.com/datadog-labs/bits-cli/internal/tui/escape"
	"github.com/spf13/cobra"
)

// LoginOptions carries the user-supplied login flags resolved by the command
// tree before dispatch.
type LoginOptions struct {
	Site     string
	ClientID string
	Org      string
}

// LogoutOptions carries the user-supplied logout flags resolved by the command
// tree before dispatch.
type LogoutOptions struct {
	Org string
}

func newLoginCommand(invoked *bool, stderr io.Writer) *cobra.Command {
	opts := LoginOptions{Site: auth.DefaultSite}
	command := &cobra.Command{
		Use:   "login",
		Short: "Sign in to Datadog",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			org, _, _, err := resolveOrgFlag(opts.Org, command.Flags().Changed("org"))
			if err != nil {
				return err
			}
			opts.Org = org
			*invoked = true
			return runLogin(command.Context(), opts, stderr)
		},
	}
	command.Flags().StringVar(&opts.Site, "site", opts.Site, "Datadog site URL or hostname")
	command.Flags().StringVar(&opts.ClientID, "client-id", opts.ClientID, "OAuth client ID override")
	command.Flags().StringVar(&opts.Org, "org", "", orgFlagUsage)
	return command
}

func newLogoutCommand(invoked *bool, stderr io.Writer) *cobra.Command {
	var opts LogoutOptions
	command := &cobra.Command{
		Use:   "logout",
		Short: "Sign out of Datadog",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, _ []string) error {
			org, _, _, err := resolveOrgFlag(opts.Org, command.Flags().Changed("org"))
			if err != nil {
				return err
			}
			opts.Org = org
			*invoked = true
			return runLogout(command.Context(), opts, stderr)
		},
	}
	command.Flags().StringVar(&opts.Org, "org", "", orgFlagUsage)
	return command
}

func runLogin(ctx context.Context, opts LoginOptions, stderr io.Writer) error {
	store, err := auth.StoreFor(opts.Org)
	if err != nil {
		return err
	}
	org := store.Org()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	callbacks := make(chan string)
	readCallbackURLs(ctx, os.Stdin, callbacks)
	session, err := auth.Login(ctx, auth.LoginOptions{
		Site:         opts.Site,
		ClientID:     opts.ClientID,
		CallbackURLs: callbacks,
		OnBrowserOpen: func(_ string, openErr error) {
			if openErr != nil {
				return
			}
			_, _ = fmt.Fprintln(stderr, "\nOpen the sign-in link above in a browser on your computer.\nAfter signing in, if the final page can’t open, copy its full address\nfrom your browser’s address bar and paste it here, then press Enter:")
		},
		Store: store,
		Out:   stderr,
	})
	if err != nil {
		return err
	}

	origin := session.WebOrigin
	if origin == "" {
		origin = session.Site
	}
	origin = escape.SingleLine(origin)
	if !auth.IsDefaultOrg(org) {
		_, err = fmt.Fprintf(stderr, "Logged in to %s (org: %s).\n", origin, org)
		return err
	}
	_, err = fmt.Fprintf(stderr, "Logged in to %s.\n", origin)
	return err
}

func runLogout(ctx context.Context, opts LogoutOptions, stderr io.Writer) error {
	logoutCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	store, err := auth.StoreFor(opts.Org)
	if err != nil {
		return err
	}
	return runLogoutStore(logoutCtx, store, stderr)
}

func runLogoutStore(ctx context.Context, store auth.Store, stderr io.Writer) error {
	org := store.Org()
	hadSession, revokeErr, err := auth.Logout(ctx, store, nil)
	if err != nil {
		return err
	}
	if !hadSession {
		if auth.IsDefaultOrg(org) {
			_, err = fmt.Fprintln(stderr, "No Bits CLI OAuth session is stored.")
			return err
		}
		_, err = fmt.Fprintf(stderr, "No Bits CLI OAuth session is stored for org %q.\n", org)
		return err
	}
	if revokeErr != nil {
		if auth.IsDefaultOrg(org) {
			_, err = fmt.Fprintf(stderr, "Logged out locally; remote token revocation failed: %v\n", revokeErr)
			return err
		}
		_, err = fmt.Fprintf(stderr, "Logged out of org %q locally; remote token revocation failed: %v\n", org, revokeErr)
		return err
	}
	if auth.IsDefaultOrg(org) {
		_, err = fmt.Fprintln(stderr, "Logged out.")
		return err
	}
	_, err = fmt.Fprintf(stderr, "Logged out of org %q.\n", org)
	return err
}

// readCallbackURLs reads lines without changing the terminal's input mode.
// Cancellation stops delivery, but a pending stdin read can remain blocked until
// more input arrives or the standalone login command exits. Stdin stays open.
func readCallbackURLs(ctx context.Context, in io.Reader, urls chan<- string) {
	go func() {
		defer close(urls)
		scanner := bufio.NewScanner(in)
		for ctx.Err() == nil && scanner.Scan() {
			if ctx.Err() != nil {
				return
			}
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}
			select {
			case urls <- line:
			case <-ctx.Done():
				return
			}
		}
	}()
}
