package cmd

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/agent/fake"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tools/spec"
	"github.com/datadog-labs/bits-cli/internal/tui"
)

// recordingBackend keeps every request the engine sends the fake.
type recordingBackend struct {
	*fake.Fake
	sent []assistant.SendOptions
}

func (b *recordingBackend) Send(ctx context.Context, message any, opts assistant.SendOptions, fn func(assistant.AssistantResponse) error) (string, error) {
	b.sent = append(b.sent, opts)
	return b.Fake.Send(ctx, message, opts, fn)
}

// What the backend receives is what leaves the machine: with no local access,
// a session at a directory holding instructions and skills sends no client
// tools and no context drawn from that directory, only that access is off.
func TestLocalAccessDecidesWhatTheBackendReceives(t *testing.T) {
	dir := t.TempDir()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for path, content := range map[string]string{
		"AGENTS.md":                      "Use tabs.",
		".agents/skills/deploy/SKILL.md": "---\nname: deploy\ndescription: Ship it\n---\nbody",
	} {
		path = filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		access   string // what the model is told
		disabled bool
		tools    []string
		local    bool
	}{
		{"on", false, []string{spec.ReadFile, spec.ListFiles, spec.GrepFiles, spec.WriteFile, spec.EditFile, spec.ExecCommand, spec.WaitCommand, spec.StopCommand}, true},
		{"off", true, nil, false},
	} {
		t.Run(tc.access, func(t *testing.T) {
			backend := &recordingBackend{Fake: fake.New()}
			opts := ChatOptions{PermissionsMode: agent.ModeDeny, DisableLocalAccess: tc.disabled}
			local, err := openLocal(tc.disabled, dir)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := local.Close(); err != nil {
					t.Error(err)
				}
			}()
			toolSet, err := agent.NewToolSet(local.tools()...)
			if err != nil {
				t.Fatal(err)
			}
			config, err := engineConfig(opts, local.workspace)
			if err != nil {
				t.Fatal(err)
			}
			engine, err := newEngineOn(context.Background(), backend, config, local.workspace)
			if err != nil {
				t.Fatal(err)
			}
			defer engine.Close()
			run := RunOptions{Prompt: `say("ok")`, Delivery: "adeep"}
			if err := runEngineTurn(context.Background(), engine, agent.TurnInput{Tools: toolSet}, run, io.Discard); err != nil {
				t.Fatal(err)
			}
			if len(backend.sent) != 1 {
				t.Fatalf("requests = %d, want 1", len(backend.sent))
			}
			sent := backend.sent[0]
			var names []string
			for _, tool := range sent.ClientTools {
				names = append(names, tool.Name)
			}
			if !slices.Equal(names, tc.tools) {
				t.Errorf("client tools = %q, want %q", names, tc.tools)
			}
			if want := "<local_access>" + tc.access + "</local_access>"; !strings.Contains(sent.CustomUserContext, want) {
				t.Errorf("context lacks %s:\n%s", want, sent.CustomUserContext)
			}
			if want := "<visualizations>unsupported</visualizations>"; !strings.Contains(sent.CustomUserContext, want) {
				t.Errorf("context lacks %s:\n%s", want, sent.CustomUserContext)
			}
			for _, local := range []string{"Use tabs.", "deploy", dir} {
				if got := strings.Contains(sent.CustomUserContext, local); got != tc.local {
					t.Errorf("context has %q = %v, want %v:\n%s", local, got, tc.local, sent.CustomUserContext)
				}
			}
		})
	}
}

