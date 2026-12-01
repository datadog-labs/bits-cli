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

// disableLocalAccessFlag makes a session reach only Datadog. It is fixed at
// startup, unlike the permissions mode, which only decides whether gated calls
// run, Datadog ones included.
const disableLocalAccessFlag = "disable-local-access"

// disableLocalAccessUsage describes the flag, which bits and bits run take.
const disableLocalAccessUsage = "use only Datadog: no local files, commands, instructions, or skills"

// validateLocalAccess rejects flags that need local access when it is
// disabled, rather than silently ignoring them.
func validateLocalAccess(opts ChatOptions) error {
	if opts.DisableLocalAccess && len(opts.SkillPaths) > 0 {
		return fmt.Errorf("--skill cannot be used with --%s", disableLocalAccessFlag)
	}
	return nil
}

// localResources is what one session uses on this machine. The zero value,
// without local access, holds nothing: no workspace, commands, or tools.
type localResources struct {
	workspace *workspace.Workspace
	commands  *exectool.ExecService
}

// openLocal opens dir as the workspace unless local access is disabled. The
// caller closes the result.
func openLocal(disabled bool, dir string) (localResources, error) {
	if disabled {
		return localResources{}, nil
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
