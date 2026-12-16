package deeplink

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/gofrs/flock"
)

const testTarget = "/apps/bits.desktop"

// fakeHandler installs nothing; install counts its calls into calls. Its
// handler is present while a file is at the target, on every OS.
func fakeHandler(calls *int, mimeDefault bool, installErr error) handler {
	return handler{
		prepare: func(context.Context, string, string) (string, []byte, string, error) { return testTarget, nil, "", nil },
		install: func(context.Context, string, []byte) (bool, error) {
			*calls++
			return mimeDefault, installErr
		},
		present: func(target string, _ []byte) error {
			_, err := os.Stat(target)
			return err
		},
	}
}

func TestEnsure(t *testing.T) {
	const exe = "/usr/local/bin/bits"
	target := filepath.Join(t.TempDir(), "bits.desktop")
	done := stamp{Executable: exe, HandlerVersion: handlerVersion, Scheme: scheme, Target: target, MimeDefault: true}
	old := stamp{Executable: "/old/bits", HandlerVersion: handlerVersion, Scheme: scheme, Target: target, MimeDefault: true}
	unverifiedOld := *with(old, func(s *stamp) { s.MimeDefault = false })
	failed := errors.New("xdg-mime: exit status 1\nusage: xdg-mime ...")
	failure := fmt.Sprintf("%s v%d: xdg-mime: exit status 1", exe, handlerVersion)
	// A target under a regular file cannot be checked: stat fails with
	// ENOTDIR, not ENOENT.
	underFile := filepath.Join(target, "bits.desktop")
	unchecked := *with(done, func(s *stamp) { s.Target = underFile })

	cases := []struct {
		name       string
		prev       *stamp // nil writes no stamp
		corrupt    bool
		cancel     bool
		lockHeld   bool
		targetGone bool   // the installed handler was deleted
		prepared   string // the target prepare returns; empty means target
		shell      string // the login shell prepare returns
		rawPrev    string // a stamp file written as is
		terminal   string
		mime       bool
		prepareErr error
		installErr error
		wantCalls  int
		wantErr    error
		want       stamp
	}{
		{name: "no stamp", mime: true, wantCalls: 1, want: done},
		{name: "matching stamp", prev: &done, wantCalls: 0, want: done},
		{name: "matching stamp, handler gone", prev: &done, targetGone: true, mime: true, wantCalls: 1, want: done},
		{
			name: "matching stamp, handler unreadable", prev: &unchecked, prepared: underFile, wantCalls: 0, wantErr: syscall.ENOTDIR,
			want: *with(unchecked, func(s *stamp) {
				s.Failure = fmt.Sprintf("%s v%d: stat %s: not a directory", exe, handlerVersion, underFile)
			}),
		},
		{name: "executable changed", prev: &old, mime: true, wantCalls: 1, want: done},
		{name: "handler changed", prev: with(done, func(s *stamp) { s.HandlerVersion++ }), mime: true, wantCalls: 1, want: done},
		{name: "target changed", prev: with(done, func(s *stamp) { s.Target = "/old/apps/bits.desktop" }), mime: true, wantCalls: 1, want: done},
		{name: "matching stamp with reported failure", prev: with(done, func(s *stamp) { s.Failure = "earlier" }), wantCalls: 0, want: *with(done, func(s *stamp) { s.Failure = "earlier" })},
		{name: "corrupt stamp", corrupt: true, mime: true, wantCalls: 1, want: done},
		{name: "matching stamp without default retries", prev: with(done, func(s *stamp) { s.MimeDefault = false }), mime: true, wantCalls: 1, want: done},
		{name: "install without default", wantCalls: 1, want: *with(done, func(s *stamp) { s.MimeDefault = false })},
		{name: "success clears failure", prev: with(old, func(s *stamp) { s.Failure = "earlier" }), mime: true, wantCalls: 1, want: done},
		{
			name: "install fails", prev: &old, installErr: failed, wantCalls: 1, wantErr: failed,
			want: *with(unverifiedOld, func(s *stamp) { s.Failure = failure }),
		},
		{
			name: "same failure again", prev: with(old, func(s *stamp) { s.Failure = failure }), installErr: failed, wantCalls: 1,
			want: *with(unverifiedOld, func(s *stamp) { s.Failure = failure }),
		},
		{
			name: "different failure", prev: with(old, func(s *stamp) { s.Failure = exe + " v1: other" }), installErr: failed, wantCalls: 1, wantErr: failed,
			want: *with(unverifiedOld, func(s *stamp) { s.Failure = failure }),
		},
		{name: "chat ended during prepare", prev: &old, cancel: true, prepareErr: context.Canceled, wantCalls: 0, want: old},
		{name: "chat ended during install", prev: &old, cancel: true, installErr: context.Canceled, wantCalls: 1, want: unverifiedOld},
		{name: "lock held by another chat", lockHeld: true, mime: true, wantCalls: 0},
		{
			name: "shell changed", prev: with(done, func(s *stamp) { s.Shell = "/bin/bash" }), shell: "/bin/zsh", mime: true, wantCalls: 1,
			want: *with(done, func(s *stamp) { s.Shell = "/bin/zsh" }),
		},
		{
			name: "same shell", prev: with(done, func(s *stamp) { s.Shell = "/bin/zsh" }), shell: "/bin/zsh", wantCalls: 0,
			want: *with(done, func(s *stamp) { s.Shell = "/bin/zsh" }),
		},
		{
			name: "stamp from before the shell", wantCalls: 0, want: done,
			rawPrev: fmt.Sprintf(`{"executable":%q,"handler_version":%d,"scheme":%q,"target":%q,"mime_default":true}`, exe, handlerVersion, scheme, target),
		},
		{name: "stamp records terminal", terminal: "b", mime: true, wantCalls: 1, want: *with(done, func(s *stamp) { s.Terminal = "b" })},
		{
			name: "terminal changed", prev: with(done, func(s *stamp) { s.Terminal = "a" }), terminal: "b", mime: true, wantCalls: 1,
			want: *with(done, func(s *stamp) { s.Terminal = "b" }),
		},
		{
			name: "no terminal keeps previous", prev: with(done, func(s *stamp) { s.Terminal = "a" }), wantCalls: 0,
			want: *with(done, func(s *stamp) { s.Terminal = "a" }),
		},
		{
			name: "no terminal reinstalls with previous", prev: with(old, func(s *stamp) { s.Terminal = "a" }), mime: true, wantCalls: 1,
			want: *with(done, func(s *stamp) { s.Terminal = "a" }),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Windows reports a path under a file as not existing.
			if tc.prepared != "" && runtime.GOOS == "windows" {
				t.Skip("Windows has no ENOTDIR")
			}
			dir := filepath.Join(t.TempDir(), "cfg")
			path := filepath.Join(dir, stampFile)
			if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			if !tc.targetGone {
				if err := os.WriteFile(target, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.prev != nil {
				if err := saveStamp(path, *tc.prev); err != nil {
					t.Fatal(err)
				}
			}
			if tc.rawPrev != "" {
				if err := writeFile(path, []byte(tc.rawPrev)); err != nil {
					t.Fatal(err)
				}
			}
			if tc.corrupt {
				if err := writeFile(path, []byte("{")); err != nil {
					t.Fatal(err)
				}
			}
			if tc.lockHeld {
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				held := flock.New(path + ".lock")
				locked, err := held.TryLock()
				if err != nil || !locked {
					t.Fatalf("hold lock = %v, %v", locked, err)
				}
				t.Cleanup(func() {
					if err := held.Unlock(); err != nil {
						t.Error(err)
					}
				})
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancel {
				cancel()
			}
			calls := 0
			h := fakeHandler(&calls, tc.mime, tc.installErr)
			h.prepare = func(prepareCtx context.Context, executable, terminal string) (string, []byte, string, error) {
				if prepareCtx != ctx {
					t.Errorf("prepare got context %v, want %v", prepareCtx, ctx)
				}
				if executable != exe || terminal != tc.want.Terminal {
					t.Errorf("prepare(%q, %q), want prepare(%q, %q)", executable, terminal, exe, tc.want.Terminal)
				}
				if tc.prepareErr != nil {
					return "", nil, "", tc.prepareErr
				}
				return cmp.Or(tc.prepared, target), nil, tc.shell, nil
			}
			err := ensure(ctx, dir, exe, exe, tc.terminal, h)
			if !errors.Is(err, tc.wantErr) || (err == nil) != (tc.wantErr == nil) {
				t.Fatalf("ensure error = %v, want %v", err, tc.wantErr)
			}
			if calls != tc.wantCalls {
				t.Fatalf("install calls = %d, want %d", calls, tc.wantCalls)
			}
			if got := loadStamp(path); got != tc.want {
				t.Fatalf("stamp = %+v, want %+v", got, tc.want)
			}
			if leftovers, err := filepath.Glob(filepath.Join(dir, ".deeplink-*.tmp")); err != nil || len(leftovers) > 0 {
				t.Fatalf("temporary files = %v, %v", leftovers, err)
			}
		})
	}
}

func with(s stamp, change func(*stamp)) *stamp {
	change(&s)
	return &s
}

// An install that fails or is cut off midway may have replaced the handler of
// the binary registered before it, so both binaries must register again.
func TestEnsureAfterInterruptedInstall(t *testing.T) {
	const a, b = "/opt/a/bits", "/opt/b/bits"
	for _, cancelled := range []bool{false, true} {
		for _, next := range []string{a, b} {
			t.Run(fmt.Sprintf("cancelled %v then %s", cancelled, next), func(t *testing.T) {
				dir := t.TempDir()
				calls := 0
				if err := ensure(context.Background(), dir, a, a, "", fakeHandler(&calls, true, nil)); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				interrupted := handler{
					prepare: func(context.Context, string, string) (string, []byte, string, error) { return testTarget, nil, "", nil },
					install: func(context.Context, string, []byte) (bool, error) {
						if cancelled {
							cancel()
						}
						return false, errors.New("interrupted")
					},
				}
				if err := ensure(ctx, dir, b, b, "", interrupted); (err == nil) != cancelled {
					t.Fatalf("interrupted ensure error = %v", err)
				}
				calls = 0
				if err := ensure(context.Background(), dir, next, next, "", fakeHandler(&calls, true, nil)); err != nil || calls != 1 {
					t.Fatalf("ensure %s = %v with %d installs, want one install", next, err, calls)
				}
			})
		}
	}
}

// A failure to write the desktop entry repeats with the same message, which
// names the entry rather than a temporary file, so the second chat does not
// report it again.
func TestEnsureReportsRepeatedWriteFailureOnce(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, apps string)
	}{
		{"destination is a directory", func(t *testing.T, apps string) {
			if err := os.MkdirAll(filepath.Join(apps, "bits.desktop"), 0o700); err != nil {
				t.Fatal(err)
			}
		}},
		{"directory is read-only", func(t *testing.T, apps string) {
			if runtime.GOOS == "windows" || os.Geteuid() == 0 {
				t.Skip("a read-only directory still accepts new files here")
			}
			if err := os.MkdirAll(apps, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.Chmod(apps, 0o700); err != nil {
					t.Error(err)
				}
			})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dir := filepath.Join(root, "cfg")
			apps := filepath.Join(root, "applications")
			entry := filepath.Join(apps, "bits.desktop")
			tc.setup(t, apps)
			h := handler{
				prepare: func(context.Context, string, string) (string, []byte, string, error) {
					return entry, []byte("[Desktop Entry]\n"), "", nil
				},
				install: func(_ context.Context, target string, data []byte) (bool, error) {
					return true, writeFile(target, data)
				},
			}
			err := ensure(context.Background(), dir, "/usr/local/bin/bits", "/usr/local/bin/bits", "", h)
			if err == nil || !strings.HasPrefix(err.Error(), "replace "+entry+": ") {
				t.Fatalf("first ensure error = %v, want it to name %s", err, entry)
			}
			if err := ensure(context.Background(), dir, "/usr/local/bin/bits", "/usr/local/bin/bits", "", h); err != nil {
				t.Fatalf("second ensure error = %v, want the failure reported once", err)
			}
		})
	}
}

