package deeplink

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/datadog-labs/bits-cli/internal/config"
	"github.com/gofrs/flock"
)

const (
	stampFile = "deeplink.json"
	// maxReason bounds the error text kept to recognize a repeated failure.
	maxReason = 200
)

// stamp records the last registration, so a chat redoes it only when the
// binary or the handler changed, or when the last one was incomplete.
type stamp struct {
	Executable     string `json:"executable"`
	HandlerVersion int    `json:"handler_version"`
	Scheme         string `json:"scheme"`
	MimeDefault    bool   `json:"mime_default"`
	// Failure identifies the last failure already reported, so the next chats
	// retry it without printing it again.
	Failure string `json:"failure,omitempty"`
}

// Register makes the running binary the handler of datadog-bits-cli:// links
// unless it already is. It returns an error only the first time a given
// failure happens.
func Register(ctx context.Context) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate bits: %w", err)
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return fmt.Errorf("locate bits: %w", err)
	}
	dir, err := config.Dir()
	if err != nil {
		return err
	}
	return ensure(ctx, dir, exe, installHandler)
}

// ensure runs install for executable unless the stamp in dir shows it is done.
// install reports whether the handler became the default; when it did not,
// the next chat tries again.
func ensure(ctx context.Context, dir, executable string, install func(context.Context, string) (bool, error)) (err error) {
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
	if prev.Executable == executable && prev.HandlerVersion == handlerVersion && prev.Scheme == scheme && prev.MimeDefault {
		return nil
	}
	mimeDefault, installErr := install(ctx, executable)
	if installErr == nil {
		return saveStamp(path, stamp{
			Executable:     executable,
			HandlerVersion: handlerVersion,
			Scheme:         scheme,
			MimeDefault:    mimeDefault,
		})
	}
	// The chat ended and cut the install short: that is not a failure.
	if ctx.Err() != nil {
		return nil
	}
	failure := failureKey(executable, installErr)
	if failure == prev.Failure {
		return nil
	}
	// Keep what the last successful install did: it is still in place.
	prev.Failure = failure
	return errors.Join(installErr, saveStamp(path, prev))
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
		return err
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
