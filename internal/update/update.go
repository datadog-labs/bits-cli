// Package update checks cached release information and refreshes it in the
// background. It installs an update only through Upgrade, on explicit request.
package update

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/datadog-labs/bits-cli/internal/config"
	"github.com/datadog-labs/bits-cli/internal/version"
	"golang.org/x/mod/semver"
)

// InstallGuide lists the installations that update themselves.
const InstallGuide = "https://github.com/datadog-labs/bits-cli/blob/main/INSTALL.md"

const (
	ttl          = 24 * time.Hour
	postponement = 24 * time.Hour
)

var (
	// ErrUnsupportedInstallation means no supported installation backend was found.
	ErrUnsupportedInstallation = errors.New("automatic updates are unavailable for this installation; to get them, reinstall Bits: " + InstallGuide)
	// errInvalidVersion means version information is missing, ambiguous, or unsupported.
	errInvalidVersion = errors.New("invalid update version")
)

type backend interface {
	Name() string
	LatestVersion(context.Context) (string, error)
	Upgrade(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer) error
	launcher() string
}

// Checker owns update state for the detected installation backend.
type Checker struct {
	backend backend
	path    string
	once    sync.Once
	mu      sync.Mutex
}

// Offer describes the update available at startup and the user's choices.
// Latest is empty when there is no newer release to offer.
type Offer struct {
	Current, Latest string
	Postpone, Skip  func() error
}

// New always returns a checker. It is unavailable when the binary was not
// installed by a supported backend (a development build, go install), or the
// executable or config directory cannot be located. The config directory
// failure surfaces through sign-in anyway.
func New() *Checker {
	c := &Checker{}
	executable, err := os.Executable()
	if err != nil {
		return c
	}
	b, err := detectBackend(executable, version.Build())
	if err != nil {
		return c
	}
	dir, err := config.Dir()
	if err != nil {
		return c
	}
	c.backend = b
	c.path = filepath.Join(dir, "update.json")
	return c
}

// Launcher returns the stable launcher path for a verified Homebrew or
// standalone installation when it resolves to executable, and executable
// otherwise. On Linux, os.Executable follows symlinks to the versioned binary,
// which disappears once a later upgrade prunes old copies.
func Launcher(executable string) string {
	return launcher(executable, version.Build())
}

func launcher(executable, buildVersion string) string {
	b, err := detectBackend(executable, buildVersion)
	if err != nil {
		return executable
	}
	candidate := b.launcher()
	resolvedExe, err := ResolveExecutable(executable)
	if err != nil {
		return executable
	}
	resolvedCandidate, err := ResolveExecutable(candidate)
	if err != nil || resolvedCandidate != resolvedExe {
		return executable
	}
	return candidate
}

// detectBackend finds the installer that owns the running executable.
func detectBackend(executable, buildVersion string) (backend, error) {
	b, homebrewErr := detectHomebrew(executable)
	if homebrewErr == nil {
		return b, nil
	}
	b, standaloneErr := detectStandalone(executable, buildVersion)
	if standaloneErr == nil {
		return b, nil
	}
	return nil, errors.Join(homebrewErr, standaloneErr)
}

// Offer returns nil for an unsupported installation. With check enabled, it
// includes the cached newer release, if any, for the startup prompt.
func (c *Checker) Offer(ctx context.Context, check bool) *Offer {
	if c.backend == nil {
		return nil
	}
	offer := &Offer{Current: version.Build(), Postpone: c.postpone}
	if check {
		offer.Latest = c.check(ctx, offer.Current)
	}
	offer.Skip = func() error { return c.exclude(offer.Latest) }
	return offer
}

// check returns the cached newer version unless it is excluded or postponed,
// or an empty string. It starts at most one background refresh per Checker
// when state is missing or expired. The result of that refresh is only used on
// a later call or launch. No network work is awaited, including on shutdown;
// cancellation stops the best-effort refresh.
func (c *Checker) check(ctx context.Context, current string) string {
	if c.backend == nil || !version.IsStable(current) {
		return ""
	}
	s, now := c.load(), time.Now()
	if s.stale(now) {
		c.once.Do(func() { go func() { _ = c.refresh(ctx) }() })
	}
	if version.IsStable(s.LatestVersion) && semver.Compare(s.LatestVersion, current) > 0 &&
		s.LatestVersion != s.ExcludedVersion && !s.postponed(now) {
		return s.LatestVersion
	}
	return ""
}

// Upgrade installs the latest release in the foreground with the installer
// attached to the given streams, so call it only once the TUI has released
// the terminal. The running process keeps the old binary; the new version
// starts on the next launch. Canceling ctx stops a standalone installer and
// its downloads; staging and atomic activation keep the current release usable.
// Homebrew finishes its own installation once it starts.
// Every attempt postpones the offer, like postpone: a failed or declined one,
// and one where brew exits 0 without installing (a pinned formula, auto-update
// disabled). After a real upgrade the postponement has no effect. Brew's output
// has the last word because an exit code of 0 does not guarantee an install.
func (c *Checker) Upgrade(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer) error {
	if c.backend == nil {
		return ErrUnsupportedInstallation
	}
	err := c.backend.Upgrade(ctx, stdin, stdout, stderr)
	// The state file is a cache: failing to write it, as when another bits on
	// Windows holds it open, must not fail an upgrade that worked.
	if postponeErr := c.postpone(); postponeErr != nil {
		_, _ = fmt.Fprintf(stderr, "Warning: %v\n", postponeErr)
	}
	if err != nil {
		return fmt.Errorf("update Bits: %w", err)
	}
	return nil
}

func (c *Checker) refresh(ctx context.Context) error {
	latest, err := c.backend.LatestVersion(ctx)
	if err != nil {
		return fmt.Errorf("check %s update: %w", c.backend.Name(), err)
	}
	if !version.IsStable(latest) {
		return fmt.Errorf("%w: %s returned %q", errInvalidVersion, c.backend.Name(), latest)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.load()
	s.LatestVersion = latest
	s.CheckedAt = time.Now().UTC()
	return c.save(s)
}
