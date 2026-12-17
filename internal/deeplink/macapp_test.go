package deeplink

import (
	"cmp"
	"flag"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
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
	// The terminals that run bits through the login shell cannot run a bits
	// path containing '.
	const loginExe = `/Users/me/My "Tools"/bits`
	cases := []struct {
		exe      string
		terminal string
		golden   string
	}{
		{exe, appleTerminal, "handler-terminal.applescript"},
		{exe, "", "handler-terminal.applescript"},
		{loginExe, iTerm2, "handler-iterm.applescript"},
		{exe, ghostty, "handler-ghostty.applescript"},
		{exe, cmux, "handler-cmux.applescript"},
		{loginExe, wezterm, "handler-wezterm.applescript"},
		{loginExe, kitty, "handler-kitty.applescript"},
		{loginExe, alacritty, "handler-alacritty.applescript"},
		{loginExe, rex, "handler-rex.applescript"},
	}
	for _, tc := range cases {
		got, err := handlerScript(tc.exe, tc.terminal, "/bin/zsh")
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
		id := cmp.Or(tc.terminal, appleTerminal)
		probe := "tell application id " + appleScriptString(id) + " to count windows"
		if name := terminals[id].automation; name != "" {
			if !strings.Contains(got, "control "+name+" in System Settings") {
				t.Errorf("handlerScript(%q) alert does not name %s", tc.terminal, name)
			}
			if !strings.Contains(got, probe) {
				t.Errorf("handlerScript(%q) does not probe the terminal", tc.terminal)
			}
		} else if strings.Contains(got, probe) {
			t.Errorf("handlerScript(%q) probes a terminal it sends no Apple Event", tc.terminal)
		}
		// Any other terminal falls back to Terminal, with Terminal's command,
		// when it is not installed.
		if id != appleTerminal {
			check, fallback, ok := strings.Cut(got, "if installed("+appleScriptString(id)+") then\n")
			if !ok || strings.Contains(check, "to count windows") || !strings.Contains(fallback, "control Terminal in System Settings") {
				t.Errorf("handlerScript(%q) does not check the terminal is installed before any event, with Terminal as the fallback", tc.terminal)
			}
			_, fallback, _ = strings.Cut(fallback, "\telse\n")
			command, err := terminalCommand(tc.exe, "")
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(fallback, "\t\tset theCommand to "+command+"\n") {
				t.Errorf("handlerScript(%q) does not give Terminal its own command in the fallback", tc.terminal)
			}
		}
		// The probe launches the terminal, so wasRunning must be read first.
		if w := strings.Index(got, "set wasRunning to running of application id"); w < 0 || w > strings.Index(got, "to count windows") {
			t.Errorf("handlerScript(%q) reads wasRunning after the probe", tc.terminal)
		}
	}
	bad := []struct{ exe, terminal string }{
		{exe, "com.example.terminal"},
		{exe, iTerm2},
	}
	for _, terminal := range []string{appleTerminal, iTerm2, ghostty, cmux, wezterm, kitty, alacritty, rex} {
		for _, exe := range []string{`/Users/me/a\b/bits`, "/Users/me/a\nb/bits", "/Users/me/a\u202eb/bits", "/Users/me/a\xffb/bits"} {
			bad = append(bad, struct{ exe, terminal string }{exe, terminal})
		}
	}
	for _, terminal := range []string{wezterm, kitty, alacritty, rex} {
		for _, exe := range []string{"/Users/me/it's/bits", "/Users/me/a$$b/bits"} {
			bad = append(bad, struct{ exe, terminal string }{exe, terminal})
		}
	}
	for _, bad := range bad {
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

// hostileDirs name directories a bits path may run through; each means
// something to a shell, to AppleScript or to iTerm2.
var hostileDirs = []string{"plain", "My Tools", `"q"`, "$(touch x)", "`id`", "a;b", "é", "~", "$HOME", "a$", "¬ «x»"}

// evalCommand evaluates expr, an AppleScript expression of the forms the
// applet builds commands with: string literals, variables, quoted form of and
// parentheses joined by &. vars holds the variables' values.
func evalCommand(t *testing.T, expr string, vars map[string]string) string {
	t.Helper()
	rest := expr
	var term func() string
	join := func() string {
		var b strings.Builder
		for {
			b.WriteString(term())
			rest = strings.TrimLeft(rest, " ")
			after, ok := strings.CutPrefix(rest, "& ")
			if !ok {
				return b.String()
			}
			rest = after
		}
	}
	term = func() string {
		rest = strings.TrimLeft(rest, " ")
		if after, ok := strings.CutPrefix(rest, "quoted form of "); ok {
			rest = after
			return quotedForm(term())
		}
		if after, ok := strings.CutPrefix(rest, "("); ok {
			rest = after
			v := join()
			if rest, ok = strings.CutPrefix(rest, ")"); !ok {
				t.Fatalf("unclosed ( in %s", expr)
			}
			return v
		}
		if after, ok := strings.CutPrefix(rest, `"`); ok {
			var b strings.Builder
			for i := 0; i < len(after); i++ {
				switch after[i] {
				case '\\':
					i++
					b.WriteByte(after[i])
				case '"':
					rest = after[i+1:]
					return b.String()
				default:
					b.WriteByte(after[i])
				}
			}
			t.Fatalf("unterminated string in %s", expr)
		}
		for name, v := range vars {
			if after, ok := strings.CutPrefix(rest, name); ok {
				rest = after
				return v
			}
		}
		t.Fatalf("cannot evaluate %q in %s", rest, expr)
		return ""
	}
	v := join()
	if rest != "" {
		t.Fatalf("cannot evaluate %q in %s", rest, expr)
	}
	return v
}

// loggingTool writes an executable at path that writes its arguments, each
// followed by a NUL, to path.log.
func loggingTool(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\nprintf '%s\\0' \"$@\" > \"$0.log\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
}

// toolArgs returns, and removes, the arguments the logging tool at path logged.
func toolArgs(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path + ".log")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path + ".log"); err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
}

