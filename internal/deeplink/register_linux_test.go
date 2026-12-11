package deeplink

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDesktopEntry(t *testing.T) {
	cases := []struct {
		path string
		want string // empty when desktopEntry must fail
	}{
		{
			path: `/usr/local/bin/bits`,
			want: `[Desktop Entry]
Type=Application
Name=Bits CLI
TryExec=/usr/local/bin/bits
Exec=/usr/local/bin/bits deep-link %u
Terminal=true
NoDisplay=true
MimeType=x-scheme-handler/datadog-bits-cli;
`,
		},
		{
			path: `/opt/my apps/bits`,
			want: `[Desktop Entry]
Type=Application
Name=Bits CLI
TryExec=/opt/my apps/bits
Exec="/opt/my apps/bits" deep-link %u
Terminal=true
NoDisplay=true
MimeType=x-scheme-handler/datadog-bits-cli;
`,
		},
		{
			path: `/opt/it's "x"/bits`,
			want: `[Desktop Entry]
Type=Application
Name=Bits CLI
TryExec=/opt/it's "x"/bits
Exec="/opt/it's \\"x\\"/bits" deep-link %u
Terminal=true
NoDisplay=true
MimeType=x-scheme-handler/datadog-bits-cli;
`,
		},
		{
			path: `/opt/a\b/bits`,
			want: `[Desktop Entry]
Type=Application
Name=Bits CLI
TryExec=/opt/a\\b/bits
Exec="/opt/a\\\\b/bits" deep-link %u
Terminal=true
NoDisplay=true
MimeType=x-scheme-handler/datadog-bits-cli;
`,
		},
		{
			path: `/opt/a\sb/bits`,
			want: `[Desktop Entry]
Type=Application
Name=Bits CLI
TryExec=/opt/a\\sb/bits
Exec="/opt/a\\\\sb/bits" deep-link %u
Terminal=true
NoDisplay=true
MimeType=x-scheme-handler/datadog-bits-cli;
`,
		},
		{path: `/opt/a=b/bits`},
	}
	for _, tc := range cases {
		got, err := desktopEntry(tc.path)
		if (err == nil) == (tc.want == "") || got != tc.want {
			t.Errorf("desktopEntry(%q) = %v,\n%s\nwant\n%s", tc.path, err, got, tc.want)
		}
	}
}

func TestExecArg(t *testing.T) {
	cases := []struct {
		path string
		want string
	}{
		{`/usr/local/bin/bits`, `/usr/local/bin/bits`},
		{`/opt/my apps/bits`, `"/opt/my apps/bits"`},
		{`/opt/a"b/bits`, `"/opt/a\\"b/bits"`},
		{`/opt/$HOME/bits`, `"/opt/\\$HOME/bits"`},
		{"/opt/a`id`/bits", "\"/opt/a\\\\`id\\\\`/bits\""},
		{`/opt/a\b/bits`, `"/opt/a\\\\b/bits"`},
		{`/opt/it's/bits`, `"/opt/it's/bits"`},
		{`/opt/build[1]/bits`, `"/opt/build[1]/bits"`},
		{`/opt/{a,b}/bits`, `"/opt/{a,b}/bits"`},
	}
	for _, tc := range cases {
		got, err := execArg(tc.path)
		if err != nil || got != tc.want {
			t.Errorf("execArg(%q) = %q, %v; want %q", tc.path, got, err, tc.want)
		}
	}
	// Every reserved character forces quoting.
	for _, r := range execReserved {
		path := "/opt/a" + string(r) + "b/bits"
		if got, err := execArg(path); err != nil || !strings.HasPrefix(got, `"`) {
			t.Errorf("execArg(%q) = %q, %v; want it quoted", path, got, err)
		}
	}
	for _, path := range []string{"/opt/a\nb/bits", "/opt/a\tb/bits", "/opt/\xff/bits", "/opt/100%/bits", "/opt/pct%u/bits", "/opt/a=b/bits"} {
		if got, err := execArg(path); err == nil {
			t.Errorf("execArg(%q) = %q, want an error", path, got)
		}
	}
}

// fakeTool is a tool script that logs its arguments, prints stderr on
// standard error, and exits with status, except for xdg-mime query, which it
// answers with query and queryStatus.
type fakeTool struct {
	status      int
	stderr      string
	query       string
	queryStatus int
}

