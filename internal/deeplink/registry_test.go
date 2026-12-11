package deeplink

import (
	"slices"
	"strings"
	"testing"
)

const windowsExe = `C:\Program Files\Bits\bits.exe`

func TestCommandLine(t *testing.T) {
	cases := []struct {
		path    string
		want    string
		wantErr bool
	}{
		{path: windowsExe, want: `"C:\Program Files\Bits\bits.exe" deep-link -- "%1"`},
		{path: `C:\Users\Zoë\bits\bits.exe`, want: `"C:\Users\Zoë\bits\bits.exe" deep-link -- "%1"`},
		{path: `C:\a"b\bits.exe`, wantErr: true},
		{path: `C:\100%\bits.exe`, wantErr: true},
		{path: `C:\pct%1\bits.exe`, wantErr: true},
		{path: "C:\\a\nb\\bits.exe", wantErr: true},
		{path: "C:\\a\tb\\bits.exe", wantErr: true},
		{path: "C:\\\xff\\bits.exe", wantErr: true},
	}
	for _, tc := range cases {
		got, err := commandLine(tc.path)
		if tc.wantErr {
			if err == nil {
				t.Errorf("commandLine(%q) = %q, want an error", tc.path, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("commandLine(%q) = %q, %v; want %q", tc.path, got, err, tc.want)
		}
	}
}

func TestRegistryValues(t *testing.T) {
	const command = `"C:\Program Files\Bits\bits.exe" deep-link -- "%1"`
	want := []registryValue{
		{Key: `Software\Classes\datadog-bits-cli\shell\open\command`, Data: command},
		{Key: `Software\Classes\datadog-bits-cli`, Data: "URL:Bits CLI"},
		{Key: `Software\Classes\datadog-bits-cli`, Name: "URL Protocol"},
	}
	if got := registryValues(command); !slices.Equal(got, want) {
		t.Fatalf("registryValues = %q, want %q", got, want)
	}
}

const testLink = "datadog-bits-cli://open?conversation=" + id

// linkCases are links as a launcher other than a browser may pass them,
// without percent-encoding. want is the argv Windows gives bits after
// [exe, deep-link, --]; opens is whether bits opens it, which needs exactly
// one argument that Parse accepts.
var linkCases = []struct {
	name  string
	raw   string
	want  []string
	opens bool
}{
	{"plain", testLink, []string{testLink}, true},
	{"space", testLink + "&q=a b", []string{testLink + "&q=a b"}, true},
	{"shell metacharacters", testLink + "&q=a;b&c|d^e", []string{testLink + "&q=a;b&c|d^e"}, false},
	{"environment variable", testLink + "&q=%PATH%", []string{testLink + "&q=%PATH%"}, false},
	{"shell placeholders", testLink + "&q=%1%*%L", []string{testLink + "&q=%1%*%L"}, false},
	{
		"quote breakout to a flag",
		testLink + `" --permissions skip-permissions "`,
		[]string{testLink, "--permissions", "skip-permissions", ""},
		false,
	},
	{"quote breakout to help", testLink + `" --help "`, []string{testLink, "--help", ""}, false},
	{
		"quote breakout to a second separator",
		testLink + `" -- --permissions "skip-permissions`,
		[]string{testLink, "--", "--permissions", "skip-permissions"},
		false,
	},
	// A lone quote toggles quoting and is dropped.
	{"stray quote", testLink + `&q="x`, []string{testLink + "&q=x"}, true},
	// Two quotes inside quotes are one literal quote.
	{"doubled quote", testLink + `&q=""`, []string{testLink + `&q="`}, true},
	// The closing quote of "%1" becomes literal, and the argument runs to
	// the end of the line.
	{"trailing backslash", testLink + `&q=x\`, []string{testLink + `&q=x"`}, true},
	{"escaped quote", testLink + `&q=x\" --help "`, []string{testLink + `&q=x" --help "`}, true},
	// 2n backslashes before a quote are n backslashes and a real quote.
	{"even backslashes then quote", testLink + `&q=x\\" --help "`, []string{testLink + `&q=x\`, "--help", ""}, false},
	{"non-ASCII", testLink + "&q=日本", []string{testLink + "&q=日本"}, true},
	// Last: the shell may rewrite a raw tab, and the shell test stops at the
	// first failure.
	{"quote breakout with tabs", testLink + "\"\t--help\t\"", []string{testLink, "--help", ""}, false},
}

// The shell substitutes %1 verbatim, and Go splits the command line itself,
// so this shows what bits receives for each link on Windows.
func TestLinkCommandLine(t *testing.T) {
	template, err := commandLine(windowsExe)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range linkCases {
		t.Run(tc.name, func(t *testing.T) {
			argv := commandLineToArgv(strings.ReplaceAll(template, "%1", tc.raw))
			want := append([]string{windowsExe, "deep-link", "--"}, tc.want...)
			if !slices.Equal(argv, want) {
				t.Fatalf("argv = %q, want %q", argv, want)
			}
			if opens := opensLink(argv[3:]); opens != tc.opens {
				t.Fatalf("link opens = %v, want %v", opens, tc.opens)
			}
		})
	}
}

// opensLink reports whether bits opens the link in args, the arguments after
// --. Cobra stops parsing flags at the first --, so every piece of a link is
// positional, and deep-link rejects more than one.
func opensLink(args []string) bool {
	if len(args) != 1 {
		return false
	}
	_, err := Parse(args[0])
	return err == nil
}

// commandLineToArgv and readNextArg are copied from Go's
// src/os/exec_windows.go (Copyright The Go Authors, BSD-style license), which
// sets os.Args on Windows with them, so this splits a command line exactly as
// bits does.
func commandLineToArgv(cmd string) []string {
	var args []string
	for len(cmd) > 0 {
		if cmd[0] == ' ' || cmd[0] == '\t' {
			cmd = cmd[1:]
			continue
		}
		var arg []byte
		arg, cmd = readNextArg(cmd)
		args = append(args, string(arg))
	}
	return args
}

func readNextArg(cmd string) (arg []byte, rest string) {
	var b []byte
	var inquote bool
	var nslash int
	for ; len(cmd) > 0; cmd = cmd[1:] {
		c := cmd[0]
		switch c {
		case ' ', '\t':
			if !inquote {
				return appendBackslashes(b, nslash), cmd[1:]
			}
		case '"':
			b = appendBackslashes(b, nslash/2)
			if nslash%2 == 0 {
				// The "prior to 2008" rule: two quotes inside quotes are a
				// literal quote.
				if inquote && len(cmd) > 1 && cmd[1] == '"' {
					b = append(b, c)
					cmd = cmd[1:]
				}
				inquote = !inquote
			} else {
				b = append(b, c)
			}
			nslash = 0
			continue
		case '\\':
			nslash++
			continue
		}
		b = appendBackslashes(b, nslash)
		nslash = 0
		b = append(b, c)
	}
	return appendBackslashes(b, nslash), ""
}

func appendBackslashes(b []byte, n int) []byte {
	return append(b, strings.Repeat(`\`, n)...)
}
