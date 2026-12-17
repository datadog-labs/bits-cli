package viz

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"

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
