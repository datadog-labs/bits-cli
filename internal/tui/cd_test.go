package tui

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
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
	"github.com/datadog-labs/bits-cli/internal/tui/editor"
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
// tools, environment context, instructions, and skills the way the chat
// command wires them.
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
		PrepareDirectory: func(dir string) (func(*agent.Engine) (Directory, error), error) {
			next := openTestWorkspace(t, dir)
			instructions, skills := env.NewInstructions(dir), env.NewSkills(dir, nil)
			toolSet, err := agent.NewToolSet(tools.NewEditorTools(next)...)
			if err == nil {
				_, err = skills.List(context.Background())
			}
			if err != nil {
				return nil, err
			}
			snapshot := instructions.Snapshot(context.Background())
			return func(engine *agent.Engine) (Directory, error) {
				err := engine.SetEnvironment(env.UserContext(next, ""), instructions, snapshot, skills)
				return Directory{Workspace: next, Tools: toolSet}, err
			}, nil
		},
	})
	m.editor.Focus()
	return m
}

// submitInput submits input and, for /cd, applies the target it prepares.
func submitInput(t *testing.T, m *Model, input string) chat.Notice {
	t.Helper()
	setConversationInput(m, input)
	_, cmd := m.submit()
	if strings.HasPrefix(input, "/cd") && cmd != nil {
		if prepared, ok := cmd().(directoryPreparedMsg); ok {
			_, _ = m.Update(prepared)
		}
	}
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
// its instructions and skills apply, and the footer and window title
// follow.
func TestCdNextTurnCarriesTheNewDirectory(t *testing.T) {
	isolateHome(t)
	start := t.TempDir()
	next := filepath.Join(start, "service")
	for path, content := range map[string]string{
		filepath.Join(start, "AGENTS.md"):                              "outer rules",
		filepath.Join(next, "AGENTS.md"):                               "service rules",
		filepath.Join(next, ".agents", "skills", "deploy", "SKILL.md"): "---\nname: deploy\ndescription: Ship it\n---\nbody",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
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
	if got := backend.last(); !strings.Contains(got, cwdElement(next)) || !strings.Contains(got, "service rules") || !strings.Contains(got, `name="deploy"`) {
		t.Fatalf("context after /cd = %q, want cwd %s with its instructions and skill", got, next)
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
	// The target loads off the event loop; until it is applied, nothing
	// changes, a second /cd waits, and a prompt stays in the composer rather
	// than run in the old directory. The spy backend fails the test if it
	// reaches the model.
	setConversationInput(m, "/cd other")
	_, prepare := m.submit()
	if m.workspace.Path() != start || prepare == nil {
		t.Fatalf("workspace before the target loaded = %q, want %q", m.workspace.Path(), start)
	}
	if got := submitInput(t, m, "/cd other"); got.Level != chat.NoticeWarn || got.Text != "Wait for the current /cd to finish." {
		t.Fatalf("second /cd: notice = %+v", got)
	}
	setConversationInput(m, "edit main.go")
	_, _ = m.submit()
	if m.op.busy() || m.editor.Value() != "edit main.go" {
		t.Fatalf("prompt during /cd: busy = %v, draft = %q; want it held", m.op.busy(), m.editor.Value())
	}
	m.editor.Reset()
	// Neither a paused queue sent with Enter nor a suggested follow-up starts
	// a turn meanwhile.
	m.editor.SetQueue([]editor.QueuedPrompt{{ID: 1}}, true)
	_, _ = m.submit()
	if got := latestNotice(m); m.op.busy() || got.Text != "Wait for the current /cd to finish." {
		t.Fatalf("queued send during /cd: busy = %v, notice = %+v", m.op.busy(), got)
	}
	// Resuming waits too, from /resume or the startup offer: the resumed
	// conversation's tool calls could not replay.
	for name, resume := range map[string]func(){
		"/resume": func() { submitInput(t, m, "/resume") },
		"offer":   func() { m.resumeSelectedConversation("other-conversation") },
	} {
		mode := m.mode
		resume()
		if got := latestNotice(m); got.Text != "Wait for the current /cd to finish before resuming." || m.picker != nil || m.mode != mode {
			t.Fatalf("%s during /cd: notice = %+v, picker open = %v, mode = %v", name, got, m.picker != nil, m.mode)
		}
	}
	m.editor.SetQueue(nil, false)
	m.followUps.picked = "suggested"
	_, _ = m.updateFollowUps(nil)
	if got := latestNotice(m); m.op.busy() || got.Text != "Wait for the current /cd to finish." {
		t.Fatalf("follow-up during /cd: busy = %v, notice = %+v", m.op.busy(), got)
	}
	_, _ = m.Update(prepare())
	if m.workspace.Path() != filepath.Join(start, "other") {
		t.Fatalf("workspace after the target loaded = %q", m.workspace.Path())
	}

	// A result arriving once logout has cleared the engine is dropped.
	setConversationInput(m, "/cd ..")
	_, prepare = m.submit()
	engine := m.engine
	m.engine = nil
	_, _ = m.Update(prepare())
	m.engine = engine
	if m.workspace.Path() != filepath.Join(start, "other") || m.changingDirectory {
		t.Fatalf("/cd after logout: workspace = %q, pending = %v", m.workspace.Path(), m.changingDirectory)
	}

	m.op = operation{kind: opTurn, run: 1}
	setConversationInput(m, "/cd ..")
	_, _ = m.submit()
	if got := latestNotice(m); got.Level != chat.NoticeWarn || got.Text != "Wait for the current operation to finish before using /cd." {
		t.Fatalf("/cd during a turn: notice = %+v", got)
	}
	if m.workspace.Path() != filepath.Join(start, "other") {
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

// /status open while /cd loads shows the new directory once it commits.
func TestCdRefreshesOpenStatus(t *testing.T) {
	isolateHome(t)
	start := t.TempDir()
	next := filepath.Join(start, "other")
	if err := os.Mkdir(next, 0o700); err != nil {
		t.Fatal(err)
	}
	m := newCdModel(t, &spyBackend{t: t}, start)
	setConversationInput(m, "/cd other")
	_, prepare := m.submit()
	_ = m.openStatus()
	_, cmd := m.Update(prepare())
	var paths []string
	var collect func(tea.Cmd)
	collect = func(cmd tea.Cmd) {
		if cmd == nil {
			return
		}
		switch msg := cmd().(type) {
		case tea.BatchMsg:
			for _, c := range msg {
				collect(c)
			}
		case statusWorkspaceMsg:
			if msg.generation == m.statusTask.gen {
				paths = append(paths, msg.snapshot.Path)
			}
		}
	}
	collect(cmd)
	if len(paths) != 1 || paths[0] != next {
		t.Fatalf("status workspace after /cd = %q, want %q", paths, next)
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
	_, prepare := m.submit()
	_, cmd := m.Update(prepare())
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

// A --skill directory /cd could not read is named in a warning after the
// change, which still happens.
func TestCdWarnsAboutSkippedSkillDirectories(t *testing.T) {
	isolateHome(t)
	start := t.TempDir()
	next := filepath.Join(start, "other")
	if err := os.Mkdir(next, 0o700); err != nil {
		t.Fatal(err)
	}
	m := newCdModel(t, &spyBackend{t: t}, start)
	skipped := errors.New("--skill /gone: no such file or directory")
	m.prepareDirectory = func(dir string) (func(*agent.Engine) (Directory, error), error) {
		ws := openTestWorkspace(t, dir)
		return func(*agent.Engine) (Directory, error) {
			return Directory{Workspace: ws, SkippedSkillDirs: []error{skipped}}, nil
		}, nil
	}
	submitInput(t, m, "/cd other")
	if m.workspace.Path() != next {
		t.Fatalf("workspace = %q, want %q", m.workspace.Path(), next)
	}
	var texts []string
	for _, item := range m.notices {
		texts = append(texts, item.Notice.Text)
	}
	if want := []string{"Changed directory to " + next + ".", "Skipped --skill /gone: no such file or directory."}; !slices.Equal(texts, want) || m.notices[1].Notice.Level != chat.NoticeWarn {
		t.Fatalf("notices = %q, want %q with a warning", texts, want)
	}
}
