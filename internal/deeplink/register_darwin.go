package deeplink

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const (
	// handlerVersion changes whenever handlerScript, infoPlist or
	// installHandler does, so existing installations register again; it
	// matches the applet's CFBundleVersion.
	handlerVersion = 1
	osacompile     = "/usr/bin/osacompile"
	osascript      = "/usr/bin/osascript"
	codesign       = "/usr/bin/codesign"
	lsregister     = "/System/Library/Frameworks/CoreServices.framework/Versions/A/Frameworks/LaunchServices.framework/Versions/A/Support/lsregister"
	// handlerQuery prints the path of the app Launch Services opens links
	// with, or nothing when no app claims the scheme.
	handlerQuery = `ObjC.import("AppKit");
const app = $.NSWorkspace.sharedWorkspace.URLForApplicationToOpenURL($.NSURL.URLWithString("` + scheme + `://` + host + `"));
app.isNil() ? "" : app.path.js;`
)

func linkTerminal() string { return terminalFor(os.Getenv("TERM_PROGRAM")) }

// prepareHandler returns the applet's source for executable and terminal, and
// the bundle in ~/Applications it is built into.
func prepareHandler(executable, terminal string) (string, []byte, error) {
	script, err := handlerScript(executable, terminal)
	if err != nil {
		return "", nil, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", nil, err
	}
	return filepath.Join(home, "Applications", appName), []byte(script), nil
}

// installHandler builds the applet from script at target and registers it
// with Launch Services. It reports whether links open with it: Bits never
// takes the scheme from an app the user chose, and macOS has no command to do
// so.
//
// NOTE: links that arrive while the old applet is replaced find no handler.
func installHandler(ctx context.Context, target string, script []byte) (bool, error) {
	apps := filepath.Dir(target)
	// A fixed staging name keeps a repeated failure's message the same, and
	// the lock in ensure keeps chats from building it at once.
	staging := filepath.Join(apps, "."+filepath.Base(target))
	if err := os.RemoveAll(staging); err != nil {
		return false, err
	}
	if err := os.MkdirAll(apps, 0o755); err != nil {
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
