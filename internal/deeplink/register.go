package deeplink

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/datadog-labs/bits-cli/internal/config"
	"github.com/datadog-labs/bits-cli/internal/update"
	"github.com/gofrs/flock"
)

const (
	stampFile = "deeplink.json"
	// maxReason bounds the error text kept to recognize a repeated failure.
	maxReason = 200
)

// stamp records the last registration, so a chat redoes it only when the
// binary, the terminal, the login shell, the handler or where it goes
// changed, or when the last one was incomplete.
//
// NOTE: config directories, through BITS_CONFIG_DIR, that register different
// binaries take the handler from each other: on Windows each chat rewrites it,
// elsewhere the last to register keeps it until another's binary changes.
type stamp struct {
	Executable string `json:"executable"`
	// Terminal is the terminal the handler opens links in, where the OS lets
	// Bits choose it.
	Terminal string `json:"terminal,omitempty"`
	// Shell is the login shell the handler runs bits through, where it runs
	// one.
	Shell          string `json:"shell,omitempty"`
	HandlerVersion int    `json:"handler_version"`
	Scheme         string `json:"scheme"`
	// Target is where the handler is installed, such as the desktop entry.
	Target string `json:"target"`
	// MimeDefault records that the handler for Executable is the default. It
	// is false from before an install changes anything until it succeeds.
	MimeDefault bool `json:"mime_default"`
	// Failure identifies the last failure already reported, so the next chats
	// retry it without printing it again.
	Failure string `json:"failure,omitempty"`
}

// handler is how this OS registers links. prepare checks that executable can
// be registered to open links in terminal without changing anything and
// returns where its handler goes, what it holds and the login shell it runs
// bits through, if any; install puts it there and reports whether it became
// the default; present reports whether it is still there, with an error
// wrapping fs.ErrNotExist when it is not.
type handler struct {
	prepare func(executable, terminal string) (target string, entry []byte, shell string, err error)
	install func(ctx context.Context, target string, entry []byte) (mimeDefault bool, err error)
	present func(target string, entry []byte) error
}

// Register makes the running binary the handler of datadog-bits-cli:// links
// unless it already is. It returns an error only the first time a given
// failure happens.
func Register(ctx context.Context) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate bits: %w", err)
	}
	exe, isTransient, err := locate(exe, os.TempDir(), update.ResolveExecutable)
	if err != nil {
		return err
	}
	if isTransient {
		return nil
	}
	dir, err := config.Dir()
	if err != nil {
		return err
	}
	return ensure(ctx, dir, exe, linkTerminal(), handler{prepare: prepareHandler, install: installHandler, present: handlerPresent})
}

// locate returns the path to register for executable, as resolve finds it,
// and whether it is a transient build.
func locate(executable, tempDir string, resolve func(string) (string, error)) (path string, isTransient bool, err error) {
	resolved, err := resolve(executable)
	switch {
	case err == nil:
		executable = resolved
	// A share may let bits run but deny opening it to find its final path;
	// the absolute path it started from still runs it.
	case errors.Is(err, fs.ErrPermission) && filepath.IsAbs(executable):
	default:
		return "", false, fmt.Errorf("locate bits: %w", err)
	}
	// A temporary directory that does not resolve is compared as given
	// rather than failing registration.
	if resolved, err := resolve(tempDir); err == nil {
		tempDir = resolved
	}
	return executable, transient(executable, tempDir), nil
}

// transient reports whether executable is a build that is deleted when it
// exits, such as one go run or go test made, even of a release: registering
// it would leave links pointing at nothing.
func transient(executable, tempDir string) bool {
	if rel, err := filepath.Rel(tempDir, executable); err == nil && filepath.IsLocal(rel) {
		return true
	}
	for part := range strings.SplitSeq(executable, string(filepath.Separator)) {
		// Go names its build directories go-build followed by digits.
		if digits, ok := strings.CutPrefix(part, "go-build"); ok && digits != "" && strings.Trim(digits, "0123456789") == "" {
			return true
		}
	}
	return false
}