func TestTransient(t *testing.T) {
	tmp := filepath.FromSlash("/tmp")
	cases := []struct {
		path string
		want bool
	}{
		{"/tmp/bits", true},
		{"/tmp/x/bits", true},
		{"/home/me/.cache/go-build1234/b001/exe/bits", true},
		{"/var/folders/go-build5678/b001/exe/bits", true},
		{"/usr/local/bin/bits", false},
		{"/home/me/go-builder/bits", false},
		{"/home/me/go-build-tools/bits", false},
		{"/home/me/go-build/bits", false},
		{"/tmpfoo/bits", false},
	}
	for _, tc := range cases {
		if got := transient(filepath.FromSlash(tc.path), tmp); got != tc.want {
			t.Errorf("transient(%q, %q) = %v, want %v", tc.path, tmp, got, tc.want)
		}
	}
}

func TestLocate(t *testing.T) {
	// Absolute on every OS, unlike a path starting with a slash on Windows.
	root := t.TempDir()
	tmp := filepath.Join(root, "tmp")
	// The temporary directory is reached through a link to tmp.
	tmpLink := filepath.Join(root, "tmp-link")
	installed := filepath.Join(root, "bin", "bits")
	cases := []struct {
		name          string
		executable    string
		resolved      string
		err           error
		wantTransient bool
	}{
		{name: "resolves", executable: installed, resolved: filepath.Join(root, "versions", "1.2.3", "bits")},
		{name: "resolves into the temporary directory", executable: filepath.Join(tmpLink, "bits"), resolved: filepath.Join(tmp, "bits"), wantTransient: true},
		{name: "access denied", executable: installed, err: fmt.Errorf("open: %w", os.ErrPermission)},
		{name: "other error", executable: installed, err: os.ErrNotExist},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resolve := func(path string) (string, error) {
				switch {
				case path == tmpLink:
					return tmp, nil
				case tc.err != nil:
					return "", tc.err
				}
				return tc.resolved, nil
			}
			path, isTransient, err := locate(tc.executable, tmpLink, resolve)
			if path != tc.resolved || isTransient != tc.wantTransient || !errors.Is(err, tc.err) {
				t.Fatalf("locate(%q) = %q, %v, %v; want %q, %v, error %v", tc.executable, path, isTransient, err, tc.resolved, tc.wantTransient, tc.err)
			}
		})
	}
}

