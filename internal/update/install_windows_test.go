package update

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// The installer runs bits through the current junction, which
// filepath.EvalSymlinks rejects; links and updates both need the version
// behind it.
func TestResolveExecutable(t *testing.T) {
	root := t.TempDir()
	version := filepath.Join(root, "versions", "1.2.3")
	exe := filepath.Join(version, "bin", executableName)
	if err := os.MkdirAll(filepath.Dir(exe), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	current := filepath.Join(root, "current")
	t.Setenv("BITS_TEST_ALIAS", current)
	t.Setenv("BITS_TEST_TARGET", version)
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", "New-Item -ItemType Junction -Path $env:BITS_TEST_ALIAS -Target $env:BITS_TEST_TARGET | Out-Null")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create current junction: %v\n%s", err, out)
	}
	// The temporary directory may be a short 8.3 path, and the resolved
	// path is always the long one.
	name, err := windows.UTF16FromString(exe)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]uint16, windows.MAX_LONG_PATH)
	n, err := windows.GetLongPathName(&name[0], &buf[0], uint32(len(buf)))
	if err != nil {
		t.Fatal(err)
	}
	want := windows.UTF16ToString(buf[:n])

	for _, tc := range []struct {
		name string
		path string
	}{
		{name: "through the current junction", path: filepath.Join(current, "bin", executableName)},
		{name: "versioned path", path: exe},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveExecutable(tc.path)
			if err != nil {
				t.Fatal(err)
			}
			if got != want {
				t.Fatalf("ResolveExecutable(%q) = %q, want %q", tc.path, got, want)
			}
		})
	}
}
