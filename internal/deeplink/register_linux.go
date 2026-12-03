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
	"syscall"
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
	// toolWaitDelay bounds the wait for output once a tool exited or was
	// killed: a process it started outside its process group, or one left
	// behind by a tool that exited, may hold the output pipe and would
	// otherwise delay the end of the chat.
	toolWaitDelay = time.Second
)

// prepareHandler returns the desktop entry for executable and the path it
// goes to.
func prepareHandler(executable string) (string, []byte, error) {
	entry, err := desktopEntry(executable)
	if err != nil {
		return "", nil, err
	}
	dir, err := applicationsDir()
	if err != nil {
		return "", nil, err
	}
	return filepath.Join(dir, desktopFile), []byte(entry), nil
}

// installHandler writes the desktop entry to target and makes it the default
// handler of the scheme. Without xdg-mime the entry is written but not the
// default, which the caller retries.
//
// NOTE: without a terminal emulator the launcher fails silently, and a path
// with reserved characters does not open through xdg-open's fallback for
// sessions without a desktop environment.
func installHandler(ctx context.Context, target string, entry []byte) (bool, error) {
	if err := writeFile(target, entry); err != nil {
		return false, err
	}
	mime := "x-scheme-handler/" + scheme
	_, err := runTool(ctx, "xdg-mime", "default", desktopFile, mime)
	if err != nil && !errors.Is(err, exec.ErrNotFound) {
		return false, err
	}
	defaultSet := err == nil
	// Only some launchers need the cache this refreshes.
	if _, err := runTool(ctx, "update-desktop-database", filepath.Dir(target)); err != nil && !errors.Is(err, exec.ErrNotFound) {
		return false, err
	}
	if !defaultSet {
		return false, nil
	}
	// xdg-mime can exit 0 without the default taking effect, so ask which
	// handler is in effect. A failing query, such as KDE's exit 4 when no
	// handler matches, means the default is not ours yet: the next chat
	// retries.
	out, err := runTool(ctx, "xdg-mime", "query", "default", mime)
	return err == nil && string(bytes.TrimSpace(out)) == desktopFile, nil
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

// runTool runs a tool and returns its standard output, which stays free of
// the warnings tools print on standard error.
func runTool(ctx context.Context, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, toolTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	// Tools such as xdg-mime are scripts that start more processes; a process
	// group lets cancellation kill them all, not only the script.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = toolWaitDelay
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		// The tool exited successfully but left processes holding its output:
		// only the exit status matters, and the processes end as they would
		// on cancellation. Linux does not reuse a group ID while a member
		// lives.
		if killErr := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); killErr != nil && !errors.Is(killErr, syscall.ESRCH) {
			return nil, fmt.Errorf("%s: %w", name, killErr)
		}
		return stdout.Bytes(), nil
	}
	if err == nil {
		return stdout.Bytes(), nil
	}
	// Tools explain a failure on standard error, but some only print usage.
	diagnostics := bytes.TrimSpace(stderr.Bytes())
	if len(diagnostics) == 0 {
		diagnostics = bytes.TrimSpace(stdout.Bytes())
	}
	if len(diagnostics) > 0 {
		return nil, fmt.Errorf("%s: %w: %s", name, err, diagnostics)
	}
	return nil, fmt.Errorf("%s: %w", name, err)
}

// desktopEntry leaves %u unquoted because the spec forbids field codes inside
// quotes; launchers expand it to exactly one argument without a shell.
// Terminal=true lets glib, KDE and xdg-open pick the terminal, where a wrapper
// command would add a second layer of quoting.
//
// NOTE: older upstream xdg-open (without Debian's #964877 change), used with
// no desktop environment, ignores Terminal=true, so links open without a
// terminal and fail.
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
// an Exec argument, plus the glob and brace characters [ ] { } for launchers
// that pass Exec through a shell. Tab and newline are rejected instead.
const execReserved = " \"'\\><~|&;$*?#()`[]{}"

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
	// KDE's launcher (KIO DesktopExecParser::executablePath, kio v6.20.0
	// desktopexecparser.cpp) takes the first Exec token without '=' as the
	// program, so a bits path containing '=' would make it run deep-link
	// instead, quoted or not.
	if strings.Contains(path, "=") {
		return "", fmt.Errorf("bits path %q contains =, which KDE cannot run", path)
	}
	if strings.ContainsAny(path, execReserved) {
		path = `"` + execQuoter.Replace(path) + `"`
	}
	// Exec is a string value, which escapes backslashes once more.
	return strings.ReplaceAll(path, `\`, `\\`), nil
}