// A binary that does not resolve is reported once per path and reason, like
// a failed install, until it resolves again. Failures of other binaries stay
// reported once.
func TestRegisterReportsLocateFailureOnce(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "cfg")
	tmp := filepath.Join(root, "tmp")
	first := filepath.Join(root, "a", "bits")
	second := filepath.Join(root, "b", "bits")
	unregistrable := filepath.Join(root, "c", "bits")
	// launched resolves to second, as through a junction or a link.
	launched := filepath.Join(root, "current", "bits")
	denied := fmt.Errorf("open: %w", os.ErrPermission)
	errUnregistrable := errors.New("bits path cannot be registered")
	var calls int
	h := fakeHandler(&calls, true, nil)
	h.prepare = func(_ context.Context, executable, _ string) (string, []byte, string, error) {
		if executable == unregistrable {
			return "", nil, "", errUnregistrable
		}
		return testTarget, nil, "", nil
	}
	h.present = func(string, []byte) error { return nil }
	steps := []struct {
		name       string
		executable string
		resolveErr error
		// wantErr is the failure register reports, if any.
		wantErr error
	}{
		{name: "registers", executable: second},
		{name: "first failure", executable: first, resolveErr: denied, wantErr: denied},
		{name: "same failure", executable: first, resolveErr: denied},
		{name: "another reason", executable: first, resolveErr: os.ErrNotExist, wantErr: os.ErrNotExist},
		{name: "another binary", executable: second, resolveErr: os.ErrNotExist, wantErr: os.ErrNotExist},
		{name: "same failure again", executable: second, resolveErr: os.ErrNotExist},
		// The handler is still in place, so this clears the failure without
		// installing again.
		{name: "resolves", executable: second},
		{name: "fails after it resolved", executable: second, resolveErr: os.ErrNotExist, wantErr: os.ErrNotExist},
		{name: "another binary cannot be registered", executable: unregistrable, wantErr: errUnregistrable},
		{name: "same failure of that binary", executable: unregistrable},
		{name: "registered binary resolves", executable: second},
		{name: "that binary still cannot be registered", executable: unregistrable},
		{name: "another binary does not resolve", executable: first, resolveErr: denied, wantErr: denied},
		{name: "registered binary resolves again", executable: second},
		{name: "that binary still does not resolve", executable: first, resolveErr: denied},
		{name: "linked binary does not resolve", executable: launched, resolveErr: denied, wantErr: denied},
		{name: "linked binary resolves", executable: launched},
		{name: "linked binary fails after it resolved", executable: launched, resolveErr: denied, wantErr: denied},
	}
	for _, step := range steps {
		resolve := func(path string) (string, error) {
			switch {
			case path == tmp:
				return tmp, nil
			case step.resolveErr != nil:
				return "", step.resolveErr
			case path == launched:
				return second, nil
			}
			return path, nil
		}
		before := loadStamp(filepath.Join(dir, stampFile))
		err := register(context.Background(), dir, step.executable, tmp, resolve, h)
		if !errors.Is(err, step.wantErr) || (err == nil) != (step.wantErr == nil) {
			t.Fatalf("%s: register error = %v, want %v", step.name, err, step.wantErr)
		}
		// A failure to resolve changes only which failure was reported.
		after := loadStamp(filepath.Join(dir, stampFile))
		if step.resolveErr != nil {
			before.Failure, after.Failure = "", ""
			if before != after {
				t.Fatalf("%s: stamp = %+v, want %+v apart from the failure", step.name, after, before)
			}
		}
	}
	if calls != 1 {
		t.Fatalf("install calls = %d, want 1", calls)
	}
}

