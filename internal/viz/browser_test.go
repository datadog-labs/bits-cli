package viz

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/chromedp/cdproto/target"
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

func TestBrowserCannotRun(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{&startError{err: fmt.Errorf("exec: %w", os.ErrNotExist)}, true},
		{&startError{err: exec.ErrNotFound}, true},
		{&startError{err: syscall.EACCES}, true},
		{&startError{err: errors.New("No usable sandbox! Update your kernel")}, true},
		{&startError{err: errors.New("error while loading shared libraries: libnss3.so")}, true},
		{&startError{err: syscall.EAGAIN}, false},
		{&startError{err: errors.New("browser exited before it started")}, false},
		{chromedp.ErrStartTimeout, false},
		{context.DeadlineExceeded, false},
		{errors.New("not a start failure: sandbox"), false},
	} {
		if got := browserCannotRun(tc.err); got != tc.want {
			t.Errorf("browserCannotRun(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

func fakeBrowser(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "chrome")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	if content != "" {
		if err := os.WriteFile(binary, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	return binary
}

// Each failed browser is tried in turn. A failure that may pass later wins
// over one that cannot, so the session keeps local rendering for later tabs.
func TestStartBrowserFallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix executable permissions and shell scripts")
	}
	missing := fakeBrowser(t, "", 0)
	notExecutable := fakeBrowser(t, "not an executable", 0o644)
	exits := fakeBrowser(t, "#!/bin/sh\nexit 1\n", 0o755)
	for _, tc := range []struct {
		name      string
		binaries  []string
		cannotRun bool
	}{
		{"missing", []string{missing}, true},
		{"not executable", []string{notExecutable}, true},
		{"early exit", []string{exits}, false},
		{"last failure that cannot pass", []string{missing, notExecutable}, true},
		{"failure that may pass wins", []string{exits, notExecutable}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newChromium(browserConfig{}, launchOptions{})
			defer c.close()
			c.gate <- struct{}{}
			_, err := c.start(context.Background(), context.Background(), tc.binaries, "", Theme{}, nil)
			<-c.gate
			if err == nil {
				t.Fatal("start unexpectedly succeeded")
			}
			if got := browserCannotRun(err); got != tc.cannotRun {
				t.Fatalf("browserCannotRun = %v, want %v (err=%v)", got, tc.cannotRun, err)
			}
			if c.browser != nil {
				t.Fatal("kept a browser that never ran")
			}
		})
	}

	t.Run("missing override", func(t *testing.T) {
		c := newChromium(browserConfig{FrameURL: "https://api.datadoghq.com/api/unstable/dataviz-mcp-ui", BrowserPath: missing}, launchOptions{})
		defer c.close()
		if _, err := c.tab(context.Background(), context.Background(), Theme{}, nil); !browserCannotRun(err) {
			t.Fatalf("tab with a missing BrowserPath = %v, want a browser that cannot run", err)
		}
	})
}

func TestLaunchStartupCancelDoesNotHang(t *testing.T) {
	t.Run("already canceled", func(t *testing.T) {
		binary := fakeBrowser(t, "#!/bin/sh\n", 0o755)
		startup, cancel := context.WithCancel(context.Background())
		cancel()

		done := make(chan error, 1)
		go func() {
			_, err := startBrowser(context.Background(), startup, binary, browserConfig{}, launchOptions{})
			done <- err
		}()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want context.Canceled", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("startBrowser hung on canceled startup context")
		}
	})

	t.Run("canceled while starting", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX shell fixture")
		}
		binary := fakeBrowser(t, "#!/bin/sh\nsleep 30\n", 0o755)
		startup, cancel := context.WithCancel(context.Background())
		defer cancel()

		done := make(chan error, 1)
		go func() {
			_, err := startBrowser(context.Background(), startup, binary, browserConfig{}, launchOptions{})
			done <- err
		}()
		time.AfterFunc(50*time.Millisecond, cancel)

		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want context.Canceled", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("startBrowser hung when startup context was canceled during exec allocation")
		}
	})
}

