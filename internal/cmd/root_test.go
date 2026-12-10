package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/datadog-labs/bits-cli/internal/auth"
	"github.com/datadog-labs/bits-cli/internal/site"
	"github.com/datadog-labs/bits-cli/internal/update"
	"github.com/zalando/go-keyring"
)

// config.Dir ignores HOME and the OS keyring ignores BITS_CONFIG_DIR, so
// without this a test that falls through to the real chat or auth path would
// use the user's real config dir or stored session and could reach Datadog.
// Tests that need other values override them with t.Setenv.
func TestMain(m *testing.M) {
	keyring.MockInit()
	dir, err := os.MkdirTemp("", "bits-cmd-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	for key, value := range map[string]string{
		"BITS_CONFIG_DIR":                dir,
		"BITS_FAKE_BACKEND":              "1",
		"BITS_NO_DEEP_LINK_REGISTRATION": "1",
		"BITS_NO_UPDATE_CHECK":           "1",
		"BITS_ORG":                       "",
		"BROWSER":                        "/bin/false",
		"DD_API_KEY":                     "",
		"DD_APP_KEY":                     "",
	} {
		if err := os.Setenv(key, value); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	code := m.Run()
	if err := os.RemoveAll(dir); err != nil {
		fmt.Fprintln(os.Stderr, err)
		code = 1
	}
	os.Exit(code)
}

func clearStagingEnv(t *testing.T) {
	t.Helper()
	t.Setenv(site.EnvStagingSite, "")
	t.Setenv(site.EnvStagingDomain, "")
	t.Setenv(site.EnvStagingClientID, "")
}

func executeForTest(t *testing.T, args []string) (stdout, stderr string, err error) {
	t.Helper()
	var out, errOut bytes.Buffer
	err = Execute(context.Background(), args, &out, &errOut)
	return out.String(), errOut.String(), err
}

func TestCommandHelp(t *testing.T) {
	for _, args := range [][]string{{"--help"}, {"login", "--help"}, {"run", "--help"}, {"--version"}} {
		out, stderr, err := executeForTest(t, args)
		if err != nil || out == "" || stderr != "" {
			t.Fatalf("Execute(%q) = output %q, stderr %q, error %v", args, out, stderr, err)
		}
	}
	out, _, _ := executeForTest(t, []string{"--help"})
	for _, want := range []string{"login", "logout", "run", "update", "--auth", "--permissions", "--disable-local-access"} {
		if !strings.Contains(out, want) {
			t.Errorf("root help missing %q", want)
		}
	}
}

// The test binary is not an installation that can update itself.
func TestUpdateCommandRequiresSupportedInstallation(t *testing.T) {
	for _, name := range []string{"update", "upgrade"} {
		out, stderr, err := executeForTest(t, []string{name})
		if !errors.Is(err, update.ErrUnsupportedInstallation) || out != "" || stderr != "" {
			t.Fatalf("%s = output %q, stderr %q, error %v; want %v", name, out, stderr, err, update.ErrUnsupportedInstallation)
		}
	}
}

func TestCommandUsageErrors(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"fix", "the", "tests"}, `quote it: bits "fix the tests"`},
		{[]string{"--unknown"}, "unknown flag: --unknown"},
		{[]string{"login", "--auth", "api-key"}, "unknown flag: --auth"},
		{[]string{"--auth", "oauth"}, "invalid authentication mode"},
		{[]string{"--auth", "api-key"}, "--auth api-key requires --site"},
		{[]string{"--auth", "api-key", "--site", "app.datadoghq.eu"}, "api-prefixed hostname"},
		{[]string{"--site", "app.datadoghq.eu"}, "--site requires --auth api-key"},
		{[]string{"--permissions", "allow-all"}, "invalid permissions mode"},
		{[]string{"--disable-local-access", "--skill", "./skills"}, "--skill cannot be used with --disable-local-access"},
		{[]string{"run", "--delivery", "adeep"}, `required flag "--prompt" was not set`},
		{[]string{"run", "--prompt", " ", "--delivery", "adeep"}, "--prompt must not be empty"},
		{[]string{"run", "--prompt", "x"}, `required flag "--delivery" was not set`},
		{[]string{"run", "--prompt", "x", "--delivery", "plain"}, "invalid delivery"},
		{[]string{"run", "--prompt", "x", "--delivery", "adeep", "--permissions", "manual"}, "invalid permissions mode"},
		{[]string{"run", "--prompt", "x", "--delivery", "adeep", "--reasoning", "normal"}, "invalid inference mode"},
		{[]string{"run", "--prompt", "x", "--delivery", "adeep", "--turbo", "--reasoning", "deep"}, "[reasoning turbo] were all set"},
		{[]string{"run", "--prompt", "x", "--delivery", "adeep", "--image", "/nonexistent/shot.png"}, `could not attach "/nonexistent/shot.png"`},
		{[]string{"run", "--prompt", "x", "--delivery", "adeep", "--disable-local-access", "--skill", "./skills"}, "--skill cannot be used with --disable-local-access"},
		{[]string{"deep-link"}, "accepts 1 arg(s), received 0"},
		{[]string{"deep-link", "a", "b"}, "accepts 1 arg(s), received 2"},
		{[]string{"deep-link", "https://open?conversation=0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0"}, "invalid link"},
		{[]string{"deep-link", "datadog-bits-cli://open"}, "link needs exactly one conversation parameter"},
		{[]string{"deep-link", "--permissions", "skip-permissions", "datadog-bits-cli://open?conversation=0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0"}, "unknown flag: --permissions"},
		{[]string{"--permissions", "skip-permissions", "deep-link", "datadog-bits-cli://open?conversation=0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0"}, "unknown flag: --permissions"},
		{[]string{"deep-link", "--disable-local-access", "datadog-bits-cli://open?conversation=0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0"}, "unknown flag: --disable-local-access"},
		// Argv as Windows splits a link that breaks out of its quotes: the --
		// the handler passes keeps every piece positional.
		{[]string{"deep-link", "--", "datadog-bits-cli://open?conversation=0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0", "--permissions", "skip-permissions"}, "accepts 1 arg(s), received 3"},
		{[]string{"deep-link", "--", "datadog-bits-cli://open?conversation=0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0", "--help", "x"}, "accepts 1 arg(s), received 3"},
		{[]string{"deep-link", "--", "datadog-bits-cli://open?conversation=0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0", "--", "--permissions", "skip-permissions"}, "accepts 1 arg(s), received 4"},
	}
	for _, tc := range cases {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			out, stderr, err := executeForTest(t, tc.args)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
			var exit *ExitError
			if !errors.As(err, &exit) || exit.Code != ExitUsage {
				t.Fatalf("error = %v, want usage exit", err)
			}
			if out != "" || stderr != "" {
				t.Fatalf("usage output = %q, stderr = %q", out, stderr)
			}
		})
	}
}

