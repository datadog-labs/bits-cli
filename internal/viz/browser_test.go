package viz

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/chromedp"
)

type fakeFileInfo struct {
	name string
	mode fs.FileMode
	dir  bool
}

func (f fakeFileInfo) Name() string       { return f.name }
func (f fakeFileInfo) Size() int64        { return 0 }
func (f fakeFileInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return f.dir }
func (f fakeFileInfo) Sys() any           { return nil }

func TestFindBrowser(t *testing.T) {
	tests := []struct {
		name     string
		goos     string
		override string
		env      map[string]string
		pathBins map[string]string
		files    map[string]fakeFileInfo
		want     []string
		wantErr  error
	}{
		{
			name: "darwin chrome default",
			goos: "darwin",
			files: map[string]fakeFileInfo{
				"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome": {mode: 0o755},
			},
			want: []string{"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"},
		},
		{
			name: "darwin home applications brave",
			goos: "darwin",
			env:  map[string]string{"HOME": "/Users/alice"},
			files: map[string]fakeFileInfo{
				"/Users/alice/Applications/Brave Browser.app/Contents/MacOS/Brave Browser": {mode: 0o755},
			},
			want: []string{"/Users/alice/Applications/Brave Browser.app/Contents/MacOS/Brave Browser"},
		},
		{
			name: "darwin every installed browser in preference order",
			goos: "darwin",
			files: map[string]fakeFileInfo{
				"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge": {mode: 0o755},
				"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome":   {mode: 0o755},
				"/Applications/Chromium.app/Contents/MacOS/Chromium":             {mode: 0o644},
			},
			want: []string{
				"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
				"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
			},
		},
		{
			name:     "linux PATH chromium",
			goos:     "linux",
			pathBins: map[string]string{"chromium": "/usr/bin/chromium"},
			want:     []string{"/usr/bin/chromium"},
		},
		{
			name: "linux absolute fallback",
			goos: "linux",
			files: map[string]fakeFileInfo{
				"/snap/bin/chromium": {mode: 0o755},
			},
			want: []string{"/snap/bin/chromium"},
		},
		{
			name:     "linux PATH and absolute path name one browser once",
			goos:     "linux",
			pathBins: map[string]string{"chromium": "/usr/bin/chromium"},
			files: map[string]fakeFileInfo{
				"/usr/bin/chromium": {mode: 0o755},
			},
			want: []string{"/usr/bin/chromium"},
		},
		{
			name: "windows edge in program files",
			goos: "windows",
			env:  map[string]string{"PROGRAMFILES": `C:\Program Files`},
			files: map[string]fakeFileInfo{
				`C:\Program Files\Microsoft\Edge\Application\msedge.exe`: {mode: 0o644},
			},
			want: []string{`C:\Program Files\Microsoft\Edge\Application\msedge.exe`},
		},
		{
			name:     "override by command name",
			goos:     "linux",
			override: "custom-chrome",
			pathBins: map[string]string{"custom-chrome": "/opt/custom-chrome"},
			want:     []string{"/opt/custom-chrome"},
		},
		{
			name:     "override by absolute path",
			goos:     "darwin",
			override: "/opt/chrome/chrome",
			files: map[string]fakeFileInfo{
				"/opt/chrome/chrome": {mode: 0o755},
			},
			want: []string{"/opt/chrome/chrome"},
		},
		{
			name:     "override missing does not fall back",
			goos:     "darwin",
			override: "/opt/missing/chrome",
			files: map[string]fakeFileInfo{
				"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome": {mode: 0o755},
			},
			wantErr: os.ErrNotExist,
		},
		{
			name:     "override directory fails",
			goos:     "linux",
			override: "/opt/chrome",
			files: map[string]fakeFileInfo{
				"/opt/chrome": {mode: 0o755, dir: true},
			},
			wantErr: os.ErrNotExist,
		},
		{
			name:     "override non-executable fails on unix",
			goos:     "linux",
			override: "/opt/chrome/chrome",
			files: map[string]fakeFileInfo{
				"/opt/chrome/chrome": {mode: 0o644},
			},
			wantErr: os.ErrPermission,
		},
		{
			name:    "none installed",
			goos:    "linux",
			wantErr: os.ErrNotExist,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			getenv := func(k string) string { return tc.env[k] }
			lookPath := func(name string) (string, error) {
				if p, ok := tc.pathBins[name]; ok {
					return p, nil
				}
				return "", os.ErrNotExist
			}
			stat := func(path string) (os.FileInfo, error) {
				if info, ok := tc.files[path]; ok {
					return info, nil
				}
				return nil, os.ErrNotExist
			}

			got, err := findBrowsers(tc.goos, tc.override, getenv, lookPath, stat)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("err = %v, want %v", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestBrowserEnvStripsSecrets(t *testing.T) {
	ambient := map[string]string{
		"PATH":          "/usr/bin",
		"HOME":          "/Users/test",
		"HTTPS_PROXY":   "http://proxy.local:8080",
		"DD_API_KEY":    "secret-api-key",
		"DD_APP_KEY":    "secret-app-key",
		"BITS_TOKEN":    "secret-oauth-token",
		"AWS_SECRET_ID": "secret-aws",
	}
	got := browserEnv("darwin", func(k string) (string, bool) {
		v, ok := ambient[k]
		return v, ok
	})
	for _, entry := range got {
		if strings.HasPrefix(entry, "DD_") || strings.HasPrefix(entry, "BITS_") || strings.HasPrefix(entry, "AWS_") {
			t.Fatalf("leaked secret env var into browser: %q", entry)
		}
	}
	if !slices.Contains(got, "PATH=/usr/bin") || !slices.Contains(got, "HOME=/Users/test") || !slices.Contains(got, "HTTPS_PROXY=http://proxy.local:8080") {
		t.Fatalf("missing expected allowlisted env vars: %v", got)
	}
}

// The browser runs with the allowlisted environment only, its sandbox on even
// as root, and a pipe rather than a debugging port.
func TestBrowserAllocatorOptions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	t.Setenv("DD_API_KEY", "secret-api-key")
	dir := t.TempDir()
	envFile, argsFile := filepath.Join(dir, "env"), filepath.Join(dir, "args")
	binary := filepath.Join(dir, "chrome")
	script := "#!/bin/sh\n/usr/bin/env > '" + envFile + "'\nprintf '%s\\n' \"$@\" > '" + argsFile + "'\nexit 1\n"
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	allocCtx, cancelAlloc := chromedp.NewExecAllocator(context.Background(), browserAllocatorOptions(binary, false)...)
	defer cancelAlloc()
	ctx, cancel := chromedp.NewContext(allocCtx)
	defer cancel()
	if err := chromedp.Do(ctx); err == nil {
		t.Fatal("the fixture browser unexpectedly started")
	}

	env, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(env), "secret-api-key") {
		t.Fatalf("browser inherited a secret: %s", env)
	}
	raw, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Fields(string(raw))
	for _, want := range []string{"--headless=new", "--force-device-scale-factor=2", "--window-size=1040,450", "--remote-debugging-pipe"} {
		if !slices.Contains(args, want) {
			t.Errorf("browser args %q miss %q", args, want)
		}
	}
	for _, arg := range args {
		if strings.HasPrefix(arg, "--no-sandbox") || strings.HasPrefix(arg, "--remote-debugging-port") || strings.HasPrefix(arg, "--ignore-certificate-errors") {
			t.Errorf("browser args %q include %q", args, arg)
		}
	}
}
