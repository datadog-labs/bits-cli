package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gofrs/flock"
)

func TestTryLocked(t *testing.T) {
	failed := errors.New("failed")
	cases := []struct {
		name string
		// missingFolder puts the lock in a folder that does not exist.
		missingFolder bool
		// held holds the lock, as another process would.
		held  bool
		fErr  error
		wantF bool
		// wantErr is f's error when it is the one expected.
		wantErr error
	}{
		{name: "free", wantF: true},
		{name: "free returns f's error", fErr: failed, wantF: true, wantErr: failed},
		{name: "held skips f", held: true, fErr: failed},
		{name: "missing folder", missingFolder: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.missingFolder {
				dir = filepath.Join(dir, "missing")
			}
			path := filepath.Join(dir, "state.lock")
			if tc.held {
				other := flock.New(path)
				if err := other.Lock(); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := other.Unlock(); err != nil {
						t.Error(err)
					}
				})
			}
			ran := false
			err := TryLocked(path, func() error {
				ran = true
				return tc.fErr
			})
			if ran != tc.wantF {
				t.Fatalf("f ran = %t, want %t", ran, tc.wantF)
			}
			switch {
			case tc.missingFolder:
				if want := "lock " + path + ": "; err == nil || !strings.HasPrefix(err.Error(), want) || strings.Count(err.Error(), path) != 1 {
					t.Fatalf("TryLocked error = %v, want %q and the cause", err, want)
				}
				if _, statErr := os.Stat(dir); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("folder stat = %v, want it not created", statErr)
				}
			case !errors.Is(err, tc.wantErr) || (err == nil) != (tc.wantErr == nil):
				t.Fatalf("TryLocked error = %v, want %v", err, tc.wantErr)
			}
		})
	}
}
