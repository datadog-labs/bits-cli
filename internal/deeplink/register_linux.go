package deeplink

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// handlerVersion changes whenever desktopEntry or installHandler does, so
	// existing installations register again.
	handlerVersion = 2
	desktopFile    = "datadog-bits-cli-url-handler.desktop"
	toolTimeout    = 10 * time.Second
	// toolWaitDelay bounds the wait for output after a tool is killed: killing
	// a script such as xdg-mime leaves the processes it started holding the
	// output pipe, which would otherwise delay the end of the chat.
	toolWaitDelay = time.Second
)

// installHandler writes a desktop entry for executable and makes it the
// default handler of the scheme. Without xdg-mime the entry is written but not
// the default, which the caller retries.
//
// NOTE: without a terminal emulator the launcher fails silently, and a path
// with reserved characters does not open through xdg-open's fallback for
// sessions without a desktop environment.
func installHandler(ctx context.Context, executable string) (bool, error) {
	entry, err := desktopEntry(executable)
	if err != nil {
		return false, err
	}
	dir, err := applicationsDir()
	if err != nil {
		return false, err
	}
	if err := writeFile(filepath.Join(dir, desktopFile), []byte(entry)); err != nil {
		return false, err
	}
	mimeDefault := true
	if err := runTool(ctx, "xdg-mime", "default", desktopFile, "x-scheme-handler/"+scheme); errors.Is(err, exec.ErrNotFound) {
		mimeDefault = false
	} else if err != nil {
		return false, err
	}
	// Only some launchers need the cache this refreshes.
	if err := runTool(ctx, "update-desktop-database", dir); err != nil && !errors.Is(err, exec.ErrNotFound) {
		return false, err
	}
	return mimeDefault, nil
}

// applicationsDir follows the XDG Base Directory spec, which says to ignore a
// relative XDG_DATA_HOME.
func applicationsDir() (string, error) {
	if data := os.Getenv("XDG_DATA_HOME"); filepath.IsAbs(data) {
		return filepath.Join(data, "applications"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "share", "applications"), nil
}

func runTool(ctx context.Context, name string, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, toolTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = toolWaitDelay
	out, err := cmd.CombinedOutput()
	// ErrWaitDelay means the tool exited successfully but left a child holding
	// its output; only the exit status matters.
	if err == nil || errors.Is(err, exec.ErrWaitDelay) {
		return nil
	}
	if out = bytes.TrimSpace(out); len(out) > 0 {
		return fmt.Errorf("%s: %w: %s", name, err, out)
	}
	return fmt.Errorf("%s: %w", name, err)
}

// desktopEntry leaves %u unquoted because the spec forbids field codes inside
// quotes; launchers expand it to exactly one argument without a shell.
// Terminal=true lets glib, KDE and xdg-open pick the terminal, where a wrapper
// command would add a second layer of quoting.
func desktopEntry(executable string) (string, error) {
	exe, err := execArg(executable)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf(`[Desktop Entry]
Type=Application
Name=Bits CLI
Exec=%s deep-link %%u
Terminal=true
NoDisplay=true
MimeType=x-scheme-handler/%s;
`, exe, scheme), nil
}

// execReserved are the characters the Desktop Entry spec requires quoting in
// an Exec argument.
const execReserved = " \"'\\><~|&;$*?#()`"

var execQuoter = strings.NewReplacer(`"`, `\"`, "`", "\\`", `$`, `\$`, `\`, `\\`)

// execArg encodes path as the program of an Exec key. A path without reserved
// characters stays unquoted because xdg-open's fallback for sessions without a
// desktop environment splits Exec on whitespace and keeps quotes.
func execArg(path string) (string, error) {
	if !utf8.ValidString(path) {
		return "", fmt.Errorf("bits path %q is not valid UTF-8", path)
	}
	if strings.IndexFunc(path, unicode.IsControl) >= 0 {
		return "", fmt.Errorf("bits path %q contains control characters", path)
	}
	// The spec escapes % as %%, but glib looks the program up before expanding
	// it, finds no such file, and refuses to launch the entry.
	if strings.Contains(path, "%") {
		return "", fmt.Errorf("bits path %q contains %%, which Linux launchers cannot run", path)
	}
	if strings.ContainsAny(path, execReserved) {
		path = `"` + execQuoter.Replace(path) + `"`
	}
	// Exec is a string value, which escapes backslashes once more.
	return strings.ReplaceAll(path, `\`, `\\`), nil
}