// launchCommand runs line, the shell command line that starts a terminal
// run with do shell script, through sh with a fake in place of program, the
// program the line starts with. The fake must get args, then login with -l
// -i -c and one command, which launchCommand returns.
func launchCommand(t *testing.T, line, program string, args []string, login string) string {
	t.Helper()
	rest, ok := strings.CutPrefix(line, quotedForm(program))
	// Only a program whose path needs no quoting, such as open, may appear
	// unquoted.
	if !ok && !strings.ContainsAny(program, " '") {
		rest, ok = strings.CutPrefix(line, program+" ")
		rest = " " + rest
	}
	if !ok {
		t.Fatalf("command %q does not run %s", line, program)
	}
	fake := filepath.Join(filepath.Dir(login), "program")
	loggingTool(t, fake)
	if out, err := exec.Command("/bin/sh", "-c", quotedForm(fake)+rest).CombinedOutput(); err != nil {
		t.Fatalf("sh -c %q: %v: %s", line, err, out)
	}
	got := toolArgs(t, fake)
	want := slices.Concat(args, []string{login, "-l", "-i", "-c"})
	if len(got) != len(want)+1 || !slices.Equal(got[:len(want)], want) {
		t.Fatalf("%s got %q, want %q and one command", program, got, want)
	}
	return got[len(want)]
}

// rexApp stands for the Rex app the applet finds when a link is clicked. Its
// space and quote make sure the applet quotes the path it finds.
const rexApp = "/Users/me/My Apps/Rex 'b'.app/"

