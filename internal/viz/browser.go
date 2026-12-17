package viz

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/fetch"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
)

// Tabs paint at twice the viewport size. The browser flag and each tab's
// device metrics both fix the scale, which never changes while a tab lives.
const (
	defaultViewportWidth     = 1040
	defaultViewportHeight    = 450
	defaultDeviceScaleFactor = 2.0
)

// browserConfig is what one login's browser frames and how it starts.
type browserConfig struct {
	FrameURL     string   // the dataviz app over HTTPS
	TrustedHosts []string // exact hostnames trusted besides production suffixes
	Version      string   // the host version apps see
	BrowserPath  string   // an executable path or command name; "" discovers
}

type browserCandidate struct {
	path  string // absolute path or path relative to a base env var
	env   string // optional base env var (e.g. HOME, PROGRAMFILES)
	named bool   // true when path is a command name to resolve via lookPath
}

func browserCandidates(goos string) []browserCandidate {
	switch goos {
	case "darwin":
		return []browserCandidate{
			{path: "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"},
			{path: "/Applications/Google Chrome Canary.app/Contents/MacOS/Google Chrome Canary"},
			{path: "/Applications/Chromium.app/Contents/MacOS/Chromium"},
			{path: "/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge"},
			{path: "/Applications/Brave Browser.app/Contents/MacOS/Brave Browser"},
			{env: "HOME", path: "Applications/Google Chrome.app/Contents/MacOS/Google Chrome"},
			{env: "HOME", path: "Applications/Chromium.app/Contents/MacOS/Chromium"},
			{env: "HOME", path: "Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge"},
			{env: "HOME", path: "Applications/Brave Browser.app/Contents/MacOS/Brave Browser"},
			{path: "google-chrome", named: true},
			{path: "chromium", named: true},
			{path: "chromium-browser", named: true},
		}
	case "linux":
		return []browserCandidate{
			{path: "google-chrome", named: true},
			{path: "google-chrome-stable", named: true},
			{path: "chromium", named: true},
			{path: "chromium-browser", named: true},
			{path: "microsoft-edge", named: true},
			{path: "microsoft-edge-stable", named: true},
			{path: "brave-browser", named: true},
			{path: "brave", named: true},
			{path: "/usr/bin/google-chrome"},
			{path: "/usr/bin/chromium"},
			{path: "/usr/bin/chromium-browser"},
			{path: "/snap/bin/chromium"},
		}
	case "windows":
		return []browserCandidate{
			{env: "PROGRAMFILES", path: `Google\Chrome\Application\chrome.exe`},
			{env: "PROGRAMFILES(X86)", path: `Google\Chrome\Application\chrome.exe`},
			{env: "LOCALAPPDATA", path: `Google\Chrome\Application\chrome.exe`},
			{env: "PROGRAMFILES", path: `Chromium\Application\chrome.exe`},
			{env: "LOCALAPPDATA", path: `Chromium\Application\chrome.exe`},
			{env: "PROGRAMFILES", path: `Microsoft\Edge\Application\msedge.exe`},
			{env: "PROGRAMFILES(X86)", path: `Microsoft\Edge\Application\msedge.exe`},
			{env: "LOCALAPPDATA", path: `Microsoft\Edge\Application\msedge.exe`},
			{env: "PROGRAMFILES", path: `BraveSoftware\Brave-Browser\Application\brave.exe`},
			{env: "PROGRAMFILES(X86)", path: `BraveSoftware\Brave-Browser\Application\brave.exe`},
			{env: "LOCALAPPDATA", path: `BraveSoftware\Brave-Browser\Application\brave.exe`},
			{path: "chrome.exe", named: true},
			{path: "msedge.exe", named: true},
			{path: "brave.exe", named: true},
		}
	default:
		return nil
	}
}

