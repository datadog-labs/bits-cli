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

var updateGolden = flag.Bool("update", false, "rewrite golden files")

// inLinkChars reports whether link has only characters the applet accepts.
func inLinkChars(link string) bool {
	return strings.IndexFunc(link, func(r rune) bool { return !strings.ContainsRune(linkChars, r) }) < 0
}

func TestHandlerScript(t *testing.T) {
	const exe = `/Users/me/My "Tools"/it's/bits`
	cases := []struct {
		exe      string
		terminal string
		name     string // as System Settings lists it under Automation
		golden   string
	}{
		{exe, appleTerminal, "Terminal", "handler-terminal.applescript"},
		{exe, "", "Terminal", "handler-terminal.applescript"},
		// iTerm2 cannot run a bits path containing '.
		{`/Users/me/My "Tools"/bits`, iTerm2, "iTerm", "handler-iterm.applescript"},
	}
	for _, tc := range cases {
		got, err := handlerScript(tc.exe, tc.terminal, "/bin/zsh")
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join("testdata", tc.golden)
		if *updateGolden {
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
		if !strings.Contains(got, "control "+tc.name+" in System Settings") {
			t.Errorf("handlerScript(%q) alert does not name %s", tc.terminal, tc.name)
		}
		// The probe launches the terminal, so wasRunning must be read first.
		if w := strings.Index(got, "set wasRunning to running of application id"); w < 0 || w > strings.Index(got, "to count windows") {
			t.Errorf("handlerScript(%q) reads wasRunning after the probe", tc.terminal)
		}
	}
	for _, bad := range []struct{ exe, terminal string }{
		{`/Users/me/a\b/bits`, appleTerminal},
		{exe, "com.example.terminal"},
		{exe, iTerm2},
	} {
		if got, err := handlerScript(bad.exe, bad.terminal, "/bin/zsh"); err == nil {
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

// quotedForm is AppleScript's quoted form of s.
func quotedForm(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// The applet builds theCommand from the iTerm2 command's parts and quoted
// forms. Whatever the bits path holds, iTerm2 must run the login shell with
// exactly -l -i -c and the inner command, and each shell must run bits with
// deep-link -- and the link.
func TestITermCommand(t *testing.T) {
	link := Build(Link{Conversation: id}) + "&q=a+b%27%24%28id%29"
	dirs := []string{"plain", "My Tools", `"q"`, "$(touch x)", "`id`", "a;b", "é", "~", "$HOME", "a$", "¬ «x»"}
	for _, dir := range dirs {
		exe := "/Users/me/" + dir + "/bits"
		outer, inner, suffix, err := itermParts(exe, "/bin/zsh")
		if err != nil {
			t.Fatalf("itermParts(%q): %v", exe, err)
		}
		command := outer + quotedForm(inner+quotedForm(link)+suffix)
		if strings.Contains(command, "$$") {
			t.Fatalf("command %q holds an iTerm2 placeholder", command)
		}
		argv := splitITermCommand(command)
		want := []string{"/bin/zsh", "-l", "-i", "-c", inner + quotedForm(link) + suffix}
		if !slices.Equal(argv, want) {
			t.Fatalf("iTerm2 splits %q into %q, want %q", command, argv, want)
		}
	}
	// shellQuote alone would write the ' of such a bits path as '\'', whose
	// backslash the outer quoted form puts inside quotes, where iTerm2's
	// parser reads it: the inner command no longer arrives as one word.
	{
		exe, err := shellQuote("/Users/me/it's/bits")
		if err != nil {
			t.Fatal(err)
		}
		outer, _, suffix, err := itermParts("/Users/me/bits", "/bin/zsh")
		if err != nil {
			t.Fatal(err)
		}
		inner := exe + " deep-link -- " + quotedForm(link) + suffix
		if argv := splitITermCommand(outer + quotedForm(inner)); slices.Equal(argv, []string{"/bin/zsh", "-l", "-i", "-c", inner}) {
			t.Fatalf("iTerm2 splits a bits path with ' correctly into %q; the rule against it may go", argv)
		}
	}
	for _, bad := range []struct{ exe, shell string }{
		{"/opt/a$$b/bits", "/bin/zsh"},
		{"/opt/it's/bits", "/bin/zsh"},
		{"/opt/bits", "/opt/a$$b/zsh"},
		{`/opt/a\nb/bits`, "/bin/zsh"},
		{"/opt/a\nb/bits", "/bin/zsh"},
		{"/opt/bits", `/opt/a\b/zsh`},
	} {
		if _, _, _, err := itermParts(bad.exe, bad.shell); err == nil {
			t.Errorf("itermParts(%q, %q) succeeded, want an error", bad.exe, bad.shell)
		}
	}
	if runtime.GOOS == "windows" {
		return
	}
	// Each shell installed here runs the inner command as the login shell's -c
	// would, without -l and -i, which only add startup files. The inner
	// command then execs a stand-in for the login shell, since a real one
	// would run this machine's startup files.
	ran := 0
	for _, name := range loginShells {
		shell, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		ran++
		root := t.TempDir()
		login := filepath.Join(root, "login-shell")
		loginLog := filepath.Join(root, "login.log")
		if err := os.WriteFile(login, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > '"+loginLog+"'\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		for _, dir := range dirs {
			exe := filepath.Join(root, dir, "bits")
			if err := os.MkdirAll(filepath.Dir(exe), 0o700); err != nil {
				t.Fatal(err)
			}
			log := filepath.Join(root, "argv.log")
			script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + log + "'\n"
			if err := os.WriteFile(exe, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			_, inner, suffix, err := itermParts(exe, login)
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(shell, "-c", inner+quotedForm(link)+suffix)
			cmd.Env = append(os.Environ(), "HOME="+root)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%s: %v: %s", cmd, err, out)
			}
			for _, tc := range []struct {
				log  string
				want []string
			}{{log, []string{"deep-link", "--", link}}, {loginLog, []string{"-l"}}} {
				got, err := os.ReadFile(tc.log)
				if err != nil {
					t.Fatal(err)
				}
				if args := strings.Split(strings.TrimSuffix(string(got), "\n"), "\n"); !slices.Equal(args, tc.want) {
					t.Errorf("%s in %s: %s got %q, want %q", name, dir, filepath.Base(tc.log), args, tc.want)
				}
				if err := os.Remove(tc.log); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	t.Logf("ran the inner command in %d shells", ran)
}

func TestValidShell(t *testing.T) {
	const etcShells = "# List of acceptable shells\n/bin/bash\n/bin/csh\n/bin/dash\n/bin/ksh\n/bin/sh\n/bin/tcsh\n/bin/zsh\n/opt/homebrew/bin/fish\n" +
		"\t/opt/local/bin/bash  \n/opt/it's/zsh\n/opt/a$$b/zsh\n"
	cases := []struct {
		shell string
		want  bool
	}{
		{"/bin/zsh", true},
		{"/bin/sh", true},
		{"/bin/bash", true},
		{"/opt/local/bin/bash", true},
		{"/opt/it's/zsh", false},
		{"/opt/a$$b/zsh", false},
		{"/opt/homebrew/bin/fish", true},
		{"/bin/dash", true},
		{"/bin/ksh", true},
		{"/bin/tcsh", false},
		{"/bin/csh", false},
		{"/usr/local/bin/zsh", false},
		{"bin/zsh", false},
		{"zsh", false},
		{"", false},
		{"# List of acceptable shells", false},
	}
	for _, tc := range cases {
		if got := validShell(tc.shell, etcShells); got != tc.want {
			t.Errorf("validShell(%q) = %v, want %v", tc.shell, got, tc.want)
		}
	}
	if validShell("/bin/zsh", "") {
		t.Error("validShell accepts a shell without /etc/shells")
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
	if *updateGolden {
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
