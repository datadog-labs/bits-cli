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
	// locateFailed starts the error of a binary that does not resolve.
	locateFailed = "locate bits"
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
		return fmt.Errorf("%s: %w", locateFailed, err)
	}
	dir, err := config.Dir()
	if err != nil {
		return err
	}
	return register(ctx, dir, exe, os.TempDir(), update.ResolveExecutable, handler{prepare: prepareHandler, install: installHandler, present: handlerPresent})
}

// register installs the handler for executable, as resolve finds it, unless
// it is transient. A failure to resolve it is reported once, like a failed
// install, under the unresolved path.
func register(ctx context.Context, dir, executable, tempDir string, resolve func(string) (string, error), h handler) error {
	resolved, isTransient, err := locate(executable, tempDir, resolve)
	if err != nil {
		return withLock(dir, func(path string) error { return reportOnce(path, executable, err) })
	}
	if isTransient {
		return nil
	}
	// NOTE: clearing takes the registration lock apart from ensure and skips
	// when another chat holds it, so a chat racing another can leave a
	// recovered failure marked reported; the next identical failure is then
	// not shown again. Links keep working; accepted as rare.
	if err := withLock(dir, func(path string) error {
		clearLocateFailure(path, executable)
		return nil
	}); err != nil {
		return err
	}
	return ensure(ctx, dir, resolved, linkTerminal(), h)
}

// clearLocateFailure forgets that executable did not resolve, now that it
// does, so the failure is reported again if it comes back. Failures of other
// binaries, and install failures, stay recorded so they are still reported
// once.
func clearLocateFailure(path, executable string) {
	s := loadStamp(path)
	if !strings.HasPrefix(s.Failure, failurePrefix(executable)+locateFailed+": ") {
		return
	}
	s.Failure = ""
	if err := saveStamp(path, s); err != nil {
		// NOTE: a stamp that cannot be saved keeps the failure, which is then
		// not reported again if it comes back. That beats failing a
		// registration that works.
		return
	}
}

// locate returns the path to register for executable, as resolve finds it,
// and whether it is a transient build.
//
// NOTE: if Windows refuses to resolve bits.exe (for example, no rights to
// query a parent folder on a share), registration is skipped and the error is
// reported once.
func locate(executable, tempDir string, resolve func(string) (string, error)) (path string, isTransient bool, err error) {
	resolved, err := resolve(executable)
	if err != nil {
		return "", false, fmt.Errorf("%s: %w", locateFailed, err)
	}
	// A temporary directory that does not resolve is compared as given
	// rather than failing registration.
	if resolved, err := resolve(tempDir); err == nil {
		tempDir = resolved
	}
	return resolved, transient(resolved, tempDir), nil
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
func ensure(ctx context.Context, dir, executable, terminal string, h handler) error {
	return withLock(dir, func(path string) error {
		installErr := replaceHandler(ctx, path, loadStamp(path), executable, terminal, h)
		// A chat that ended and cut the install short did not fail: the
		// stamp is unverified, so the next chat retries.
		if installErr == nil || ctx.Err() != nil {
			return nil
		}
		return reportOnce(path, executable, installErr)
	})
}

// withLock runs f with the stamp's path in dir unless another chat holds the
// registration lock. That chat does the work; this one never waits for it and
// checks again next time.
func withLock(dir string, f func(path string) error) (err error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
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
	return f(filepath.Join(dir, stampFile))
}

// reportOnce returns err unless the stamp at path shows it was already
// reported for executable, and records it there. Only the failure changes:
// the rest of the stamp is whatever was saved before err.
func reportOnce(path, executable string, err error) error {
	failure := failureKey(executable, err)
	s := loadStamp(path)
	if failure == s.Failure {
		return nil
	}
	s.Failure = failure
	return errors.Join(err, saveStamp(path, s))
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
	return failurePrefix(executable) + reason
}

// failurePrefix starts the key of every failure of executable.
func failurePrefix(executable string) string {
	return fmt.Sprintf("%s v%d: ", executable, handlerVersion)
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
