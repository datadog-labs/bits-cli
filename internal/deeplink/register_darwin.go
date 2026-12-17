package deeplink

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strings"

	"github.com/gofrs/flock"

	"github.com/datadog-labs/bits-cli/internal/terminal"
)

const (
	// handlerVersion is the applet's CFBundleVersion, and a change makes
	// existing installations register again. Stays at 1 until registration
	// is on by default; bump only when the generated handler changes after
	// that.
	handlerVersion = 1
	osacompile     = "/usr/bin/osacompile"
	osascript      = "/usr/bin/osascript"
	codesign       = "/usr/bin/codesign"
	dscl           = "/usr/bin/dscl"
	lsregister     = "/System/Library/Frameworks/CoreServices.framework/Versions/A/Frameworks/LaunchServices.framework/Versions/A/Support/lsregister"
	// defaultShell is the login shell of a new macOS account.
	defaultShell = "/bin/zsh"
	// handlerQuery prints the path of the app Launch Services opens links
	// with, or nothing when no app claims the scheme.
	handlerQuery = `ObjC.import("AppKit");
const app = $.NSWorkspace.sharedWorkspace.URLForApplicationToOpenURL($.NSURL.URLWithString("` + scheme + `://` + host + `"));
app.isNil() ? "" : app.path.js;`
)

// linkTerminal names the terminal links open in from the app a person opened,
// not the innermost terminal: inherited markers could belong to a tmux
// server's first client. Any other terminal gives "", which keeps the
// previous one (Terminal at first).
//
// NOTE: a first registration from an unknown terminal stamps "", so a later
// chat in Terminal rebuilds the same applet once.
func linkTerminal() string {
	switch terminal.Program(os.Getenv) {
	case "iterm2":
		return iTerm2
	case "apple-terminal":
		return appleTerminal
	}
	return ""
}

// prepareHandler returns the applet's source for executable and terminal, the
// bundle in ~/Applications it is built into, and for iTerm2 the login shell
// it runs bits through.
func prepareHandler(executable, terminal string) (string, []byte, string, error) {
	var shell string
	if terminal == iTerm2 {
		shell = loginShell()
	}
	script, err := handlerScript(executable, terminal, shell)
	if err != nil {
		return "", nil, "", err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", nil, "", err
	}
	return filepath.Join(home, "Applications", appName), []byte(script), shell, nil
}

// loginShell is the shell iTerm2 links run bits through: the account's login
// shell, else SHELL, else the default, taking the first that validShell
// accepts. Any lookup that fails moves on to the next.
//
// NOTE: the lookup runs on every check of an iTerm2 registration, since
// prepare runs before the stamp is compared.
//
// NOTE: prepare has no context; runTool's timeout bounds the lookup.
func loginShell() string {
	etcShells, err := os.ReadFile("/etc/shells")
	if err != nil {
		return defaultShell
	}
	var candidates []string
	if u, err := user.Current(); err == nil {
		// dscl prints "UserShell: /bin/zsh".
		if out, err := runTool(context.Background(), dscl, ".", "-read", "/Users/"+u.Username, "UserShell"); err == nil {
			if shell, ok := strings.CutPrefix(strings.TrimSpace(string(out)), "UserShell:"); ok {
				candidates = append(candidates, strings.TrimSpace(shell))
			}
		}
	}
	candidates = append(candidates, os.Getenv("SHELL"))
	for _, shell := range candidates {
		if validShell(shell, string(etcShells)) {
			return shell
		}
	}
	return defaultShell
}

// installHandler builds the applet from script at target and registers it
// with Launch Services. It reports whether links open with it: Bits never
// takes the scheme from an app the user chose, and macOS has no command to do
// so.
//
// NOTE: links that arrive while the old applet is replaced find no handler.
func installHandler(ctx context.Context, target string, script []byte) (mimeDefault bool, err error) {
	apps := filepath.Dir(target)
	if err := os.MkdirAll(apps, 0o755); err != nil {
		return false, err
	}
	// Chats with different config directories take different locks in ensure
	// but share this bundle, and one replacing it under another breaks links.
	// A busy bundle leaves the stamp unverified, so the next chat retries.
	lock := flock.New(filepath.Join(apps, "."+filepath.Base(target)+".lock"))
	locked, err := lock.TryLock()
	if err != nil {
		return false, fmt.Errorf("lock %s: %w", target, err)
	}
	if !locked {
		return false, nil
	}
	defer func() {
		if unlockErr := lock.Unlock(); unlockErr != nil {
			err = errors.Join(err, fmt.Errorf("unlock %s: %w", target, unlockErr))
		}
	}()
	// A fixed staging name keeps a repeated failure's message the same.
	staging := filepath.Join(apps, "."+filepath.Base(target))
	if err := os.RemoveAll(staging); err != nil {
		return false, err
	}
	if err := buildApp(ctx, staging, script); err != nil {
		return false, errors.Join(err, os.RemoveAll(staging))
	}
	if err := os.RemoveAll(target); err != nil {
		return false, errors.Join(err, os.RemoveAll(staging))
	}
	if err := os.Rename(staging, target); err != nil {
		return false, errors.Join(err, os.RemoveAll(staging))
	}
	if _, err := runTool(ctx, lsregister, "-f", target); err != nil {
		return false, err
	}
	return opensLinks(ctx, target)
}

// buildApp compiles script into the applet at app. The source goes in line by
// line, so a compile error names no temporary file.
func buildApp(ctx context.Context, app string, script []byte) error {
	args := []string{"-o", app}
	for line := range strings.Lines(string(script)) {
		args = append(args, "-e", strings.TrimSuffix(line, "\n"))
	}
	if _, err := runTool(ctx, osacompile, args...); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(app, "Contents", "Info.plist"), []byte(infoPlist(handlerVersion)), 0o644); err != nil {
		return err
	}
	// The new Info.plist breaks osacompile's signature, and Apple Silicon
	// refuses to launch a bundle whose seal is broken.
	_, err := runTool(ctx, codesign, "--force", "--sign", "-", app)
	return err
}

// opensLinks reports whether Launch Services opens the scheme with app.
func opensLinks(ctx context.Context, app string) (bool, error) {
	out, err := runTool(ctx, osascript, "-l", "JavaScript", "-e", handlerQuery)
	if err != nil {
		return false, err
	}
	handler := strings.TrimSpace(string(out))
	if handler == "" {
		return false, nil
	}
	got, err := os.Stat(handler)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	want, err := os.Stat(app)
	if err != nil {
		return false, err
	}
	return os.SameFile(got, want), nil
}