// findBrowsers returns the pre-installed Chromium-family browsers (Chrome,
// Chromium, Edge, or Brave) in preference order. A non-empty override, an
// executable path or a command name on PATH, is the only candidate: it never
// falls back to discovery.
func findBrowsers(
	goos, override string,
	getenv func(string) string,
	lookPath func(string) (string, error),
	stat func(string) (os.FileInfo, error),
) ([]string, error) {
	if override = strings.TrimSpace(override); override != "" {
		resolved, err := resolveBrowserOverride(goos, override, lookPath, stat)
		if err != nil {
			return nil, err
		}
		return []string{resolved}, nil
	}

	var found []string
	seen := make(map[string]struct{})
	add := func(path string) {
		if _, dup := seen[path]; !dup {
			seen[path] = struct{}{}
			found = append(found, path)
		}
	}

	for _, c := range browserCandidates(goos) {
		if c.named {
			if p, err := lookPath(c.path); err == nil && p != "" {
				add(p)
			}
			continue
		}
		candidate := c.path
		if c.env != "" {
			base := strings.TrimSpace(getenv(c.env))
			if base == "" {
				continue
			}
			candidate = joinOSPath(goos, base, c.path)
		}
		if isBrowserFile(goos, candidate, stat) {
			add(candidate)
		}
	}

	if len(found) == 0 {
		return nil, fmt.Errorf("no supported Chromium browser found: %w", os.ErrNotExist)
	}
	return found, nil
}