// shellLine is the command line terminal's run block passes to do shell
// script for command, the value of theCommand, with Rex installed at rexApp.
func shellLine(t *testing.T, terminal, command string) string {
	t.Helper()
	run := terminals[terminal].run
	_, expr, ok := strings.Cut(run, "do shell script ")
	expr, _, found := strings.Cut(expr, "\n")
	if !ok || !found {
		t.Fatalf("%s runs no shell command:\n%s", terminal, run)
	}
	return evalCommand(t, expr, map[string]string{
		"theCommand":                      command,
		`appPath("com.superlogical.rex")`: rexApp,
	})
}

// checkLoginCommand runs inner, a login shell command, in every shell
// installed here, as the login shell's -c would without -l and -i, which only
// add startup files. It must run exe, a logging tool, with deep-link -- link
// and then exec login, a logging stand-in for the login shell, with -l.
func checkLoginCommand(t *testing.T, inner, exe, login, link string) {
	t.Helper()
	for _, name := range loginShells {
		shell, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		cmd := exec.Command(shell, "-c", inner)
		cmd.Env = append(os.Environ(), "HOME="+filepath.Dir(login))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %v: %s", cmd, err, out)
		}
		if got := toolArgs(t, exe); !slices.Equal(got, []string{"deep-link", "--", link}) {
			t.Errorf("%s -c %q ran bits with %q, want deep-link -- %q", name, inner, got, link)
		}
		if got := toolArgs(t, login); !slices.Equal(got, []string{"-l"}) {
			t.Errorf("%s -c %q exec'ed the login shell with %q, want -l", name, inner, got)
		}
	}
}

// launches are the terminals run with do shell script, the program each
// command line starts, and the arguments it must get before the login shell
// command.
var launches = []struct {
	terminal string
	program  string
	args     []string
}{
	{wezterm, "/usr/bin/open", []string{"-n", "-b", wezterm, "--args", "start", "--"}},
	{kitty, "/usr/bin/open", []string{"-n", "-b", kitty, "--args"}},
	{alacritty, "/usr/bin/open", []string{"-n", "-b", alacritty, "--args", "-e"}},
	{rex, rexApp + rexBinary, []string{"run", "--shell=none", "--"}},
}

// Whatever the bits path and the link hold, a terminal run with do shell
// script must get the login shell command as one argument, and the shell
// must run bits with exactly deep-link -- and the link.
func TestLaunchCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("runs commands through a POSIX sh")
	}
	links := []string{
		Build(Link{Conversation: id}),
		Build(Link{Conversation: id}) + "&q=--settings%3Dx&q=-e&q=--&q=a+b%27%24%28id%29%60id%60%0A%E2%9C%93",
	}
	root := t.TempDir()
	login := filepath.Join(root, "login-shell")
	loggingTool(t, login)
	for _, dir := range hostileDirs {
		exe := filepath.Join(root, dir, "bits")
		if err := os.MkdirAll(filepath.Dir(exe), 0o700); err != nil {
			t.Fatal(err)
		}
		loggingTool(t, exe)
		for _, link := range links {
			if !inLinkChars(link) {
				t.Fatalf("the applet refuses %q", link)
			}
			// Every terminal gets the same login shell command, so the
			// shells run it once.
			var inner string
			for _, tc := range launches {
				expr, err := terminals[tc.terminal].command(exe, login)
				if err != nil {
					t.Fatalf("command(%q) for %s: %v", exe, tc.terminal, err)
				}
				line := shellLine(t, tc.terminal, evalCommand(t, expr, map[string]string{"theURL": link}))
				got := launchCommand(t, line, tc.program, tc.args, login)
				if inner != "" && got != inner {
					t.Fatalf("%s gets %q, another terminal %q", tc.terminal, got, inner)
				}
				inner = got
			}
			checkLoginCommand(t, inner, exe, login, link)
		}
	}
}

