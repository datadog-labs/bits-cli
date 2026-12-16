package deeplink

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/datadog-labs/bits-cli/internal/update"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const (
	userChoiceKey = `HKCU\Software\Microsoft\Windows\Shell\Associations\UrlAssociations\` + scheme + `\UserChoice`
	launchTimeout = 30 * time.Second
)

// TestInstallHandlerOpensLinks registers a fake bits and opens each link
// through the shell, as a browser does, to check what the handler receives.
func TestInstallHandlerOpensLinks(t *testing.T) {
	if os.Getenv("BITS_REGISTRY_TEST") != "1" {
		t.Skip("set BITS_REGISTRY_TEST=1 to replace this user's datadog-bits-cli:// handler")
	}
	// The cleanup below deletes the handler, so never run over a real one.
	key, err := registry.OpenKey(registry.CURRENT_USER, classesKey, registry.QUERY_VALUE)
	if err == nil {
		if err := key.Close(); err != nil {
			t.Error(err)
		}
		t.Fatalf(`HKCU\%s already exists; delete it to run this test`, classesKey)
	}
	if !errors.Is(err, registry.ErrNotExist) {
		t.Fatal(err)
	}

	listener, err := net.ListenTCP("tcp", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := listener.Close(); err != nil {
			t.Error(err)
		}
	})
	// The space checks that the command line quotes the program.
	dir := filepath.Join(t.TempDir(), "fake bits")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "bits.exe")
	build := exec.Command("go", "build", "-o", exe, "-ldflags", "-X main.reportAddr="+listener.Addr().String(), "./testdata/fakebits")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build fake bits: %v\n%s", err, out)
	}
	target, entry, _, err := prepareHandler(context.Background(), exe, linkTerminal())
	if err != nil {
		t.Fatal(err)
	}
	template := string(entry)

	// Deepest first: DeleteKey fails on a key with subkeys.
	t.Cleanup(func() {
		for _, key := range []string{classesKey + `\shell\open\command`, classesKey + `\shell\open`, classesKey + `\shell`, classesKey} {
			if err := registry.DeleteKey(registry.CURRENT_USER, key); err != nil && !errors.Is(err, registry.ErrNotExist) {
				t.Errorf(`delete HKCU\%s: %v`, key, err)
			}
		}
	})
	if err := handlerPresent(target, entry); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("handlerPresent before install = %v, want fs.ErrNotExist", err)
	}
	mimeDefault, err := installHandler(context.Background(), target, entry)
	if err != nil || !mimeDefault {
		t.Fatalf("installHandler = %v, %v; want true, nil", mimeDefault, err)
	}
	if err := handlerPresent(target, entry); err != nil {
		t.Fatalf("handlerPresent after install = %v, want nil", err)
	}
	// Another binary's handler is not this one's.
	other, err := commandLine(filepath.Join(dir, "other.exe"))
	if err != nil {
		t.Fatal(err)
	}
	if err := handlerPresent(target, []byte(other)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("handlerPresent for another command = %v, want fs.ErrNotExist", err)
	}
	logCommand(t, "reg", "query", `HKCU\`+classesKey, "/s")
	// A UserChoice would send links elsewhere; the runner should have none.
	logCommand(t, "reg", "query", userChoiceKey)

	for _, tc := range linkCases {
		// A fake that reports after its case timed out would pass for the
		// next case's, so stop at the first failure.
		passed := t.Run(tc.name, func(t *testing.T) {
			shellOpen(t, tc.raw)
			got := receiveReport(t, listener)
			t.Logf("link: %s\ncommand line: %s\nargv: %q", tc.raw, got.CommandLine, got.Args)
			// The shell canonicalizes a link before it replaces %1, for
			// example open? becomes open/?, so what arrives is checked by
			// where it lands and what bits makes of it, not byte for byte.
			before, after, _ := strings.Cut(template, "%1")
			if !strings.HasPrefix(got.CommandLine, before) || !strings.HasSuffix(got.CommandLine, after) {
				t.Errorf("command line = %q, want the link in %q", got.CommandLine, template)
			}
			if want := commandLineToArgv(got.CommandLine); !slices.Equal(got.Args, want) {
				t.Errorf("argv = %q, want %q as the command line splits", got.Args, want)
			}
			prefix := []string{exe, "deep-link", "--"}
			if len(got.Args) < len(prefix) || !slices.Equal(got.Args[:len(prefix)], prefix) {
				t.Fatalf("argv = %q, want it to start with %q", got.Args, prefix)
			}
			// Canonicalizing may turn a link bits rejects as typed into one
			// it rejects differently, but never into one it opens, and a
			// valid link still opens.
			switch opens := opensLink(got.Args[len(prefix):]); {
			case opens && !tc.opens:
				t.Errorf("link opens after the shell passed it on, want it rejected")
			case !opens && tc.raw == testLink:
				t.Errorf("valid link does not open after the shell passed it on")
			case opens != tc.opens:
				t.Logf("link no longer opens after the shell passed it on")
			}
		})
		if !passed {
			return
		}
	}
}

// logCommand logs a diagnostic command's output, including its failure.
func logCommand(t *testing.T, name string, args ...string) {
	t.Helper()
	out, err := exec.Command(name, args...).CombinedOutput()
	t.Logf("%s %s (error: %v):\n%s", name, strings.Join(args, " "), err, out)
}

// shellOpen opens link as a browser does. ShellExecute may use COM, which
// needs an apartment on the calling thread.
func shellOpen(t *testing.T, link string) {
	t.Helper()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED|windows.COINIT_DISABLE_OLE1DDE); err != nil && !errors.Is(err, syscall.Errno(windows.S_FALSE)) {
		t.Fatalf("CoInitializeEx: %v", err)
	}
	defer windows.CoUninitialize()
	verb, err := windows.UTF16PtrFromString("open")
	if err != nil {
		t.Fatal(err)
	}
	file, err := windows.UTF16PtrFromString(link)
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.ShellExecute(0, verb, file, nil, nil, windows.SW_SHOWMINNOACTIVE); err != nil {
		t.Fatalf("ShellExecute: %v", err)
	}
}

// fakeReport is what testdata/fakebits sends.
type fakeReport struct {
	Args        []string `json:"args"`
	CommandLine string   `json:"command_line"`
	PID         int      `json:"pid"`
}

// receiveReport reads the report of the fake bits the shell started, then
// waits for it to exit, so the next link never meets this one.
func receiveReport(t *testing.T, listener *net.TCPListener) fakeReport {
	t.Helper()
	if err := listener.SetDeadline(time.Now().Add(launchTimeout)); err != nil {
		t.Fatal(err)
	}
	conn, err := listener.Accept()
	if err != nil {
		t.Fatalf("fake bits did not report: %v", err)
	}
	var got fakeReport
	if err := conn.SetDeadline(time.Now().Add(launchTimeout)); err != nil {
		t.Fatal(errors.Join(err, conn.Close()))
	}
	if err := json.NewDecoder(conn).Decode(&got); err != nil {
		t.Fatal(errors.Join(err, conn.Close()))
	}
	// The fake waits for this hang-up to exit, so its ID still names it.
	process, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(got.PID))
	if err != nil {
		t.Fatal(errors.Join(err, conn.Close()))
	}
	defer func() {
		if err := windows.CloseHandle(process); err != nil {
			t.Error(err)
		}
	}()
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	event, err := windows.WaitForSingleObject(process, uint32(launchTimeout/time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	if event != windows.WAIT_OBJECT_0 {
		t.Fatalf("fake bits did not exit: wait returned %#x", event)
	}
	return got
}

func TestPrepareHandlerNeedsAbsolutePath(t *testing.T) {
	cases := []struct {
		path string
		ok   bool
	}{
		{`C:\bits\bits.exe`, true},
		{`\\server\share\bits\bits.exe`, true},
		{`bits.exe`, false},
		{`C:bits.exe`, false},
		{`\bits\bits.exe`, false},
	}
	for _, tc := range cases {
		if _, _, _, err := prepareHandler(context.Background(), tc.path, ""); (err == nil) != tc.ok {
			t.Errorf("prepareHandler(%q) error = %v, want ok %v", tc.path, err, tc.ok)
		}
	}
}

// TestInstallHandlerNotifiesShell checks that the shell hears of the handler
// only once every value is written.
func TestInstallHandlerNotifiesShell(t *testing.T) {
	const command = `"C:\bits\bits.exe" deep-link -- "%1"`
	values := registryValues(command)
	errWrite := errors.New("write failed")
	errNotify := errors.New("notify failed")
	writeValue, notify := setValue, notifyShell
	t.Cleanup(func() { setValue, notifyShell = writeValue, notify })
	// failAt is the write that fails; len(values) lets them all succeed.
	for failAt := range len(values) + 1 {
		for _, notifyErr := range []error{nil, errNotify} {
			// Notify runs only after every write succeeds.
			if notifyErr != nil && failAt < len(values) {
				continue
			}
			var got []string
			setValue = func(v registryValue) error {
				got = append(got, v.Key+`\`+v.Name)
				if len(got) == failAt+1 {
					return errWrite
				}
				return nil
			}
			notifyShell = func() error {
				got = append(got, "notify")
				return notifyErr
			}
			mimeDefault, err := installHandler(context.Background(), "", []byte(command))

			var want []string
			for _, v := range values[:min(failAt+1, len(values))] {
				want = append(want, v.Key+`\`+v.Name)
			}
			wantErr := errWrite
			if failAt == len(values) {
				want = append(want, "notify")
				wantErr = notifyErr
			}
			if !slices.Equal(got, want) || !errors.Is(err, wantErr) || mimeDefault != (wantErr == nil) {
				t.Errorf("failing write %d, notify error %v: installHandler = %v, %v after %q; want error %v after %q", failAt, notifyErr, mimeDefault, err, got, wantErr, want)
			}
		}
	}
}

// TestLocateThroughJunction checks that a temporary directory reached through
// a junction, which filepath.EvalSymlinks does not follow, still marks builds
// in it as transient.
func TestLocateThroughJunction(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target")
	other := filepath.Join(root, "other")
	for _, dir := range []string{target, other} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(target, "bits.exe"), nil, 0o700); err != nil {
		t.Fatal(err)
	}
	junction := filepath.Join(root, "junction")
	t.Setenv("BITS_TEST_ALIAS", junction)
	t.Setenv("BITS_TEST_TARGET", target)
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", "New-Item -ItemType Junction -Path $env:BITS_TEST_ALIAS -Target $env:BITS_TEST_TARGET | Out-Null")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("create junction: %v\n%s", err, out)
	}
	// Both paths resolve to long names, so a short 8.3 temporary directory
	// does not matter.
	for _, tc := range []struct {
		name       string
		executable string
		tempDir    string
		want       bool
	}{
		{name: "through the junction", executable: filepath.Join(junction, "bits.exe"), tempDir: junction, want: true},
		{name: "behind the junction", executable: filepath.Join(target, "bits.exe"), tempDir: junction, want: true},
		// Shows the others are transient for their temporary directory, not
		// for where the test runs.
		{name: "another temporary directory", executable: filepath.Join(junction, "bits.exe"), tempDir: other},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, got, err := locate(tc.executable, tc.tempDir, update.ResolveExecutable)
			if err != nil || got != tc.want {
				t.Fatalf("locate(%q, %q) transient = %v, %v; want %v", tc.executable, tc.tempDir, got, err, tc.want)
			}
		})
	}
}