func resolveBrowserOverride(
	goos, override string,
	lookPath func(string) (string, error),
	stat func(string) (os.FileInfo, error),
) (string, error) {
	hasSep := strings.ContainsAny(override, `/\`) || filepath.IsAbs(override)
	if !hasSep {
		found, err := lookPath(override)
		if err != nil {
			return "", fmt.Errorf("browser %q not found: %w", override, os.ErrNotExist)
		}
		return found, nil
	}
	info, err := stat(override)
	if err != nil {
		return "", fmt.Errorf("browser %q: %w", override, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("browser %q is a directory: %w", override, os.ErrNotExist)
	}
	if goos != "windows" && info.Mode()&0o111 == 0 {
		return "", fmt.Errorf("browser %q is not executable: %w", override, os.ErrPermission)
	}
	return override, nil
}

func isBrowserFile(goos, path string, stat func(string) (os.FileInfo, error)) bool {
	info, err := stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return goos == "windows" || info.Mode()&0o111 != 0
}

func joinOSPath(goos, base, rel string) string {
	if goos == "windows" {
		return strings.TrimRight(base, `\/`) + `\` + strings.TrimLeft(rel, `\/`)
	}
	return path.Join(base, rel)
}

// browserAllocatorOptions starts binary headless over a pipe, with no
// TCP debugging port. ignoreCertErrors lets tests trust a local TLS fixture.
func browserAllocatorOptions(binary string, ignoreCertErrors bool) []chromedp.ExecAllocatorOption {
	opts := []chromedp.ExecAllocatorOption{
		chromedp.ExecPath(binary),
		chromedp.NoInheritEnv,
		chromedp.Env(browserEnv(runtime.GOOS, os.LookupEnv)...),
		chromedp.Flag("headless", "new"),
		// chromedp adds --no-sandbox automatically when running as UID 0;
		// keep Chromium's process sandbox enabled for remote app content.
		chromedp.Flag("no-sandbox", false),
		chromedp.WindowSize(defaultViewportWidth, defaultViewportHeight),
		chromedp.Flag("force-device-scale-factor", fmt.Sprint(defaultDeviceScaleFactor)),
		chromedp.NoFirstRun,
		chromedp.NoDefaultBrowserCheck,
		chromedp.Flag("disable-background-networking", true),
		// Tabs share one browser; keep the ones in the background loading and
		// rendering at full speed.
		chromedp.Flag("disable-backgrounding-occluded-windows", true),
		chromedp.Flag("disable-renderer-backgrounding", true),
		chromedp.Flag("disable-background-timer-throttling", true),
		chromedp.Flag("disable-sync", true),
		chromedp.Flag("disable-extensions", true),
		chromedp.Flag("disable-default-apps", true),
		chromedp.Flag("disable-dev-shm-usage", true),
		chromedp.Flag("disable-crash-reporter", true),
		chromedp.Flag("disable-breakpad", true),
		chromedp.Flag("hide-scrollbars", true),
		chromedp.Flag("mute-audio", true),
		chromedp.Flag("force-color-profile", "srgb"),
		chromedp.Flag("password-store", "basic"),
	}
	if runtime.GOOS == "darwin" {
		opts = append(opts, chromedp.Flag("use-mock-keychain", true))
	}
	if ignoreCertErrors {
		opts = append(opts,
			chromedp.IgnoreCertErrors,
			chromedp.Flag("disable-features", "LocalNetworkAccessChecks,BlockInsecurePrivateNetworkRequests"),
		)
	}
	return opts
}

// browserEnv returns a minimal safe environment allowlist so Datadog API keys,
// OAuth tokens, and other secrets never reach the browser process.
func browserEnv(goos string, lookup func(string) (string, bool)) []string {
	var keys []string
	if goos == "windows" {
		keys = []string{
			"PATH", "SYSTEMROOT", "COMSPEC", "TEMP", "TMP",
			"USERPROFILE", "LOCALAPPDATA", "APPDATA", "PROGRAMFILES", "PROGRAMFILES(X86)",
			"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY",
		}
	} else {
		keys = []string{
			"PATH", "HOME", "TMPDIR", "USER", "LOGNAME", "LANG", "LC_ALL",
			"XDG_RUNTIME_DIR", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "DBUS_SESSION_BUS_ADDRESS",
			"SSL_CERT_FILE", "SSL_CERT_DIR",
			"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "no_proxy",
		}
	}
	env := make([]string, 0, len(keys))
	for _, key := range keys {
		if value, ok := lookup(key); ok {
			env = append(env, key+"="+value)
		}
	}
	return env
}

// startError keeps a failure to start the browser apart from one in a tab
// it opened.
type startError struct{ err error }

func (e *startError) Error() string { return e.err.Error() }

func (e *startError) Unwrap() error { return e.err }

// launchOptions let tests trust a local TLS fixture server.
type launchOptions struct {
	extraTrustedSuffixes []string
	ignoreCertErrors     bool
}

// workers runs goroutines that a CDP event listener must not block on, and
// joins them on stop.
type workers struct {
	mu      sync.Mutex
	stopped bool
	wg      sync.WaitGroup
}

func (w *workers) spawn(fn func()) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.stopped {
		return false
	}
	w.wg.Go(fn)
	return true
}

// stop rejects new work, calls cancel to end running work, and waits for it.
func (w *workers) stop(cancel func()) {
	w.mu.Lock()
	w.stopped = true
	w.mu.Unlock()
	cancel()
	w.wg.Wait()
}

// browser is one headless Chromium process shared by every tab.
type browser struct {
	ctx    context.Context // ends when Chromium exits or its connection drops
	cancel func()          // stops Chromium and waits for it to exit
	// contextID is the ephemeral BrowserContext every tab opens in.
	contextID        cdp.BrowserContextID
	trustedSuffixes  []string
	trustedHosts     []string
	ignoreCertErrors bool
	// foreground is a one-token semaphore. headless=new paints only the
	// foreground tab and a new tab takes the front, so tab creation and each
	// BringToFront-to-capture sequence hold the token.
	foreground chan struct{}
	live       atomic.Pointer[cdpTab] // the streaming tab, which keeps the front
	fetches    workers
	hostsMu    sync.Mutex
	hostPages  map[cdp.FrameID]string // each tab's main frame and the host page it serves
}

// startBrowser starts Chromium with document requests paused at the browser
// level, so the allowlist covers every tab's main frame and every cross-site
// iframe target without disabling site isolation.
func startBrowser(lifetime, startup context.Context, binary string, config browserConfig, opts launchOptions) (*browser, error) {
	if err := cmp.Or(startup.Err(), lifetime.Err()); err != nil {
		return nil, err
	}
	trustedHosts, err := normalizeTrustedHosts(config.TrustedHosts)
	if err != nil {
		return nil, err
	}
	allocCtx, allocCancel := chromedp.NewExecAllocator(lifetime, browserAllocatorOptions(binary, opts.ignoreCertErrors)...)
	// chromedp logs protocol errors, such as events for a tab that just
	// closed, to the standard logger, which would write over the terminal.
	ctx, cancel := chromedp.NewContext(allocCtx, chromedp.WithLogf(logBrowser), chromedp.WithErrorf(logBrowser))
	b := &browser{
		ctx: ctx,
		// chromedp v0.24.8's cancel funcs can block if invoked more than once
		// when allocation ends before Chrome starts.
		cancel: sync.OnceFunc(func() {
			cancel()
			allocCancel()
		}),
		trustedSuffixes:  trustedDomainSuffixes(opts.extraTrustedSuffixes),
		trustedHosts:     trustedHosts,
		ignoreCertErrors: opts.ignoreCertErrors,
		foreground:       make(chan struct{}, 1),
		hostPages:        make(map[cdp.FrameID]string),
	}
	// Bound startup without tying the browser's lifetime to the startup context.
	stopStartup := context.AfterFunc(startup, b.cancel)
	if err := b.start(); err != nil {
		stopStartup()
		b.close()
		if startup.Err() != nil {
			return nil, startup.Err()
		}
		if lifetime.Err() != nil {
			return nil, lifetime.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, chromedp.ErrStartTimeout) {
			return nil, err
		}
		if errors.Is(err, context.Canceled) {
			err = errors.New("browser exited before it started")
		}
		return nil, &startError{err: err}
	}
	if !stopStartup() {
		b.close()
		return nil, startup.Err()
	}
	return b, nil
}

// start runs Chromium and creates the BrowserContext its tabs share, which
// Chromium disposes of when its connection to Bits ends.
//
// NOTE: tabs share one HTTP cache, so a cold tab does not download the app
// again, and also the app's cookies and localStorage. Every tab shows the same
// login's data, and no credentials reach Chromium.
func (b *browser) start() error {
	// The first Do starts Chrome and binds its lifetime to b.ctx.
	if err := chromedp.Do(b.ctx); err != nil {
		return err
	}
	if err := chromedp.ListenBrowser(b.ctx, b.onEvent); err != nil {
		return err
	}
	if _, err := chromedp.CallBrowser(b.ctx, fetch.Enable, fetch.EnableParams{
		Patterns: []*fetch.RequestPattern{{
			URLPattern:   "*",
			ResourceType: network.ResourceTypeDocument,
			RequestStage: fetch.RequestStageRequest,
		}},
	}); err != nil {
		return err
	}
	dispose := true
	created, err := chromedp.CallBrowser(b.ctx, target.CreateBrowserContext, target.CreateBrowserContextParams{
		DisposeOnDetach: &dispose,
	})
	if err != nil {
		return err
	}
	b.contextID = created.BrowserContextID
	return nil
}

func logBrowser(format string, args ...any) {
	slog.Debug("visualization browser: " + fmt.Sprintf(format, args...))
}

func (b *browser) exited() bool {
	return b.ctx.Err() != nil
}

func (b *browser) close() {
	b.fetches.stop(b.cancel)
}

// front waits for the foreground token; the caller returns it with leave.
func (b *browser) front(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case b.foreground <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// leave returns the foreground token, giving the front back to the streaming
// tab if holder, another tab, took it.
func (b *browser) leave(holder *cdpTab) {
	if live := b.live.Load(); live != nil && live != holder && !live.exited() {
		ctx, cancel := context.WithTimeout(live.tabCtx, liveCallTimeout)
		if _, err := chromedp.Call(ctx, page.BringToFront, cdp.Empty{}); err != nil {
			slog.Debug("live view tab did not return to front", "error", err)
		}
		cancel()
	}
	<-b.foreground
}

// newTab opens an about:blank tab in the shared BrowserContext, in a window
// of its own, and attaches to it. A tab that did not attach is closed.
func (b *browser) newTab(startup context.Context) (context.Context, context.CancelFunc, error) {
	id, err := b.newTarget(startup)
	if err != nil {
		return nil, nil, err
	}
	tabCtx, cancel := chromedp.NewContext(b.ctx, chromedp.WithTargetID(id))
	stopStartup := context.AfterFunc(startup, cancel)
	err = chromedp.Do(tabCtx)
	if stopStartup() && err == nil {
		return tabCtx, cancel, nil
	}
	// Canceling a context that has not attached yet leaves its target open.
	b.closeTarget(id)
	cancel()
	return nil, nil, cmp.Or(err, startup.Err())
}

// newTarget creates a tab under the foreground token, since a new target
// takes the front. The browser bounds the call rather than ctx, so a
// canceled ctx cannot lose the reply that names the target to close.
func (b *browser) newTarget(ctx context.Context) (target.ID, error) {
	if err := b.front(ctx); err != nil {
		return "", err
	}
	defer b.leave(nil)
	createCtx, cancel := context.WithTimeout(b.ctx, 10*time.Second)
	defer cancel()
	newWindow := true
	created, err := chromedp.CallBrowser(createCtx, target.CreateTarget, target.CreateTargetParams{
		URL:              "about:blank",
		BrowserContextID: b.contextID,
		NewWindow:        &newWindow,
	})
	if err != nil {
		return "", err
	}
	return created.TargetID, nil
}

func (b *browser) closeTarget(id target.ID) {
	ctx, cancel := context.WithTimeout(b.ctx, 2*time.Second)
	defer cancel()
	if _, err := chromedp.CallBrowser(ctx, target.CloseTarget, target.CloseTargetParams{TargetID: id}); err != nil {
		slog.Debug("visualization tab not closed", "error", err)
	}
}

// serve gives a tab's main frame its host page.
func (b *browser) serve(frame cdp.FrameID, hostHTML string) {
	b.hostsMu.Lock()
	b.hostPages[frame] = hostHTML
	b.hostsMu.Unlock()
}

func (b *browser) forget(frame cdp.FrameID) {
	b.hostsMu.Lock()
	delete(b.hostPages, frame)
	b.hostsMu.Unlock()
}

func (b *browser) onEvent(ev any) {
	if e, ok := ev.(*fetch.EventRequestPaused); ok {
		b.fetches.spawn(func() { b.handleFetch(e) })
	}
}

// handleFetch serves each tab's host page to its main frame, which may load
// nothing else, and lets other frames load only trusted HTTPS documents.
func (b *browser) handleFetch(e *fetch.EventRequestPaused) {
	if e.Request == nil {
		return
	}
	b.hostsMu.Lock()
	hostHTML, mainFrame := b.hostPages[e.FrameID]
	b.hostsMu.Unlock()
	var err error
	switch {
	case mainFrame && isHostPageURL(e.Request.URL):
		_, err = chromedp.CallBrowser(b.ctx, fetch.FulfillRequest, fetch.FulfillRequestParams{
			RequestID:    e.RequestID,
			ResponseCode: 200,
			ResponseHeaders: []*fetch.HeaderEntry{
				{Name: "Content-Type", Value: "text/html; charset=utf-8"},
			},
			Body: []byte(hostHTML),
		})
	case !mainFrame && isTrustedURL(e.Request.URL, b.trustedSuffixes, b.trustedHosts):
		_, err = chromedp.CallBrowser(b.ctx, fetch.ContinueRequest, fetch.ContinueRequestParams{
			RequestID: e.RequestID,
		})
	default:
		_, err = chromedp.CallBrowser(b.ctx, fetch.FailRequest, fetch.FailRequestParams{
			RequestID:   e.RequestID,
			ErrorReason: network.ErrorReasonBlockedByClient,
		})
	}
	if err != nil {
		slog.Debug("visualization browser request not answered", "error", err)
	}
}

// launchError keeps cancellation, and reports a tab or browser that went away
// before the tab opened as a start failure.
func launchError(lifetime, startup context.Context, err error) error {
	if startup.Err() != nil {
		return startup.Err()
	}
	if lifetime.Err() != nil {
		return lifetime.Err()
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, chromedp.ErrTargetDetached) {
		return &startError{err: errors.New("visualization tab closed before it opened")}
	}
	return err
}

// chromium runs one browser for every tab. It starts the browser for the
// first tab, and again once the browser exited.
type chromium struct {
	config  browserConfig
	options launchOptions
	// gate is a 1-token semaphore, unlike a mutex cancellable, that
	// serializes browser starts.
	gate    chan struct{}
	browser *browser // the running browser, kept once it opened a tab; gate guards it
}

func newChromium(config browserConfig, options launchOptions) *chromium {
	return &chromium{config: config, options: options, gate: make(chan struct{}, 1)}
}

// tab opens a tab hosting the app in the shared browser, starting one when
// none runs, and returns once the app initialized.
func (c *chromium) tab(lifetime, startup context.Context, theme Theme, tools toolCaller) (*cdpTab, error) {
	if err := cmp.Or(startup.Err(), lifetime.Err()); err != nil {
		return nil, err
	}
	// Each tab's host page has its own CSP nonce.
	hostHTML, err := renderHostHTML(c.config, theme, trustedDomainSuffixes(c.options.extraTrustedSuffixes))
	if err != nil {
		return nil, err
	}
	select {
	case c.gate <- struct{}{}:
	case <-startup.Done():
		return nil, startup.Err()
	case <-lifetime.Done():
		return nil, lifetime.Err()
	}
	if b := c.browser; b != nil && !b.exited() {
		<-c.gate
		t, err := b.openTab(startup, hostHTML, theme, tools)
		if err != nil {
			return nil, launchError(lifetime, startup, err)
		}
		return t, nil
	}
	defer func() { <-c.gate }()
	if c.browser != nil {
		c.browser.close()
		c.browser = nil
	}
	binaries, err := findBrowsers(runtime.GOOS, c.config.BrowserPath, os.Getenv, exec.LookPath, os.Stat)
	if err != nil {
		return nil, &startError{err: err}
	}
	return c.start(lifetime, startup, binaries, hostHTML, theme, tools)
}

// open is tab for workers, which only need a tab.
func (c *chromium) open(lifetime, startup context.Context, theme Theme, tools toolCaller) (tab, error) {
	t, err := c.tab(lifetime, startup, theme, tools)
	if err != nil {
		return nil, err
	}
	return t, nil
}

// start tries each binary until one runs a first tab's app. A browser that
// cannot is closed, so the next installed candidate can be tried. If every
// one fails, the first failure that may pass on a later try wins, so the
// session keeps rendering locally. Callers hold gate.
//
// NOTE: holding gate until the first tab's host page initializes means a
// second cold tab waits once behind the first (cancellably via startup). Only
// publishing a browser proven to open a tab eliminates multi-binary
// retirement state, failed-browser maps, and concurrent restart races.
func (c *chromium) start(lifetime, startup context.Context, binaries []string, hostHTML string, theme Theme, tools toolCaller) (*cdpTab, error) {
	var lastErr, retryableErr error
	for _, binary := range binaries {
		b, err := startBrowser(lifetime, startup, binary, c.config, c.options)
		if err == nil {
			var t *cdpTab
			if t, err = b.openTab(startup, hostHTML, theme, tools); err == nil {
				c.browser = b
				return t, nil
			}
			b.close()
			err = launchError(lifetime, startup, err)
		}
		lastErr = err
		if retryableErr == nil && !browserCannotRun(err) {
			retryableErr = err
		}
		if startup.Err() != nil || lifetime.Err() != nil {
			return nil, err
		}
	}
	return nil, cmp.Or(retryableErr, lastErr)
}

// close stops the browser; a later tab starts another.
func (c *chromium) close() {
	c.gate <- struct{}{}
	if c.browser != nil {
		c.browser.close()
		c.browser = nil
	}
	<-c.gate
}

// permanentStartSubstrings identify Chromium startup failures that cannot
// succeed on retry (such as sandbox restrictions in root containers, missing
// shared libraries, or incompatible binaries).
//
// NOTE: matches common English Chromium/OS loader diagnostics; enterprise
// DevTools policy denials or non-English Win32 loader messages fall back to
// retryable failures rather than adding platform-specific errno files.
var permanentStartSubstrings = []string{
	"--no-sandbox",
	"sandbox",
	"cannot open shared object",
	"error while loading shared libraries",
	"exec format error",
	"bad cpu type in executable",
	"not a valid win32 application",
	"not compatible with the version of windows",
	"bad exe format",
}

// transientStart are exec errors from a system short of resources.
var transientStart = []error{syscall.EAGAIN, syscall.ENOMEM, syscall.ETXTBSY, syscall.EMFILE, syscall.ENFILE}

// browserCannotRun reports whether err shows Chromium cannot run here: it is
// missing or not executable, or the loader or sandbox refused it. Any other
// start failure, such as a system short of resources or an unexplained early
// exit (an OOM kill), may pass on a later try.
func browserCannotRun(err error) bool {
	var start *startError
	if !errors.As(err, &start) {
		return false
	}
	switch {
	case errors.Is(start.err, os.ErrNotExist) || errors.Is(start.err, exec.ErrNotFound) || errors.Is(start.err, syscall.ENOEXEC):
		return true
	case errors.Is(start.err, os.ErrPermission) || errors.Is(start.err, syscall.EISDIR) || errors.Is(start.err, syscall.ENOTDIR):
		return true
	case slices.ContainsFunc(transientStart, func(e error) bool { return errors.Is(start.err, e) }):
		return false
	}
	msg := strings.ToLower(start.err.Error())
	return slices.ContainsFunc(permanentStartSubstrings, func(sub string) bool {
		return strings.Contains(msg, sub)
	})
}
