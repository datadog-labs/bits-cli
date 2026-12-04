package deeplink

import (
	"flag"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"unicode"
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

// splitITermCommand ports iTerm2's -[NSString componentsInShellCommand]
// (sources/Categories/NSStringITerm.m), which splits the command of a window
// created from AppleScript into the argv iTerm2 executes. A word that does
// not start quoted gets a "~?" prefix, standing for the tilde expansion
// iTerm2 applies to it.
func splitITermCommand(command string) []string {
	escapes := map[rune]string{'n': "\n", 'a': "\a", 't': "\t", 'r': "\r"}
	var words []string
	var word strings.Builder
	inSingle, inDouble, escape := false, false, false
	firstOfWord, firstQuoted := true, true
	chars := []rune(command)
	for i := 0; i <= len(chars); i++ {
		c := rune(0) // the end of the command
		if i < len(chars) {
			c = chars[i]
		} else {
			escape = false
		}
		if c == '\\' && !escape {
			escape = true
			continue
		}
		if escape {
			firstOfWord, escape = false, false
			switch {
			case escapes[c] != "":
				word.WriteString(escapes[c])
			case inDouble && (c == '"' || c == '\\'):
				word.WriteRune(c)
			case inSingle && c == '\'':
				word.WriteRune('\\')
			case inDouble || inSingle:
				word.WriteRune('\\')
				word.WriteRune(c)
			default:
				word.WriteRune(c)
			}
			continue
		}
		if c == '"' && !inSingle {
			inDouble, firstOfWord = !inDouble, false
			continue
		}
		if c == '\'' && !inDouble {
			inSingle, firstOfWord = !inSingle, false
			continue
		}
		if c == 0 {
			inSingle, inDouble = false, false
		}
		if !inSingle && !inDouble && (c == 0 || unicode.IsSpace(c)) {
			if !firstOfWord {
				w := word.String()
				if !firstQuoted {
					w = "~?" + w
				}
				words = append(words, w)
				word.Reset()
				firstOfWord, firstQuoted = true, true
			}
			continue
		}
		if firstOfWord {
			firstQuoted, firstOfWord = inDouble || inSingle, false
		}
		word.WriteRune(c)
	}
	return words
}

// The applet builds theCommand as the iTerm2 command and the link's quoted
// form. Whatever the bits path holds, iTerm2 must run sh with exactly the
// script, bits and the link, and sh must run bits with deep-link -- and the
// link.
func TestITermCommand(t *testing.T) {
	link := Build(Link{Conversation: id}) + "&q=a+b%27%24%28id%29"
	// Windows only checks the split, on a macOS-style path: its temporary
	// directory holds backslashes, which shellQuote rejects.
	root := "/Users/me"
	if runtime.GOOS != "windows" {
		root = t.TempDir()
	}
	for _, dir := range []string{"plain", "My Tools", "it's", `"q"`, "$(touch x)", "`id`", "a;b", "é", "~", "$HOME", "a$", "¬ «x»"} {
		exe := root + "/" + dir + "/bits"
		prefix, err := itermCommand(exe)
		if err != nil {
			t.Fatalf("itermCommand(%q): %v", exe, err)
		}
		// AppleScript's quoted form of an allowed link: no quote to escape.
		command := prefix + "'" + link + "'"
		if strings.Contains(command, "$$") {
			t.Fatalf("command %q holds an iTerm2 placeholder", command)
		}
		argv := splitITermCommand(command)
		if want := []string{"/bin/sh", "-c", itermScript, "sh", exe, link}; !slices.Equal(argv, want) {
			t.Fatalf("iTerm2 splits %q into %q, want %q", command, argv, want)
		}
		if runtime.GOOS == "windows" {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(exe), 0o700); err != nil {
			t.Fatal(err)
		}
		log := filepath.Join(root, "argv.log")
		script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + "'" + log + "'\n"
		if err := os.WriteFile(exe, []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(argv[0], argv[1:]...)
		// The login shell that follows bits exits at once.
		cmd.Env = append(os.Environ(), "SHELL=true")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%q: %v: %s", argv, err, out)
		}
		got, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		if args := strings.Split(strings.TrimSuffix(string(got), "\n"), "\n"); !slices.Equal(args, []string{"deep-link", "--", link}) {
			t.Errorf("%s ran bits with %q, want deep-link -- %q", dir, args, link)
		}
	}
	for _, exe := range []string{"/opt/a$$b/bits", `/opt/a\nb/bits`, "/opt/a\nb/bits"} {
		if got, err := itermCommand(exe); err == nil {
			t.Errorf("itermCommand(%q) = %q, want an error", exe, got)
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
