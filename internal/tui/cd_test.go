package tui

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/agent/env"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tools"
	"github.com/datadog-labs/bits-cli/internal/tui/chat"
	"github.com/datadog-labs/bits-cli/internal/workspace"
)

// contextBackend answers every turn and keeps the environment context each
// request carried.
type contextBackend struct {
	mu       sync.Mutex
	contexts []string
}

func (b *contextBackend) Send(_ context.Context, _ any, opts assistant.SendOptions, emit func(assistant.AssistantResponse) error) (string, error) {
	b.mu.Lock()
	b.contexts = append(b.contexts, opts.CustomUserContext)
	b.mu.Unlock()
	var response assistant.AssistantResponse
	response.Data.Attributes.StructuredMessage = assistant.AssistantMessage("answer", assistant.TextContent("done"))
	return "conversation", emit(response)
}

func (b *contextBackend) last() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.contexts[len(b.contexts)-1]
}

func openTestWorkspace(t *testing.T, dir string) *workspace.Workspace {
	t.Helper()
	ws, err := workspace.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := ws.Close(); err != nil {
			t.Error(err)
		}
	})
	return ws
}

// newCdModel starts a chat in start whose /cd swaps the workspace, editor
// tools, and environment context the way the chat command wires them.
func newCdModel(t *testing.T, backend agent.Backend, start string) *Model {
	t.Helper()
	ws := openTestWorkspace(t, start)
	toolSet, err := agent.NewToolSet(tools.NewEditorTools(ws)...)
	if err != nil {
		t.Fatal(err)
	}
	m := New(Config{
		Engine:    agent.New(backend, agent.Config{UserContext: env.UserContext(ws, "")}),
		Tools:     toolSet,
		Workspace: ws,
		ChangeDirectory: func(engine *agent.Engine, dir string) (*workspace.Workspace, *agent.ToolSet, error) {
			next := openTestWorkspace(t, dir)
			toolSet, err := agent.NewToolSet(tools.NewEditorTools(next)...)
			if err == nil {
				err = engine.SetUserContext(env.UserContext(next, ""))
			}
			return next, toolSet, err
		},
	})
	m.editor.Focus()
	return m
}

func submitInput(t *testing.T, m *Model, input string) chat.Notice {
	t.Helper()
	setConversationInput(m, input)
	_, _ = m.submit()
	drainConversationRemote(t, m)
	return latestNotice(m)
}

func cwdElement(path string) string { return "<cwd>" + path + "</cwd>" }

// isolateHome moves the home directory away from the test's temporary
// directories, which may sit under the real one, so notices show full paths.
func isolateHome(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
}

// The guarantee users rely on: after /cd, the next environment context sent
// to the model names the new directory, the conversation keeps its history,
// and the footer and window title follow.
func TestCdNextTurnCarriesTheNewDirectory(t *testing.T) {
	isolateHome(t)
	start := t.TempDir()
	next := filepath.Join(start, "service")
	if err := os.Mkdir(next, 0o700); err != nil {
		t.Fatal(err)
	}
	backend := &contextBackend{}
	m := newCdModel(t, backend, start)

	submitInput(t, m, "where am I?")
	if got := backend.last(); !strings.Contains(got, cwdElement(start)) {
		t.Fatalf("first context = %q, want cwd %s", got, start)
	}
	oldFile := filepath.Join(start, "main.go")
	oldLink := m.links().Resolve(oldFile)
	if got := submitInput(t, m, "/cd service"); got.Level != chat.NoticeInfo || got.Text != "Changed directory to "+next+"." {
		t.Fatalf("/cd notice = %+v", got)
	}
	submitInput(t, m, "and now?")
	if got := backend.last(); !strings.Contains(got, cwdElement(next)) {
		t.Fatalf("context after /cd = %q, want cwd %s", got, next)
	}
	if prompts := m.state.UserPrompts(); len(prompts) != 2 || prompts[0].Text != "where am I?" {
		t.Fatalf("prompts after /cd = %q, want the earlier history kept", prompts)
	}
	// An absolute link into the directory left still opens that file
	// rather than reading as a Datadog route.
	if got := m.links().Resolve(oldFile); got != oldLink || !strings.HasPrefix(got, "file:") {
		t.Fatalf("link to %s after /cd = %q, want %q", oldFile, got, oldLink)
	}
	if footer := m.workspaceLabel(); footer != next {
		t.Fatalf("workspace label = %q, want %q", footer, next)
	}
	if title := m.View().WindowTitle; !strings.Contains(title, "service") {
		t.Fatalf("window title = %q, want the new directory", title)
	}
}