// Root args are one prompt, even a word close to a subcommand.
func TestRootPromptArgs(t *testing.T) {
	cases := []struct {
		args    []string
		wantErr bool
	}{
		{[]string{"fix the tests"}, false},
		{[]string{"hello"}, false},
		{[]string{"logn"}, false},
		{[]string{"--auth", "api-key", "--", "a", "b"}, true},
	}
	for _, tc := range cases {
		root := newRootCommand(new(bool), io.Discard, io.Discard)
		command, args, err := root.Find(tc.args)
		if err == nil {
			err = command.ParseFlags(args)
		}
		if err == nil {
			err = command.ValidateArgs(command.Flags().Args())
		}
		if (err != nil) != tc.wantErr {
			t.Errorf("%q: err = %v, want error %t", tc.args, err, tc.wantErr)
		}
	}
}

func TestWithEnvironmentNoDeepLinkRegistration(t *testing.T) {
	cases := []struct {
		value string
		set   bool
		want  bool
	}{
		{"1", true, true},
		{"0", true, false},
		{"true", true, true},
		{"", true, true},
		{"", false, true},
	}
	for _, tc := range cases {
		t.Setenv("BITS_NO_DEEP_LINK_REGISTRATION", tc.value)
		if !tc.set {
			if err := os.Unsetenv("BITS_NO_DEEP_LINK_REGISTRATION"); err != nil {
				t.Fatal(err)
			}
		}
		if got := withEnvironment(ChatOptions{}).NoDeepLinkRegistration; got != tc.want {
			t.Errorf("BITS_NO_DEEP_LINK_REGISTRATION=%q (set %v): NoDeepLinkRegistration = %v, want %v", tc.value, tc.set, got, tc.want)
		}
	}
}

func TestResolveSiteSelectionNormalizesAPIKeySite(t *testing.T) {
	clearStagingEnv(t)
	got, err := resolveSiteSelection(auth.ModeAPIKey, "\tapi.datadoghq.eu\n", true, auth.DefaultOrg)
	if err != nil {
		t.Fatal(err)
	}
	if got != "https://api.datadoghq.eu" {
		t.Fatalf("site = %q, want %q", got, "https://api.datadoghq.eu")
	}
	got, err = resolveSiteSelection(auth.ModeAuto, "", false, auth.DefaultOrg)
	if err != nil || got != "" {
		t.Fatalf("auto site = %q, %v; want empty", got, err)
	}
}
