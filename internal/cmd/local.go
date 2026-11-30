package cmd

import (
	"errors"
	"fmt"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/tools"
	exectool "github.com/datadog-labs/bits-cli/internal/tools/exec"
	"github.com/datadog-labs/bits-cli/internal/tui"
	"github.com/datadog-labs/bits-cli/internal/workspace"
)

// LocalAccess selects what a session may reach on this machine. It is fixed
// at startup, unlike the permissions mode, which only decides whether gated
// calls run, Datadog ones included.
type LocalAccess string

const (
	// LocalAccessOn opens the working directory as the workspace: file and
	// command tools, project instructions, skills, and environment context.
	LocalAccessOn LocalAccess = "on"
	// LocalAccessOff opens nothing on the machine, so the assistant reaches
	// only Datadog. Images the user attaches are still sent.
	LocalAccessOff LocalAccess = "off"
)

// localAccessUsage describes --local-access, which bits and bits run take.
const localAccessUsage = "local access: on, or off for Datadog only (no local files, commands, instructions, or skills)"

func parseLocalAccess(raw string) (LocalAccess, error) {
	access := LocalAccess(raw)
	switch access {
	case LocalAccessOn, LocalAccessOff:
		return access, nil
	default:
		return "", fmt.Errorf("invalid local access %q; expected on or off", raw)
	}
}

// validateLocalAccess rejects flags that need local access when it is off,
// rather than silently ignoring them.
func validateLocalAccess(opts ChatOptions) error {
	if opts.LocalAccess == LocalAccessOff && len(opts.SkillPaths) > 0 {
		return fmt.Errorf("--skill requires --local-access %s", LocalAccessOn)
	}
	return nil
}

// localResources is what one session uses on this machine. The zero value, for
// LocalAccessOff, holds nothing: no workspace, commands, or tools.
type localResources struct {
	workspace *workspace.Workspace
	commands  *exectool.ExecService
}

// openLocal opens dir as the workspace when access allows it. The caller
// closes the result.
func openLocal(access LocalAccess, dir string) (localResources, error) {
	switch access {
	case LocalAccessOff:
		return localResources{}, nil
	case LocalAccessOn:
	}
	ws, err := workspace.Open(dir)
	if err != nil {
		return localResources{}, err
	}
	commands, err := newExecService(ws)
	if err != nil {
		return localResources{}, errors.Join(err, ws.Close())
	}
	return localResources{workspace: ws, commands: commands}, nil
}

// tools returns the file and command tools, none without a workspace.
func (l localResources) tools() []agent.Tool {
	if l.workspace == nil {
		return nil
	}
	return tools.NewClientTools(l.workspace, l.commands)
}

// backgroundCommands returns the commands the chat shows, or a nil
// interface without them: a nil *ExecService would not compare equal to nil.
func (l localResources) backgroundCommands() tui.Commands {
	if l.commands == nil {
		return nil
	}
	return l.commands
}

// Close stops the commands still running, then closes the workspace.
func (l localResources) Close() error {
	if l.workspace == nil {
		return nil
	}
	l.commands.Close()
	return l.workspace.Close()
}