// installTools puts tools on a PATH of their own, logging to the returned
// file.
func installTools(t *testing.T, tools map[string]fakeTool) string {
	t.Helper()
	root := t.TempDir()
	bin := filepath.Join(root, "bin")
	log := filepath.Join(root, "argv.log")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, tool := range tools {
		script := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' %s \"$@\" >> %s\nprintf '%%s' '%s' >&2\nif [ \"$1\" = query ]; then printf '%%s\\n' '%s'; exit %d; fi\nexit %d\n",
			name, log, tool.stderr, tool.query, tool.queryStatus, tool.status)
		if err := os.WriteFile(filepath.Join(bin, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin)
	return log
}

// workingTools set the default as asked.
var workingTools = map[string]fakeTool{
	"xdg-mime":                {query: desktopFile},
	"update-desktop-database": {},
}

func TestInstallHandler(t *testing.T) {
	const exe = "/usr/local/bin/bits"
	cases := []struct {
		name        string
		tools       map[string]fakeTool
		relativeXDG bool
		wantMime    bool
		wantErr     string
		wantArgs    func(apps string) []string
	}{
		{
			name:     "both tools",
			tools:    workingTools,
			wantMime: true,
			wantArgs: func(apps string) []string {
				return []string{
					"xdg-mime", "default", desktopFile, "x-scheme-handler/datadog-bits-cli",
					"update-desktop-database", apps,
					"xdg-mime", "query", "default", "x-scheme-handler/datadog-bits-cli",
				}
			},
		},
		{name: "no tools", wantMime: false},
		{name: "only xdg-mime", tools: map[string]fakeTool{"xdg-mime": {query: desktopFile}}, wantMime: true},
		{name: "default not applied", tools: map[string]fakeTool{"xdg-mime": {query: "other.desktop"}}, wantMime: false},
		{name: "no default", tools: map[string]fakeTool{"xdg-mime": {}}, wantMime: false},
		{name: "query fails", tools: map[string]fakeTool{"xdg-mime": {query: desktopFile, queryStatus: 4}}, wantMime: false},
		{name: "query warns", tools: map[string]fakeTool{"xdg-mime": {query: desktopFile, stderr: "warning: deprecated"}}, wantMime: true},
		{name: "xdg-mime fails", tools: map[string]fakeTool{"xdg-mime": {status: 1, stderr: "no write access"}, "update-desktop-database": {}}, wantErr: "xdg-mime: exit status 1: no write access"},
		{
			name:    "update-desktop-database fails",
			tools:   map[string]fakeTool{"xdg-mime": {query: desktopFile}, "update-desktop-database": {status: 1, stderr: "cannot write cache"}},
			wantErr: "update-desktop-database: exit status 1: cannot write cache",
		},
		{name: "relative XDG_DATA_HOME", relativeXDG: true, wantMime: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			log := installTools(t, tc.tools)
			root := t.TempDir()
			home := filepath.Join(root, "home")
			t.Setenv("HOME", home)
			apps := filepath.Join(root, "data", "applications")
			t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
			if tc.relativeXDG {
				t.Setenv("XDG_DATA_HOME", "relative/data")
				apps = filepath.Join(home, ".local", "share", "applications")
			}

			target, entry, _, err := prepareHandler(exe, "")
			if err != nil {
				t.Fatal(err)
			}
			if want := filepath.Join(apps, desktopFile); target != want {
				t.Fatalf("target = %q, want %q", target, want)
			}
			mime, err := installHandler(context.Background(), target, entry)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("installHandler error = %v, want it to mention %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || mime != tc.wantMime {
				t.Fatalf("installHandler = %v, %v; want %v, nil", mime, err, tc.wantMime)
			}
			got, err := os.ReadFile(target)
			if err != nil {
				t.Fatal(err)
			}
			if want := "\nExec=/usr/local/bin/bits deep-link %u\n"; !strings.Contains(string(got), want) {
				t.Fatalf("desktop file = %q, want it to contain %q", got, want)
			}
			if tc.wantArgs != nil {
				logged, err := os.ReadFile(log)
				if err != nil {
					t.Fatal(err)
				}
				if args := strings.Split(strings.TrimSuffix(string(logged), "\n"), "\n"); !slices.Equal(args, tc.wantArgs(apps)) {
					t.Fatalf("tool arguments = %q, want %q", args, tc.wantArgs(apps))
				}
			}
		})
	}
}