// After /cd the next turn tells the model the new directory, and the rebuilt
// tools resolve relative paths in it. The workspace left behind stays open
// until Close, which closes every one.
func TestChangeDirectoryMovesTheNextTurn(t *testing.T) {
	start := t.TempDir()
	next := filepath.Join(start, "service")
	if err := os.Mkdir(next, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(next, "marker.txt"), []byte("in service"), 0o600); err != nil {
		t.Fatal(err)
	}
	local, err := openLocal(false, start)
	if err != nil {
		t.Fatal(err)
	}
	toolSetOn := func(l localResources) (*agent.ToolSet, error) { return agent.NewToolSet(l.tools()...) }
	toolSet, err := toolSetOn(local)
	if err != nil {
		t.Fatal(err)
	}
	backend := &recordingBackend{Fake: fake.New()}
	config, err := engineConfig(ChatOptions{PermissionsMode: agent.ModeSkipPermissions}, local.workspace)
	if err != nil {
		t.Fatal(err)
	}
	engine, err := newEngineOn(context.Background(), backend, config, local.workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	run := RunOptions{Prompt: `say("ok")`, Delivery: "adeep"}
	if err := runEngineTurn(context.Background(), engine, agent.TurnInput{Tools: toolSet}, run, io.Discard); err != nil {
		t.Fatal(err)
	}
	original := local.workspace

	if _, err := local.prepareDirectory(context.Background(), filepath.Join(start, "missing"), nil, toolSetOn); err == nil || local.workspace != original {
		t.Fatalf("missing directory: err = %v, workspace changed = %v", err, local.workspace != original)
	}
	dir := changeDirectory(t, &local, engine, next, nil, toolSetOn)
	ws, toolSet := dir.Workspace, dir.Tools
	if ws != local.workspace || ws.Path() != next {
		t.Fatalf("workspace = %q, want %q", ws.Path(), next)
	}
	result, err := toolSet.Run(context.Background(), agent.ToolCall{Name: spec.ReadFile, Input: `{"path":"marker.txt"}`})
	if err != nil || result.IsError || !strings.Contains(result.Output, "in service") {
		t.Fatalf("relative read after /cd = %+v, %v", result, err)
	}
	if err := runEngineTurn(context.Background(), engine, agent.TurnInput{Tools: toolSet}, run, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := backend.sent[len(backend.sent)-1].CustomUserContext; !strings.Contains(got, "<cwd>"+next+"</cwd>") {
		t.Fatalf("context after /cd lacks the new directory:\n%s", got)
	}
	// The chat closes the workspace it left; local closes the current one.
	if _, err := original.OSRoot().Stat("."); err != nil {
		t.Fatalf("the workspace left behind was closed early: %v", err)
	}
	if err := errors.Join(original.Close(), local.Close()); err != nil {
		t.Fatal(err)
	}
	if _, err := ws.OSRoot().Stat("."); err == nil {
		t.Fatal("the current workspace was not closed")
	}
}

// Moving between projects swaps the instructions and skills the model is
// given, and a /cd that fails part way, here because its skill scan is
// cancelled, keeps the old project's workspace and context. The
// --skill directory applies in every project.
func TestChangeDirectoryReloadsProjectContext(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	a, b, extra, gone := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	for path, content := range map[string]string{
		filepath.Join(a, "AGENTS.md"):                              "rules of a",
		filepath.Join(a, ".agents", "skills", "alpha", "SKILL.md"): "---\nname: alpha\ndescription: skill of a\n---\nbody",
		filepath.Join(b, "CLAUDE.md"):                              "rules of b",
		filepath.Join(b, ".agents", "skills", "beta", "SKILL.md"):  "---\nname: beta\ndescription: skill of b\n---\nbody",
		filepath.Join(b, ".agents", "skills", "gamma", "SKILL.md"): "---\nname: gamma\ndescription: skill of b\n---\nbody",
		filepath.Join(extra, "shared", "SKILL.md"):                 "---\nname: shared\ndescription: from --skill\n---\nbody",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	local, err := openLocal(false, a)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := local.Close(); err != nil {
			t.Error(err)
		}
	}()
	toolSetOn := func(l localResources) (*agent.ToolSet, error) { return agent.NewToolSet(l.tools()...) }
	toolSet, err := toolSetOn(local)
	if err != nil {
		t.Fatal(err)
	}
	backend := &recordingBackend{Fake: fake.New()}
	skillDirs := []string{extra, gone}
	config, err := engineConfig(ChatOptions{PermissionsMode: agent.ModeSkipPermissions, SkillPaths: skillDirs}, local.workspace)
	if err != nil {
		t.Fatal(err)
	}
	engine, err := newEngineOn(context.Background(), backend, config, local.workspace)
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	turn := func() string {
		t.Helper()
		run := RunOptions{Prompt: `say("ok")`, Delivery: "adeep"}
		if err := runEngineTurn(context.Background(), engine, agent.TurnInput{Tools: toolSet}, run, io.Discard); err != nil {
			t.Fatal(err)
		}
		return backend.sent[len(backend.sent)-1].CustomUserContext
	}
	expect := func(step, context string, has map[string]bool) {
		t.Helper()
		for text, want := range has {
			if strings.Contains(context, text) != want {
				t.Errorf("%s: context has %q = %v, want %v:\n%s", step, text, !want, want, context)
			}
		}
	}
	expect("start in a", turn(), map[string]bool{"rules of a": true, `name="alpha"`: true, `name="shared"`: true})

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	original := local.workspace
	if _, err := local.prepareDirectory(cancelled, b, skillDirs, toolSetOn); err == nil || local.workspace != original {
		t.Fatalf("cancelled /cd: err = %v, workspace changed = %v", err, local.workspace != original)
	}
	expect("after the failed /cd", turn(), map[string]bool{"rules of b": false, `name="beta"`: false, `name="alpha"`: true})

	// The next turn sends the instructions as /cd loaded them, even once the
	// file is gone.
	dir := changeDirectory(t, &local, engine, b, skillDirs, toolSetOn)
	// The caller closes the workspace it left, as the chat does.
	if err := original.Close(); err != nil {
		t.Fatal(err)
	}
	toolSet = dir.Tools
	if len(dir.SkippedSkillDirs) != 0 {
		t.Fatalf("skipped --skill directories = %v, want none", dir.SkippedSkillDirs)
	}
	if err := os.Remove(filepath.Join(b, "CLAUDE.md")); err != nil {
		t.Fatal(err)
	}
	expect("in b", turn(), map[string]bool{"rules of b": true, `name="beta"`: true, `name="gamma"`: true, `name="shared"`: true, "rules of a": false, `name="alpha"`: false})

	// A --skill directory gone since startup is reported, and /cd still
	// moves, keeping the skills it can read.
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	back := changeDirectory(t, &local, engine, a, skillDirs, toolSetOn)
	toolSet = back.Tools
	if err := dir.Workspace.Close(); err != nil {
		t.Fatal(err)
	}
	if len(back.SkippedSkillDirs) != 1 || !strings.HasPrefix(back.SkippedSkillDirs[0].Error(), "--skill "+gone+": ") {
		t.Fatalf("skipped --skill directories = %v, want %s", back.SkippedSkillDirs, gone)
	}
	expect("back in a", turn(), map[string]bool{"rules of a": true, `name="alpha"`: true, `name="shared"`: true, "rules of b": false, `name="beta"`: false})
}

// changeDirectory prepares dir and commits it, as /cd does.
func changeDirectory(t *testing.T, local *localResources, engine *agent.Engine, dir string, skillDirs []string, toolSetOn func(localResources) (*agent.ToolSet, error)) tui.Directory {
	t.Helper()
	commit, err := local.prepareDirectory(context.Background(), dir, skillDirs, toolSetOn)
	if err != nil {
		t.Fatal(err)
	}
	changed, err := commit(engine)
	if err != nil {
		t.Fatal(err)
	}
	return changed
}