func requireChromeIntegration(t *testing.T) string {
	t.Helper()
	if os.Getenv("BITS_VIZ_CHROME_TEST") != "1" {
		t.Skip("set BITS_VIZ_CHROME_TEST=1 to run real Chromium integration tests")
	}
	found, err := findBrowsers(runtime.GOOS, os.Getenv("BITS_BROWSER"), os.Getenv, exec.LookPath, os.Stat)
	if err != nil {
		t.Fatalf("no Chromium browser found: %v", err)
	}
	return found[0]
}

// targetEvents reports the browser's targets as they are destroyed.
func targetEvents(t *testing.T, b *browser, fn func(ev any)) {
	t.Helper()
	if _, err := chromedp.CallBrowser(b.ctx, target.SetDiscoverTargets, target.SetDiscoverTargetsParams{Discover: true}); err != nil {
		t.Fatal(err)
	}
	if err := chromedp.ListenBrowser(b.ctx, fn); err != nil {
		t.Fatal(err)
	}
}

// waitDestroyed waits for Chromium to destroy id: it answers CloseTarget
// before the target is gone.
func waitDestroyed(t *testing.T, destroyed <-chan target.ID, id target.ID) {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case got := <-destroyed:
			if got == id {
				return
			}
		case <-timeout:
			t.Fatalf("target %s was not destroyed", id)
		}
	}
}

// pages lists the browser's page targets by id.
func pages(t *testing.T, b *browser) map[target.ID]*target.Info {
	t.Helper()
	res, err := chromedp.CallBrowser(b.ctx, target.GetTargets, target.GetTargetsParams{})
	if err != nil {
		t.Fatal(err)
	}
	found := make(map[target.ID]*target.Info)
	for _, info := range res.TargetInfos {
		if info.Type == "page" {
			found[info.TargetID] = info
		}
	}
	return found
}

func tabTarget(tabCtx context.Context) target.ID {
	return chromedp.FromContext(tabCtx).Target.TargetID
}

