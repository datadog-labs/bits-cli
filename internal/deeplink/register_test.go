package deeplink

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gofrs/flock"
)

func TestEnsure(t *testing.T) {
	const exe = "/usr/local/bin/bits"
	done := stamp{Executable: exe, HandlerVersion: handlerVersion, Scheme: scheme, MimeDefault: true}
	old := stamp{Executable: "/old/bits", HandlerVersion: handlerVersion, Scheme: scheme, MimeDefault: true}
	failed := errors.New("xdg-mime: exit status 1\nusage: xdg-mime ...")
	failure := fmt.Sprintf("%s v%d: xdg-mime: exit status 1", exe, handlerVersion)
	with := func(s stamp, change func(*stamp)) *stamp {
		change(&s)
		return &s
	}

	cases := []struct {
		name       string
		prev       *stamp // nil writes no stamp
		corrupt    bool
		cancel     bool
		lockHeld   bool
		mime       bool
		installErr error
		wantCalls  int
		wantErr    error
		want       stamp
	}{
		{name: "no stamp", mime: true, wantCalls: 1, want: done},
		{name: "matching stamp", prev: &done, wantCalls: 0, want: done},
		{name: "executable changed", prev: &old, mime: true, wantCalls: 1, want: done},
		{name: "handler changed", prev: with(done, func(s *stamp) { s.HandlerVersion++ }), mime: true, wantCalls: 1, want: done},
		{name: "corrupt stamp", corrupt: true, mime: true, wantCalls: 1, want: done},
		{name: "matching stamp without default retries", prev: with(done, func(s *stamp) { s.MimeDefault = false }), mime: true, wantCalls: 1, want: done},
		{name: "install without default", wantCalls: 1, want: *with(done, func(s *stamp) { s.MimeDefault = false })},
		{name: "success clears failure", prev: with(old, func(s *stamp) { s.Failure = "earlier" }), mime: true, wantCalls: 1, want: done},
		{
			name: "install fails", prev: &old, installErr: failed, wantCalls: 1, wantErr: failed,
			want: *with(old, func(s *stamp) { s.Failure = failure }),
		},
		{
			name: "same failure again", prev: with(old, func(s *stamp) { s.Failure = failure }), installErr: failed, wantCalls: 1,
			want: *with(old, func(s *stamp) { s.Failure = failure }),
		},
		{
			name: "different failure", prev: with(old, func(s *stamp) { s.Failure = exe + " v1: other" }), installErr: failed, wantCalls: 1, wantErr: failed,
			want: *with(old, func(s *stamp) { s.Failure = failure }),
		},
		{name: "chat ended during install", prev: &old, cancel: true, installErr: context.Canceled, wantCalls: 1, want: old},
		{name: "lock held by another chat", lockHeld: true, mime: true, wantCalls: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "cfg")
			path := filepath.Join(dir, stampFile)
			if tc.prev != nil {
				if err := saveStamp(path, *tc.prev); err != nil {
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
			err := ensure(ctx, dir, exe, func(_ context.Context, executable string) (bool, error) {
				calls++
				if executable != exe {
					t.Errorf("install executable = %q, want %q", executable, exe)
				}
				return tc.mime, tc.installErr
			})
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

// A failure to write the desktop entry repeats with the same message, so the
// second chat does not report it again.
func TestEnsureReportsRepeatedWriteFailureOnce(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "cfg")
	entry := filepath.Join(root, "applications", "bits.desktop")
	if err := os.MkdirAll(entry, 0o700); err != nil {
		t.Fatal(err)
	}
	install := func(context.Context, string) (bool, error) {
		return true, writeFile(entry, []byte("[Desktop Entry]\n"))
	}
	err := ensure(context.Background(), dir, "/usr/local/bin/bits", install)
	if err == nil || !strings.Contains(err.Error(), "replace "+entry) {
		t.Fatalf("first ensure error = %v, want it to name %s", err, entry)
	}
	if err := ensure(context.Background(), dir, "/usr/local/bin/bits", install); err != nil {
		t.Fatalf("second ensure error = %v, want the failure reported once", err)
	}
}