// Forgetting a failure to resolve is best-effort: a registration that works
// does not fail because the stamp cannot be saved.
func TestRegisterIgnoresStampItCannotClear(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("a read-only directory still accepts new files here")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "cfg")
	tmp := filepath.Join(root, "tmp")
	exe := filepath.Join(root, "bin", "bits")
	var calls int
	h := fakeHandler(&calls, true, nil)
	h.present = func(string, []byte) error { return nil }
	resolves := func(path string) (string, error) { return path, nil }
	if err := register(context.Background(), dir, exe, tmp, resolves, h); err != nil {
		t.Fatal(err)
	}
	fails := func(string) (string, error) { return "", os.ErrPermission }
	if err := register(context.Background(), dir, exe, tmp, fails, h); err == nil {
		t.Fatal("register reported no failure to resolve")
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Error(err)
		}
	})
	if err := register(context.Background(), dir, exe, tmp, resolves, h); err != nil {
		t.Fatalf("register error = %v, want nil", err)
	}
	// The directory really was read-only: the failure stays recorded.
	if s := loadStamp(filepath.Join(dir, stampFile)); s.Failure == "" {
		t.Fatalf("stamp = %+v, want the failure still recorded", s)
	}
}

// A chat holding the lock makes another skip clearing a recovered failure
// along with the rest, and once it lets go the cleared failure is reported
// again.
func TestRegisterClearsRecoveredFailureUnderLock(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "cfg")
	tmp := filepath.Join(root, "tmp")
	exe := filepath.Join(root, "bin", "bits")
	var calls int
	h := fakeHandler(&calls, true, nil)
	h.present = func(string, []byte) error { return nil }
	resolves := func(path string) (string, error) { return path, nil }
	fails := func(string) (string, error) { return "", os.ErrPermission }
	if err := register(context.Background(), dir, exe, tmp, resolves, h); err != nil {
		t.Fatal(err)
	}
	if err := register(context.Background(), dir, exe, tmp, fails, h); err == nil {
		t.Fatal("register reported no failure to resolve")
	}
	reported := loadStamp(filepath.Join(dir, stampFile)).Failure

	// Another chat holds the lock while this one resolves bits.
	other := flock.New(filepath.Join(dir, stampFile+".lock"))
	if locked, err := other.TryLock(); err != nil || !locked {
		t.Fatalf("hold lock = %v, %v", locked, err)
	}
	// Releases the lock if the test stops before the other chat lets go.
	t.Cleanup(func() {
		if err := other.Unlock(); err != nil {
			t.Error(err)
		}
	})
	if err := register(context.Background(), dir, exe, tmp, resolves, h); err != nil {
		t.Fatal(err)
	}
	if got := loadStamp(filepath.Join(dir, stampFile)).Failure; got != reported {
		t.Fatalf("failure while the lock is held = %q, want %q kept for the next chat", got, reported)
	}

	// The other chat lets go once this one has resolved bits, before it
	// checks the handler.
	releasing := func(path string) (string, error) {
		if err := other.Unlock(); err != nil {
			t.Fatal(err)
		}
		return path, nil
	}
	if err := register(context.Background(), dir, exe, tmp, releasing, h); err != nil {
		t.Fatal(err)
	}
	if got := loadStamp(filepath.Join(dir, stampFile)).Failure; got != "" {
		t.Fatalf("failure after the handler was checked = %q, want it cleared", got)
	}
	if err := register(context.Background(), dir, exe, tmp, fails, h); err == nil {
		t.Fatal("register did not report the failure again")
	}
	if calls != 1 {
		t.Fatalf("install calls = %d, want 1", calls)
	}
}