// Every tab opens in one BrowserContext of one browser, apart from the
// browser's default context, and closes on its own.
func TestChromeSharedContext(t *testing.T) {
	binary := requireChromeIntegration(t)
	srv := startFixtureServer(t, fixtureAppHTML)
	lifetime, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	c := newChromium(fixtureConfig(srv, binary), fixtureOptions)
	defer c.close()

	tabs := make([]*cdpTab, 3)
	errs := make([]error, len(tabs))
	var wg sync.WaitGroup
	for i := range tabs {
		tools := &fixtureTools{lookup: `{}`}
		wg.Go(func() { tabs[i], errs[i] = c.tab(lifetime, lifetime, Theme{Dark: true}, tools.call) })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	b := c.browser
	if b == nil || b.contextID == "" {
		t.Fatal("no browser with a shared BrowserContext")
	}
	for _, tab := range tabs {
		if tab.browser != b {
			t.Fatal("tabs started more than one browser")
		}
	}
	destroyed := make(chan target.ID, 16)
	targetEvents(t, b, func(ev any) {
		if e, ok := ev.(*target.EventTargetDestroyed); ok {
			select {
			case destroyed <- e.TargetID:
			default:
			}
		}
	})

	listed := pages(t, b)
	initial := listed[tabTarget(b.ctx)]
	if initial == nil || initial.BrowserContextID == b.contextID {
		t.Fatalf("the browser's first page %+v shares the tabs' BrowserContext", initial)
	}
	for _, tab := range tabs {
		if info := listed[tabTarget(tab.tabCtx)]; info == nil || info.BrowserContextID != b.contextID {
			t.Fatalf("tab %+v is not in the shared BrowserContext %s", info, b.contextID)
		}
	}

	closed := tabTarget(tabs[0].tabCtx)
	tabs[0].close()
	waitDestroyed(t, destroyed, closed)
	listed = pages(t, b)
	if listed[closed] != nil || listed[tabTarget(tabs[1].tabCtx)] == nil || listed[tabTarget(tabs[2].tabCtx)] == nil {
		t.Fatalf("closing one tab did not leave the others: %v", listed)
	}

	process := chromedp.FromContext(b.ctx).Browser.Process()
	c.close()
	if !b.exited() || !tabs[1].exited() {
		t.Fatal("the browser or its tabs survived close")
	}
	if runtime.GOOS != "windows" {
		if err := process.Signal(syscall.Signal(0)); !errors.Is(err, os.ErrProcessDone) {
			t.Fatalf("browser process after close: %v", err)
		}
	}
}

// A startup canceled at any step before the tab attached leaves no tab.
func TestChromePreAttachCancelLeavesNoTab(t *testing.T) {
	binary := requireChromeIntegration(t)
	lifetime, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	b, err := startBrowser(lifetime, lifetime, binary, browserConfig{}, launchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer b.close()

	var mu sync.Mutex
	var stopAt func(ev any) bool
	var stopStartup context.CancelFunc
	created := make(chan target.ID, 16)
	destroyed := make(chan target.ID, 16)
	// The context also holds its windows' UI and component extension targets.
	inContext := func(info *target.Info) bool {
		return info != nil && info.Type == "page" && info.BrowserContextID == b.contextID
	}
	targetEvents(t, b, func(ev any) {
		switch e := ev.(type) {
		case *target.EventTargetCreated:
			if inContext(e.TargetInfo) {
				created <- e.TargetInfo.TargetID
			}
		case *target.EventTargetDestroyed:
			destroyed <- e.TargetID
		}
		mu.Lock()
		if stopAt != nil && stopAt(ev) {
			stopStartup()
		}
		mu.Unlock()
	})

	for _, tc := range []struct {
		name   string
		stopAt func(ev any) bool // nil: before the tab is created
	}{
		{"before the target", nil},
		{"once the target exists", func(ev any) bool {
			e, ok := ev.(*target.EventTargetCreated)
			return ok && inContext(e.TargetInfo)
		}},
		{"while attaching", func(ev any) bool {
			e, ok := ev.(*target.EventAttachedToTarget)
			return ok && inContext(e.TargetInfo)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			startup, stop := context.WithCancel(lifetime)
			defer stop()
			mu.Lock()
			stopAt, stopStartup = tc.stopAt, stop
			mu.Unlock()
			if tc.stopAt == nil {
				stop()
			}

			tabCtx, closeTab, err := b.newTab(startup)
			mu.Lock()
			stopAt = nil
			mu.Unlock()
			if err == nil {
				closeTab()
				t.Fatalf("tab %s opened after its startup was canceled", tabTarget(tabCtx))
			}
			select {
			case id := <-created:
				waitDestroyed(t, destroyed, id)
			default:
				if tc.stopAt != nil {
					t.Fatal("no target was created")
				}
			}
			for _, info := range pages(t, b) {
				if inContext(info) {
					t.Fatalf("canceled startup left tab %+v", info)
				}
			}
		})
	}
}

// A browser that cannot start gives way to the next one found.
func TestChromeFallsBackToNextBrowser(t *testing.T) {
	binary := requireChromeIntegration(t)
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell fixture")
	}
	srv := startFixtureServer(t, fixtureAppHTML)
	cfg := fixtureConfig(srv, binary)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c := newChromium(cfg, fixtureOptions)
	defer c.close()
	theme := Theme{Dark: true}
	hostHTML, err := renderHostHTML(cfg, theme, trustedDomainSuffixes(fixtureOptions.extraTrustedSuffixes))
	if err != nil {
		t.Fatal(err)
	}
	tools := &fixtureTools{lookup: `{}`}
	c.gate <- struct{}{}
	tab, err := c.start(ctx, ctx, []string{fakeBrowser(t, "#!/bin/sh\nexit 1\n", 0o755), binary}, hostHTML, theme, tools.call)
	<-c.gate
	if err != nil {
		t.Fatal(err)
	}
	defer tab.close()
	if c.browser == nil || tab.browser != c.browser {
		t.Fatal("the browser that ran the tab was not kept")
	}
}
