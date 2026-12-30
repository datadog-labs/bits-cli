package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestWriteFile(t *testing.T) {
	cases := []struct {
		name string
		// setup prepares base and returns the path to write.
		setup func(t *testing.T, base string) string
		// wantErr means the write fails, naming the path rather than its
		// temporary file.
		wantErr bool
	}{
		{name: "new file", setup: func(t *testing.T, base string) string {
			return filepath.Join(base, "state.json")
		}},
		{name: "replaces", setup: func(t *testing.T, base string) string {
			path := filepath.Join(base, "state.json")
			if err := os.WriteFile(path, []byte("old and longer"), 0o600); err != nil {
				t.Fatal(err)
			}
			return path
		}},
		{name: "creates the folder", setup: func(t *testing.T, base string) string {
			return filepath.Join(base, "a", "b", "state.json")
		}},
		{name: "destination is a folder", setup: func(t *testing.T, base string) string {
			path := filepath.Join(base, "state.json")
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(path, "keep"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			return path
		}, wantErr: true},
		{name: "read-only folder", setup: func(t *testing.T, base string) string {
			if runtime.GOOS == "windows" || os.Geteuid() == 0 {
				t.Skip("a read-only folder still accepts new files here")
			}
			if err := os.Chmod(base, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.Chmod(base, 0o700); err != nil {
					t.Error(err)
				}
			})
			return filepath.Join(base, "state.json")
		}, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			path := tc.setup(t, base)
			err := WriteFile(path, []byte("new"))
			if leftovers, globErr := filepath.Glob(filepath.Join(filepath.Dir(path), "*.tmp")); globErr != nil || len(leftovers) > 0 {
				t.Fatalf("temporary files = %v, %v", leftovers, globErr)
			}
			if tc.wantErr {
				if err == nil || !strings.HasPrefix(err.Error(), "replace "+path+": ") {
					t.Fatalf("WriteFile error = %v, want it to name %s", err, path)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got, err := os.ReadFile(path)
			if err != nil || string(got) != "new" {
				t.Fatalf("contents = %q, %v; want %q", got, err, "new")
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
				t.Fatalf("mode = %v, want 0600", info.Mode().Perm())
			}
		})
	}
}
