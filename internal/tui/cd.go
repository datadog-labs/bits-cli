package tui

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/tui/chat"
	"github.com/datadog-labs/bits-cli/internal/tui/escape"
)

// cd runs /cd: without an argument it shows the working directory, otherwise
// it moves the session to the directory named. The target is checked before
// anything changes, so a failed /cd leaves the workspace, tools, and
// transcript as they were. The model sees the new directory in the
// environment context of its next turn.
func (m *Model) cd(argument string) tea.Cmd {
	if m.workspace == nil || m.changeDirectory == nil || m.engine == nil {
		return m.postNotice(notice(chat.NoticeWarn, nil, "This session has no local access, so it has no working directory."))
	}
	if argument == "" {
		return m.postNotice(notice(chat.NoticeInfo, nil, "Current directory: %s", escape.Inline(m.workspaceDisplayPath)))
	}
	target, err := resolveDirectory(m.workspace.Path(), argument)
	if err == nil && target == m.workspace.Path() {
		return m.postNotice(notice(chat.NoticeInfo, nil, "Already in %s.", escape.Inline(m.workspaceDisplayPath)))
	}
	if err == nil {
		ws, tools, changeErr := m.changeDirectory(m.engine, target)
		if changeErr == nil {
			closeSearch, left := m.stopCompletionSearches(), m.workspace
			m.workspace, m.workspaceDisplayPath, m.tools = ws, ws.DisplayPath(), tools
			m.workspacesLeft = append(m.workspacesLeft, left.Path())
			m.list.SetLinks(m.links())
			// The workspace left is closed once its file search and any
			// canceled file call still running have stopped, so Windows can
			// rename or delete the directory before Bits exits.
			release := func() tea.Msg {
				if closeSearch != nil {
					closeSearch()
				}
				_ = left.CloseWhenIdle()
				return fileSearchClosedMsg{}
			}
			return tea.Batch(release, m.postNotice(notice(chat.NoticeInfo, nil, "Changed directory to %s.", escape.Inline(m.workspaceDisplayPath))))
		}
		err = changeErr
	}
	if errors.Is(err, agent.ErrOperationActive) {
		return m.postNotice(notice(chat.NoticeWarn, nil, "Wait for the current operation to finish before using /cd."))
	}
	return m.postNotice(notice(chat.NoticeError, err, "Cannot change directory to %s: %s", escape.Inline(argument), escape.Inline(err.Error())))
}

// resolveDirectory resolves a /cd argument: an absolute path as given, a
// leading ~ in the home directory, anything else relative to base. One pair
// of surrounding quotes is dropped, so a pasted "My Dir" works. The result
// must be a directory the user can list.
func resolveDirectory(base, argument string) (string, error) {
	path := argument
	if len(path) >= 2 && (path[0] == '"' || path[0] == '\'') && path[len(path)-1] == path[0] {
		path = path[1 : len(path)-1]
	}
	if path == "~" || strings.HasPrefix(path, "~/") || strings.HasPrefix(path, "~"+string(filepath.Separator)) {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("cannot expand ~: %w", err)
		}
		path = home + path[1:]
	}
	if !filepath.IsAbs(path) {
		if path != "" && os.IsPathSeparator(path[0]) && filepath.VolumeName(path) == "" {
			path = filepath.VolumeName(base) + path // \dir on Windows: the workspace's drive
		} else {
			path = base + string(filepath.Separator) + path
		}
	}
	err := parentsExist(path)
	path = filepath.Clean(path)
	var info fs.FileInfo
	if err == nil {
		info, err = os.Stat(path)
	}
	if err == nil && !info.IsDir() {
		return "", errors.New("not a directory")
	}
	if err == nil {
		err = listable(path)
	}
	switch {
	case err == nil:
		return path, nil
	case errors.Is(err, fs.ErrNotExist):
		return "", errors.New("no such directory")
	case errors.Is(err, fs.ErrPermission):
		return "", errors.New("permission denied")
	default:
		return "", err
	}
}

// parentsExist checks that each directory a .. in the absolute path steps
// out of exists, as cd in a shell does. Cleaning the path, and Windows when
// it opens one, drop missing/.. without looking.
func parentsExist(path string) error {
	prefix := filepath.VolumeName(path)
	rest := path[len(prefix):]
	if rest != "" && os.IsPathSeparator(rest[0]) {
		prefix += string(filepath.Separator)
	}
	dir := prefix
	for _, part := range strings.FieldsFunc(rest, func(r rune) bool { return r < utf8.RuneSelf && os.IsPathSeparator(byte(r)) }) {
		if part == ".." {
			info, err := os.Stat(dir)
			if err != nil {
				return err
			}
			if !info.IsDir() {
				return errors.New("not a directory")
			}
		}
		dir = filepath.Join(dir, part)
	}
	return nil
}

// listable reports why the directory at path cannot be listed, if it cannot.
func listable(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	_, err = dir.ReadDir(1)
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return errors.Join(err, dir.Close())
}