func TestCdResolvesTargetsAndRejectsInvalidOnes(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	start := filepath.Join(home, "a")
	for _, dir := range []string{filepath.Join(start, "Child"), filepath.Join(home, "b"), filepath.Join(home, "with space"), filepath.Join(home, "two  spaces")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(home, "file.txt"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(home, "locked")
	if err := os.Mkdir(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	m := newCdModel(t, &spyBackend{t: t}, start)
	for _, tc := range []struct {
		input string
		want  string // the workspace afterwards; unchanged on error
		error string // a substring of the error notice, if any
	}{
		{input: "/cd Child", want: filepath.Join(start, "Child")},
		{input: "/cd ../../b", want: filepath.Join(home, "b")},
		{input: "/cd ~", want: home},
		{input: "/cd ~/a/Child/", want: filepath.Join(start, "Child")},
		{input: "/cd " + filepath.Join(home, "b"), want: filepath.Join(home, "b")},
		{input: "/cd ~/with space", want: filepath.Join(home, "with space")},
		{input: `/cd "../a"`, want: start},
		{input: "/cd missing", want: start, error: "no such directory"},
		{input: "/cd missing/../Child", want: start, error: "no such directory"},
		{input: "/cd ~/file.txt", want: start, error: "not a directory"},
		{input: "/cd ~/locked", want: start, error: "permission denied"},
		{input: "/cd   ~/two  spaces ", want: filepath.Join(home, "two  spaces")},
		// \dir is rooted on the workspace's drive on Windows, and absolute
		// elsewhere.
		{input: "/cd " + strings.TrimPrefix(filepath.Join(home, "b"), filepath.VolumeName(home)), want: filepath.Join(home, "b")},
	} {
		if tc.error == "permission denied" && (os.Geteuid() == 0 || runtime.GOOS == "windows") {
			continue // root lists any directory; Windows ignores the mode bits
		}
		before := m.tools
		got := submitInput(t, m, tc.input)
		if m.workspace.Path() != tc.want {
			t.Fatalf("%s: workspace = %q, want %q (notice %+v)", tc.input, m.workspace.Path(), tc.want, got)
		}
		if tc.error != "" && (got.Level != chat.NoticeError || !strings.Contains(got.Text, tc.error) || m.tools != before) {
			t.Fatalf("%s: notice = %+v, tools replaced = %v; want an error with %q and nothing changed", tc.input, got, m.tools != before, tc.error)
		}
	}
}

func TestCdWithoutTargetOrDuringATurnChangesNothing(t *testing.T) {
	isolateHome(t)
	start := t.TempDir()
	if err := os.Mkdir(filepath.Join(start, "other"), 0o700); err != nil {
		t.Fatal(err)
	}
	m := newCdModel(t, &spyBackend{t: t}, start)
	if got := submitInput(t, m, "/cd"); got.Level != chat.NoticeInfo || got.Text != "Current directory: "+start {
		t.Fatalf("/cd notice = %+v", got)
	}
	m.op = operation{kind: opTurn, run: 1}
	setConversationInput(m, "/cd other")
	_, _ = m.submit()
	if got := latestNotice(m); got.Level != chat.NoticeWarn || got.Text != "Wait for the current operation to finish before using /cd." {
		t.Fatalf("/cd during a turn: notice = %+v", got)
	}
	if m.workspace.Path() != start {
		t.Fatalf("workspace changed during a turn to %q", m.workspace.Path())
	}
}

// .. steps back over a symlink as cd in a shell does by default: to the
// directory holding the link, not the parent of its target.
func TestCdResolvesParentOfASymlinkLogically(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks needs privileges on Windows")
	}
	root := t.TempDir()
	start, target := filepath.Join(root, "start"), filepath.Join(root, "elsewhere", "target")
	for _, dir := range []string{filepath.Join(start, "b"), target} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(target, filepath.Join(start, "link")); err != nil {
		t.Fatal(err)
	}
	m := newCdModel(t, &spyBackend{t: t}, start)
	if got := submitInput(t, m, "/cd link/../b"); m.workspace.Path() != filepath.Join(start, "b") {
		t.Fatalf("/cd link/../b: workspace = %q, notice %+v; want %q", m.workspace.Path(), got, filepath.Join(start, "b"))
	}
}

// /cd closes the workspace it leaves once that workspace's file search has
// stopped, so the directory is not held open until Bits exits.
func TestCdClosesTheWorkspaceItLeaves(t *testing.T) {
	start := t.TempDir()
	if err := os.Mkdir(filepath.Join(start, "next"), 0o700); err != nil {
		t.Fatal(err)
	}
	m := newCdModel(t, &spyBackend{t: t}, start)
	left := m.workspace
	setConversationInput(m, "/cd next")
	_, cmd := m.submit()
	drainConversationRemote(t, m)
	runCmds(cmd)
	deadline := time.Now().Add(5 * time.Second)
	for _, err := left.OSRoot().Stat("."); err == nil; _, err = left.OSRoot().Stat(".") {
		if time.Now().After(deadline) {
			t.Fatal("the workspace left is still open")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := m.workspace.OSRoot().Stat("."); err != nil {
		t.Fatalf("the new workspace: %v", err)
	}
}

// runCmds runs cmd and the commands it batches, each in its own goroutine,
// without waiting: some, such as notice timers, sleep.
func runCmds(cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	go func() {
		if batch, ok := cmd().(tea.BatchMsg); ok {
			for _, c := range batch {
				runCmds(c)
			}
		}
	}()
}
