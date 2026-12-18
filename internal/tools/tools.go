package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"

	"github.com/datadog-labs/bits-cli/internal/agent"
	exectool "github.com/datadog-labs/bits-cli/internal/tools/exec"
	"github.com/datadog-labs/bits-cli/internal/tools/spec"
	"github.com/datadog-labs/bits-cli/internal/workspace"
)

// approvalKeyWorkspaceRead is the shared approval key used by the read-only
// editor tools, so a single allow-session decision covers read_file,
// list_files, and grep_files for the lifetime of the session.
const approvalKeyWorkspaceRead = "workspace_read"

// approvalKeyWorkspaceWrite is the shared approval key used by the mutating
// editor tools, so a single allow-session decision covers write_file and
// edit_file across the whole workspace for the lifetime of the session.
const approvalKeyWorkspaceWrite = "workspace_write"

// NewEditorTools returns the editor tools for workspace: the read-only
// read_file, list_files, and grep_files, plus the mutating write_file and
// edit_file.
//
// The three read-only tools share one approval key; the two mutating tools
// share another. A single allow-session decision on either key covers all
// tools in that group for the workspace. Mutations are serialized through
// the process's one locker.
func NewEditorTools(ws *workspace.Workspace) []agent.Tool {
	root := ws.Path()
	r := ws.OSRoot()
	fsys := ws.FS()
	editorTools := []agent.Tool{
		newReadFileTool(fsys, root),
		newListFilesTool(fsys, root),
		newGrepFilesTool(fsys, root),
		newWriteFileTool(r, root, processMutations),
		newEditFileTool(r, root, processMutations),
	}
	for i := range editorTools {
		handler := editorTools[i].Handler
		editorTools[i].Handler = func(ctx context.Context, call agent.ToolCall) (agent.ToolResult, error) {
			release, err := ws.Hold()
			if err != nil {
				return agent.ToolResult{}, err
			}
			defer release()
			return handler(ctx, call)
		}
	}
	return editorTools
}

// NewClientTools returns every local tool available on the current platform.
// The editor tools are available everywhere. Linux, macOS, and Windows
// additionally get the deliberately unsandboxed command tools, which run
// commands on the given service; the caller closes it to stop those still
// running.
func NewClientTools(ws *workspace.Workspace, commands *exectool.ExecService) []agent.Tool {
	clientTools := NewEditorTools(ws)
	return append(clientTools, platformExecTools(ws, commands)...)
}

// errorResult builds an error ToolResult with a formatted output message.
func errorResult(format string, args ...any) agent.ToolResult {
	return agent.ToolResult{IsError: true, Output: fmt.Sprintf(format, args...)}
}

// unfollowedLink returns the target of name when name is a link the workspace
// cannot follow: os.Root follows only links with a relative target inside the
// workspace, and every Windows junction has an absolute target.
func unfollowedLink(fsys fs.FS, name string) (string, bool) {
	info, err := fs.Lstat(fsys, name)
	if err != nil || info.Mode()&(fs.ModeSymlink|fs.ModeIrregular) == 0 {
		return "", false
	}
	if _, err := fs.Stat(fsys, name); err == nil {
		return "", false
	}
	// An irregular file that is not a link has no target.
	target, err := fs.ReadLink(fsys, name)
	return target, err == nil
}

// pathError explains err from an operation on name. os.Root only says that a
// path escapes when it meets a link it cannot follow, so name that link.
// NOTE: following links with an absolute target, even into the workspace,
// would take a second path resolver beside os.Root; junctions stay unreachable.
func pathError(fsys fs.FS, name string, err error) string {
	prefix := ""
	for part := range strings.SplitSeq(name, "/") {
		prefix = path.Join(prefix, part)
		if target, ok := unfollowedLink(fsys, prefix); ok {
			return fmt.Sprintf("%s links to %s; file tools follow only relative links that stay in the workspace", prefix, target)
		}
	}
	return err.Error()
}

// walkWarning separates a walk that completed without some .gitignore rules,
// which it returns as a note for the output, from a failed walk.
func walkWarning(err error) (string, error) {
	if unread, ok := errors.AsType[*workspace.IgnoreFileError](err); ok {
		return "\n\n[Warning: " + unread.Error() + "]", nil
	}
	return "", err
}

// workspaceReadApproval returns the shared approval policy for the read-only editor tools.
func workspaceReadApproval(root string) agent.ApprovalPolicy {
	return func(call agent.ToolCall) (agent.ApprovalRequirement, bool) {
		return agent.ApprovalRequirement{
			Key: agent.ApprovalKey{Tool: approvalKeyWorkspaceRead, Resource: root},
			Prompt: agent.ApprovalPrompt{
				Title:  workspaceApprovalTitle(call, "Share workspace files?"),
				Detail: "Bits will read files in " + root + " and share the requested content with the assistant",
			},
		}, true
	}
}

// workspaceWriteApproval returns the shared approval policy for the mutating
// editor tools. It gates the whole workspace, not a single path, so one
// allow-session decision authorizes every write_file and edit_file for the
// session.
func workspaceWriteApproval(root string) agent.ApprovalPolicy {
	return func(call agent.ToolCall) (agent.ApprovalRequirement, bool) {
		return agent.ApprovalRequirement{
			Key: agent.ApprovalKey{Tool: approvalKeyWorkspaceWrite, Resource: root},
			Prompt: agent.ApprovalPrompt{
				Title:  workspaceApprovalTitle(call, "Modify workspace files?"),
				Detail: "Bits will create, overwrite, and edit files in " + root,
			},
		}, true
	}
}

// Name the requested target without changing the workspace-wide session grant.
// Handlers still validate the input; malformed requests retain a generic prompt.
func workspaceApprovalTitle(call agent.ToolCall, fallback string) string {
	var args spec.PathInput
	if err := json.Unmarshal([]byte(call.Input), &args); err != nil {
		return fallback
	}
	if args.Path == "" {
		switch call.Name {
		case spec.ListFiles, spec.GrepFiles:
			args.Path = "."
		default:
			return fallback
		}
	}
	switch call.Name {
	case spec.ReadFile:
		return fmt.Sprintf("Read %q?", args.Path)
	case spec.ListFiles:
		return fmt.Sprintf("List files in %q?", args.Path)
	case spec.GrepFiles:
		return fmt.Sprintf("Search files in %q?", args.Path)
	case spec.WriteFile:
		return fmt.Sprintf("Create or overwrite %q?", args.Path)
	case spec.EditFile:
		return fmt.Sprintf("Edit %q?", args.Path)
	default:
		return fallback
	}
}
