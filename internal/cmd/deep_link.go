package cmd

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/auth"
	"github.com/datadog-labs/bits-cli/internal/deeplink"
	"github.com/datadog-labs/bits-cli/internal/tui/chat"
	"github.com/datadog-labs/bits-cli/internal/tui/escape"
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
			*invoked = true
			notice, err := enterLinkDirectory(link)
			if err != nil {
				return err
			}
			opts := deepLinkOptions(link)
			opts.StartupNotice = notice
			return runChat(command.Context(), opts, stdout, stderr)
		},
	}
}

// errNotDirectory reports a link folder that exists but is not a directory.
var errNotDirectory = errors.New("not a directory")

// enterLinkDirectory changes to the link's folder, else to a local clone of
// its repo, else to home, rather than wherever the launcher happened to
// start. The notice tells the user which folder the session runs in; err
// means home failed too.
func enterLinkDirectory(link deeplink.Link) (chat.Notice, error) {
	var problems []string
	var errs []error
	if link.Cwd != "" {
		dir, err := enterDirectory(link.Cwd)
		if err == nil {
			return chat.Notice{Level: chat.NoticeInfo, Text: fmt.Sprintf("Opened %s from a link.", escape.SingleLine(dir))}, nil
		}
		problems = append(problems, fmt.Sprintf("Could not open %s (%s).", escape.SingleLine(link.Cwd), directoryProblem(err)))
		errs = append(errs, err)
	}
	if link.Repo != "" {
		dir, err := enterClone(link.Repo)
		if dir != "" {
			opened := fmt.Sprintf("Opened %s (%s) from a link.", escape.SingleLine(dir), link.Repo)
			if len(problems) == 0 {
				return chat.Notice{Level: chat.NoticeInfo, Text: opened}, nil
			}
			return chat.Notice{Level: chat.NoticeWarn, Text: strings.Join(append(problems, opened), " "), Err: errors.Join(errs...)}, nil
		}
		problems = append(problems, fmt.Sprintf("No local clone of %s found.", link.Repo))
		errs = append(errs, err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return chat.Notice{}, err
	}
	if _, err := enterDirectory(home); err != nil {
		return chat.Notice{}, fmt.Errorf("open home directory: %w", err)
	}
	if len(problems) == 0 {
		return chat.Notice{}, nil
	}
	problems = append(problems, "This session runs in your home folder.")
	return chat.Notice{Level: chat.NoticeWarn, Text: strings.Join(problems, " "), Err: errors.Join(errs...)}, nil
}

// enterClone changes to the first recorded clone of repo that is still a
// usable folder and returns it; "" means none was.
func enterClone(repo string) (string, error) {
	paths, err := deeplink.Clones(repo)
	if err != nil {
		return "", err
	}
	var errs []error
	for _, path := range paths {
		dir, err := enterDirectory(path)
		if err == nil {
			return dir, nil
		}
		errs = append(errs, err)
	}
	return "", errors.Join(errs...)
}

// enterDirectory resolves symlinks first so the header and tools name the
// folder the session really runs in, and proves it is a readable directory
// before changing to it. It returns the resolved path.
func enterDirectory(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	// Stat before opening: opening a FIFO blocks until a writer appears, and
	// opening a device can have side effects.
	// NOTE: a folder swapped for a FIFO between Stat and Open still blocks;
	// that needs local write access, which already outranks a link.
	info, err := os.Stat(resolved)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errNotDirectory
	}
	f, err := os.Open(resolved)
	if err != nil {
		return "", err
	}
	_, err = f.ReadDir(1)
	if errors.Is(err, io.EOF) {
		err = nil
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return "", err
	}
	if err := os.Chdir(resolved); err != nil {
		return "", err
	}
	return resolved, nil
}

// directoryProblem names why a link folder failed in a few fixed words, since
// OS errors repeat the path and vary by platform.
func directoryProblem(err error) string {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "not found"
	case errors.Is(err, errNotDirectory), errors.Is(err, syscall.ENOTDIR):
		return "not a folder"
	default:
		return "not readable"
	}
}

func deepLinkOptions(link deeplink.Link) ChatOptions {
	return withEnvironment(ChatOptions{
		AuthMode:        auth.ModeAuto,
		PermissionsMode: agent.ModeManual,
		ConversationID:  link.Conversation,
	})
}