// ensure installs the handler for executable and terminal unless the stamp in
// dir shows it is in place. An empty terminal keeps the previous one. When it
// did not become the default, the next chat tries again.
func ensure(ctx context.Context, dir, executable, terminal string, h handler) (err error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// Another chat registering the same handler does the work; this one never
	// waits for it and checks again next time.
	lock := flock.New(filepath.Join(dir, stampFile+".lock"))
	locked, err := lock.TryLock()
	if err != nil {
		return fmt.Errorf("lock link registration: %w", err)
	}
	if !locked {
		return nil
	}
	defer func() {
		if unlockErr := lock.Unlock(); unlockErr != nil {
			err = errors.Join(err, fmt.Errorf("unlock link registration: %w", unlockErr))
		}
	}()

	path := filepath.Join(dir, stampFile)
	prev := loadStamp(path)
	installErr := replaceHandler(ctx, path, prev, executable, terminal, h)
	// A chat that ended and cut the install short did not fail: the stamp
	// is unverified, so the next chat retries.
	if installErr == nil || ctx.Err() != nil {
		return nil
	}
	failure := failureKey(executable, installErr)
	if failure == prev.Failure {
		return nil
	}
	// The saved stamp says what changed before the failure: nothing, or the
	// handler, if replaceHandler got far enough to mark it unverified.
	failed := loadStamp(path)
	failed.Failure = failure
	return errors.Join(installErr, saveStamp(path, failed))
}

// replaceHandler installs the handler for executable unless prev shows it in
// place. Before anything changes, it saves prev as no longer vouching that its
// handler is the default, so a stamp that no longer describes the installed
// handler never matches: a rollback to the previous binary after an
// interrupted install registers again.
func replaceHandler(ctx context.Context, path string, prev stamp, executable, terminal string, h handler) error {
	terminal = cmp.Or(terminal, prev.Terminal)
	target, entry, shell, err := h.prepare(executable, terminal)
	if err != nil {
		return err
	}
	want := stamp{Executable: executable, Terminal: terminal, Shell: shell, HandlerVersion: handlerVersion, Scheme: scheme, Target: target, MimeDefault: true}
	current := prev
	current.Failure = ""
	// A stamp vouches only for a handler that is still there: the user may
	// have deleted it, or a chat with another config directory may have
	// replaced it and failed midway.
	if current == want {
		err := h.present(target, entry)
		if err == nil {
			return nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	unverified := prev
	unverified.MimeDefault = false
	if err := saveStamp(path, unverified); err != nil {
		return err
	}
	mimeDefault, err := h.install(ctx, target, entry)
	if err != nil {
		return err
	}
	want.MimeDefault = mimeDefault
	return saveStamp(path, want)
}

// failureKey identifies a failure by what failed and why, so the same failure
// is reported once while a new binary or a new reason is reported again.
func failureKey(executable string, err error) string {
	reason, _, _ := strings.Cut(err.Error(), "\n")
	if len(reason) > maxReason {
		reason = reason[:maxReason]
	}
	// JSON would replace invalid UTF-8, and the key would never match again.
	reason = strings.ToValidUTF8(reason, "")
	return fmt.Sprintf("%s v%d: %s", executable, handlerVersion, reason)
}

// loadStamp treats a missing or corrupt stamp as no registration.
func loadStamp(path string) stamp {
	var s stamp
	raw, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(raw, &s) != nil {
		return stamp{}
	}
	return s
}

func saveStamp(path string, s stamp) error {
	raw, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return writeFile(path, raw)
}

// writeFile replaces path atomically so readers never see a partial file. The
// temporary name has no .desktop suffix, so launchers ignore it.
//
// NOTE: a process that exits mid-write leaves its temporary file behind, which
// is harmless for the same reason.
func writeFile(path string, data []byte) (err error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".deeplink-*.tmp")
	if err != nil {
		return replaceError(path, err)
	}
	defer func() {
		if err == nil {
			return
		}
		if removeErr := os.Remove(f.Name()); removeErr != nil {
			err = errors.Join(err, removeErr)
		}
	}()
	if _, err := f.Write(data); err != nil {
		return errors.Join(replaceError(path, err), f.Close())
	}
	if err := f.Close(); err != nil {
		return replaceError(path, err)
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return replaceError(path, err)
	}
	return nil
}

// replaceError names path instead of the random temporary file, so a failure
// that repeats reads the same and is reported once.
func replaceError(path string, err error) error {
	if inner := errors.Unwrap(err); inner != nil {
		err = inner
	}
	return fmt.Errorf("replace %s: %w", path, err)
}
