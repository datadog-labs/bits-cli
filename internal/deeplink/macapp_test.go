package deeplink

import (
	"flag"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite golden files")

// inLinkChars reports whether link has only characters the applet accepts.
func inLinkChars(link string) bool {
	return strings.IndexFunc(link, func(r rune) bool { return !strings.ContainsRune(linkChars, r) }) < 0
}

func TestHandlerScript(t *testing.T) {
	const exe = `/Users/me/My "Tools"/it's/bits`
	cases := []struct {
		terminal string
		golden   string
	}{
		{appleTerminal, "handler-terminal.applescript"},
		{"", "handler-terminal.applescript"},
		{iTerm2, "handler-iterm.applescript"},
	}
	for _, tc := range cases {
		got, err := handlerScript(exe, tc.terminal)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join("testdata", tc.golden)
		if *update {
			if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		want, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if got != strings.ReplaceAll(string(want), "\r\n", "\n") {
			t.Errorf("handlerScript(%q) changed; rerun with -update only if intended\n got:\n%s", tc.terminal, got)
		}
	}
	for _, bad := range []struct{ exe, terminal string }{
		{`/Users/me/a\b/bits`, appleTerminal},
		{exe, "com.example.terminal"},
	} {
		if got, err := handlerScript(bad.exe, bad.terminal); err == nil {
			t.Errorf("handlerScript(%q, %q) = %q, want an error", bad.exe, bad.terminal, got)
		}
	}
}

// Every link Build can emit must get past the applet, including parameters
// Parse ignores today; they are encoded the way Build encodes its query.
func TestBuildEmitsOnlyLinkChars(t *testing.T) {
	links := []string{
		Build(Link{Conversation: id}),
	}
	for _, query := range []url.Values{
		{"conversation": {id}, "q": {"why is p99 latency high? ça va ✓ 100%"}},
		{"conversation": {id}, "cwd": {"/Users/me/My Projects/it's \"here\""}},
		{"conversation": {id}, "repo": {"github.com/DataDog/bits-cli"}},
		{"q": {"a&b=c;d#e\n'$(id)`\\"}},
	} {
		u := url.URL{Scheme: scheme, Host: host, RawQuery: query.Encode()}
		links = append(links, u.String())
	}
	for _, link := range links {
		if !inLinkChars(link) {
			t.Errorf("the applet refuses %q", link)
		}
	}
	for _, link := range []string{"a b", "a'b", `a"b`, "a;b", "a$b", "a`b", "a\nb", "a\\b", "aéb", "a#b", "a\u202eb"} {
		if inLinkChars(link) {
			t.Errorf("the applet accepts %q", link)
		}
	}
}

func TestShellQuote(t *testing.T) {
	cases := []struct {
		path string
		want string
	}{
		{"/usr/local/bin/bits", `'/usr/local/bin/bits'`},
		{"/Users/me/My Tools/bits", `'/Users/me/My Tools/bits'`},
		{"/Users/me/it's/bits", `'/Users/me/it'\''s/bits'`},
		{`/Users/me/"x"/bits`, `'/Users/me/"x"/bits'`},
		{"/Users/$(id)/`id`;/bits", "'/Users/$(id)/`id`;/bits'"},
		{"/Users/é/bits", "'/Users/é/bits'"},
	}
	for _, tc := range cases {
		got, err := shellQuote(tc.path)
		if err != nil || got != tc.want {
			t.Errorf("shellQuote(%q) = %q, %v; want %q", tc.path, got, err, tc.want)
		}
	}
	for _, path := range []string{`/a\b/bits`, "/a\nb/bits", "/a\rb/bits", "/a\tb/bits", "/a\x00b/bits", "/a\u2028b/bits", "/a\u202eb/bits", "/a\xffb/bits"} {
		if got, err := shellQuote(path); err == nil {
			t.Errorf("shellQuote(%q) = %q, want an error", path, got)
		}
	}
}

func TestAppleScriptString(t *testing.T) {
	cases := []struct{ s, want string }{
		{"plain", `"plain"`},
		{`say "hi"`, `"say \"hi\""`},
		{`a\b`, `"a\\b"`},
		{`\"`, `"\\\""`},
	}
	for _, tc := range cases {
		if got := appleScriptString(tc.s); got != tc.want {
			t.Errorf("appleScriptString(%q) = %s, want %s", tc.s, got, tc.want)
		}
	}
}

func TestTerminalFor(t *testing.T) {
	cases := []struct{ termProgram, want string }{
		{"iTerm.app", iTerm2},
		{"Apple_Terminal", appleTerminal},
		{"tmux", ""},
		{"vscode", ""},
		{"", ""},
	}
	for _, tc := range cases {
		if got := terminalFor(tc.termProgram); got != tc.want {
			t.Errorf("terminalFor(%q) = %q, want %q", tc.termProgram, got, tc.want)
		}
	}
}

func TestInfoPlist(t *testing.T) {
	got := infoPlist(1)
	path := filepath.Join("testdata", "Info.plist")
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got != strings.ReplaceAll(string(want), "\r\n", "\n") {
		t.Errorf("infoPlist changed; rerun with -update only if intended\n got:\n%s", got)
	}
}