// zigUnescape ports Ghostty's string literal parsing (src/config/string.zig,
// which uses Zig's parseEscapeSequence), which its text action applies to
// the text it sends.
func zigUnescape(s string) (string, bool) {
	simple := map[byte]string{'n': "\n", 'r': "\r", 't': "\t", '\\': "\\", '\'': "'", '"': `"`}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			b.WriteByte(s[i])
			continue
		}
		i++
		if i == len(s) {
			return "", false
		}
		if v, ok := simple[s[i]]; ok {
			b.WriteString(v)
			continue
		}
		switch {
		case s[i] == 'x' && i+2 < len(s):
			n, err := strconv.ParseUint(s[i+1:i+3], 16, 8)
			if err != nil {
				return "", false
			}
			b.WriteByte(byte(n))
			i += 2
		case s[i] == 'u' && strings.HasPrefix(s[i+1:], "{"):
			end := strings.IndexByte(s[i:], '}')
			if end < 0 {
				return "", false
			}
			n, err := strconv.ParseUint(s[i+2:i+end], 16, 21)
			if err != nil {
				return "", false
			}
			b.WriteRune(rune(n))
			i += end
		default:
			return "", false
		}
	}
	return b.String(), true
}

// cmux must type exactly Terminal's command and Enter, whatever the bits path
// holds: shellQuote writes a ' with a backslash, which Ghostty's text action
// would otherwise read as an escape.
func TestCmuxCommand(t *testing.T) {
	run := terminals[cmux].run
	_, action, ok := strings.Cut(run, "perform action ")
	action, _, found := strings.Cut(action, " on focused terminal of selected tab of theWindow")
	if !ok || !found {
		t.Fatalf("cmux block performs no action:\n%s", run)
	}
	links := []string{
		Build(Link{Conversation: id}),
		Build(Link{Conversation: id}) + "&q=a%5C%27%22%0A%0D%24%28id%29",
	}
	// The paths holding a backslash check that both builders refuse them.
	dirs := append([]string{"it's", `a'\''b`, `"x"`, `\n`}, hostileDirs...)
	for _, dir := range dirs {
		exe := "/Users/me/" + dir + "/bits"
		cmuxExpr, cmuxErr := terminals[cmux].command(exe, "")
		terminalExpr, terminalErr := terminalCommand(exe, "")
		if (cmuxErr == nil) != (terminalErr == nil) {
			t.Fatalf("command(%q): cmux %v, Terminal %v", exe, cmuxErr, terminalErr)
		}
		if cmuxErr != nil {
			continue
		}
		for _, link := range links {
			vars := map[string]string{"theURL": link}
			vars["theCommand"] = evalCommand(t, cmuxExpr, vars)
			name, text, _ := strings.Cut(evalCommand(t, action, vars), ":")
			typed, ok := zigUnescape(text)
			want := evalCommand(t, terminalExpr, vars) + "\r"
			if name != "text" || !ok || typed != want {
				t.Errorf("cmux performs %s with %q, which types %q (%v), want %q", name, text, typed, ok, want)
			}
		}
	}
}