// A new data directory needs its own desktop entry, even for the same binary.
func TestEnsureReinstallsWhenDataDirectoryChanges(t *testing.T) {
	installTools(t, workingTools)
	dir := filepath.Join(t.TempDir(), "cfg")
	h := handler{prepare: prepareHandler, install: installHandler, present: handlerPresent}
	for _, data := range []string{t.TempDir(), t.TempDir()} {
		t.Setenv("XDG_DATA_HOME", data)
		if err := ensure(context.Background(), dir, "/usr/local/bin/bits", "/usr/local/bin/bits", "", h); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(data, "applications", desktopFile)
		if _, err := os.Stat(target); err != nil {
			t.Fatalf("desktop entry in %s: %v", data, err)
		}
		if got := loadStamp(filepath.Join(dir, stampFile)).Target; got != target {
			t.Fatalf("stamp target = %q, want %q", got, target)
		}
	}
}

// A desktop entry deleted after it registered is written again, even though
// the stamp still matches.
func TestEnsureRewritesDeletedEntry(t *testing.T) {
	installTools(t, workingTools)
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	dir := filepath.Join(t.TempDir(), "cfg")
	h := handler{prepare: prepareHandler, install: installHandler, present: handlerPresent}
	target := filepath.Join(data, "applications", desktopFile)
	for range 2 {
		if err := ensure(context.Background(), dir, "/usr/local/bin/bits", "/usr/local/bin/bits", "", h); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(target); err != nil {
			t.Fatalf("desktop entry: %v", err)
		}
		if err := os.Remove(target); err != nil {
			t.Fatal(err)
		}
	}
}

// Warnings a tool prints on standard error do not hide that the default took
// effect, so the next chat has nothing to do.
func TestEnsureIgnoresToolWarnings(t *testing.T) {
	log := installTools(t, map[string]fakeTool{
		"xdg-mime":                {query: desktopFile, stderr: "warning: deprecated"},
		"update-desktop-database": {},
	})
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	dir := filepath.Join(t.TempDir(), "cfg")
	h := handler{prepare: prepareHandler, install: installHandler, present: handlerPresent}
	if err := ensure(context.Background(), dir, "/usr/local/bin/bits", "/usr/local/bin/bits", "", h); err != nil {
		t.Fatal(err)
	}
	if s := loadStamp(filepath.Join(dir, stampFile)); !s.MimeDefault {
		t.Fatalf("stamp = %+v, want the default recorded", s)
	}
	ran, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if err := ensure(context.Background(), dir, "/usr/local/bin/bits", "/usr/local/bin/bits", "", h); err != nil {
		t.Fatal(err)
	}
	rerun, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(rerun, ran) {
		t.Fatalf("the second chat installed again, running %q", rerun[len(ran):])
	}
}

// A binary that cannot be registered leaves the entry of the one before it as
// it was, so that one need not register again, and its failure is reported
// once.
func TestEnsureUnregistrablePathKeepsEntry(t *testing.T) {
	log := installTools(t, workingTools)
	data := t.TempDir()
	t.Setenv("XDG_DATA_HOME", data)
	dir := filepath.Join(t.TempDir(), "cfg")
	h := handler{prepare: prepareHandler, install: installHandler, present: handlerPresent}
	if err := ensure(context.Background(), dir, "/usr/local/bin/bits", "/usr/local/bin/bits", "", h); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(data, "applications", desktopFile)
	before, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/opt/a=b/bits", "/opt/100%/bits"} {
		if err := ensure(context.Background(), dir, path, path, "", h); err == nil {
			t.Fatalf("ensure(%q) succeeded", path)
		}
		if err := ensure(context.Background(), dir, path, path, "", h); err != nil {
			t.Fatalf("second ensure(%q) = %v, want the failure reported once", path, err)
		}
		after, err := os.ReadFile(target)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(after, before) {
			t.Fatalf("ensure(%q) changed the entry to %q", path, after)
		}
	}
	ran, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if err := ensure(context.Background(), dir, "/usr/local/bin/bits", "/usr/local/bin/bits", "", h); err != nil {
		t.Fatal(err)
	}
	rerun, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(rerun, ran) {
		t.Fatalf("the registered binary installed again, running %q", rerun[len(ran):])
	}
}