// The applet builds theCommand from the iTerm2 command's parts and quoted
// forms. Whatever the bits path holds, iTerm2 must run the login shell with
// exactly -l -i -c and the inner command, and each shell must run bits with
// deep-link -- and the link.
func TestITermCommand(t *testing.T) {
	link := Build(Link{Conversation: id}) + "&q=a+b%27%24%28id%29"
	for _, dir := range hostileDirs {
		exe := "/Users/me/" + dir + "/bits"
		outer, inner, suffix, err := loginParts(exe, "/bin/zsh")
		if err != nil {
			t.Fatalf("loginParts(%q): %v", exe, err)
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
		outer, _, suffix, err := loginParts("/Users/me/bits", "/bin/zsh")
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
		if _, _, _, err := loginParts(bad.exe, bad.shell); err == nil {
			t.Errorf("loginParts(%q, %q) succeeded, want an error", bad.exe, bad.shell)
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
		for _, dir := range hostileDirs {
			exe := filepath.Join(root, dir, "bits")
			if err := os.MkdirAll(filepath.Dir(exe), 0o700); err != nil {
				t.Fatal(err)
			}
			log := filepath.Join(root, "argv.log")
			script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + log + "'\n"
			if err := os.WriteFile(exe, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			_, inner, suffix, err := loginParts(exe, login)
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
	cases := []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{"TERM_PROGRAM": "iTerm.app"}, iTerm2},
		{map[string]string{"TERM_PROGRAM": "Apple_Terminal"}, appleTerminal},
		{map[string]string{"TERM_PROGRAM": "ghostty"}, ghostty},
		{map[string]string{"TERM_PROGRAM": "ghostty", "CMUX_WORKSPACE_ID": "w1"}, cmux},
		{map[string]string{"TERM_PROGRAM": "WezTerm"}, wezterm},
		{map[string]string{"KITTY_WINDOW_ID": "1"}, kitty},
		{map[string]string{"ALACRITTY_WINDOW_ID": "1"}, alacritty},
		{map[string]string{"TERM_PROGRAM": "Apple_Terminal", "CMUX_WORKSPACE_ID": "w1"}, appleTerminal},
		// A tmux server started in kitty passes KITTY_WINDOW_ID to its panes.
		{map[string]string{"TERM_PROGRAM": "tmux", "KITTY_WINDOW_ID": "1"}, ""},
		{map[string]string{"TERM_PROGRAM": "Apple_Terminal", "ALACRITTY_WINDOW_ID": "1"}, appleTerminal},
		{map[string]string{"TERM_PROGRAM": "tmux"}, ""},
		{map[string]string{"TERM_PROGRAM": "WarpTerminal"}, ""},
		{map[string]string{"TERM_PROGRAM": "rex"}, rex},
		{map[string]string{"REX_APP": "/Applications/Rex.app"}, rex},
		{map[string]string{"TERM_PROGRAM": "ghostty", "REX_APP": "/Applications/Rex.app"}, rex},
		{map[string]string{"TERM_PROGRAM": "tmux", "REX_APP": "/Applications/Rex.app"}, ""},
		{map[string]string{"BITS_DEEP_LINK_TERMINAL": "rex"}, rex},
		{map[string]string{"TERM_PROGRAM": "vscode"}, ""},
		{map[string]string{"CMUX_WORKSPACE_ID": "w1"}, ""},
		{map[string]string{}, ""},
		{map[string]string{"TERM_PROGRAM": "tmux", "BITS_DEEP_LINK_TERMINAL": "kitty"}, kitty},
		{map[string]string{"TERM_PROGRAM": "iTerm.app", "BITS_DEEP_LINK_TERMINAL": "terminal"}, appleTerminal},
		{map[string]string{"BITS_DEEP_LINK_TERMINAL": "iterm2"}, iTerm2},
		{map[string]string{"BITS_DEEP_LINK_TERMINAL": "ghostty"}, ghostty},
		{map[string]string{"BITS_DEEP_LINK_TERMINAL": "cmux"}, cmux},
		{map[string]string{"BITS_DEEP_LINK_TERMINAL": "wezterm"}, wezterm},
		{map[string]string{"BITS_DEEP_LINK_TERMINAL": "alacritty"}, alacritty},
		// An unknown setting keeps detection.
		{map[string]string{"TERM_PROGRAM": "iTerm.app", "BITS_DEEP_LINK_TERMINAL": "warp"}, iTerm2},
		{map[string]string{"TERM_PROGRAM": "iTerm.app", "BITS_DEEP_LINK_TERMINAL": "Kitty"}, iTerm2},
		{map[string]string{"BITS_DEEP_LINK_TERMINAL": "com.apple.Terminal"}, ""},
	}
	for _, tc := range cases {
		if got := terminalFor(func(key string) string { return tc.env[key] }); got != tc.want {
			t.Errorf("terminalFor(%v) = %q, want %q", tc.env, got, tc.want)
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
