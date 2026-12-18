package deeplink

import (
	"cmp"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The macOS handler is an AppleScript applet: compiled from generated source,
// it needs neither cgo nor Xcode, and receives links in its open location
// handler.
const (
	appName  = "Bits CLI URL Handler.app"
	bundleID = "com.datadoghq.bits-cli.url-handler"
	// The applet tells terminals by bundle id, so a renamed app still works.
	appleTerminal = "com.apple.Terminal"
	iTerm2        = "com.googlecode.iterm2"
	ghostty       = "com.mitchellh.ghostty"
	cmux          = "com.cmuxterm.app"
	wezterm       = "com.github.wez.wezterm"
	kitty         = "net.kovidgoyal.kitty"
	alacritty     = "org.alacritty"
	// linkChars are the only characters Build emits: url.Values escapes
	// everything else and turns spaces into +. The applet refuses any other
	// character before the link reaches a shell.
	linkChars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-._~%+&=?/:"
)

// terminals holds what differs per terminal, keyed by bundle id. The applet
// opens the link in the terminal registration chose when it is installed,
// else in Terminal, which every Mac has. The script holds only the chosen
// terminal's block and Terminal's: AppleScript loads a terminal's dictionary
// to compile a block that uses its terms, so a block for a terminal that is
// not installed does not compile.
//
// NOTE: Terminal's default "On startup, open: New window" opens a window when
// it launches, so a link that launches Terminal runs in that window rather
// than opening a second one, but only when it is provably a fresh, idle local
// shell: the only window, with one tab that is not busy and whose processes
// idleShell accepts. Those are the busy and processes properties of
// Terminal's tab class. The command must never be typed into an existing
// session, such as a restored window running ssh or a REPL, so anything else,
// including a launch window still busy after about 3 seconds, gets a new
// window.
var terminals = map[string]struct {
	// setting is the value of BITS_DEEP_LINK_TERMINAL that picks the terminal.
	setting string
	// automation is the terminal as System Settings lists it under
	// Automation, or "" for a terminal the applet starts with open, which
	// sends it no Apple Event and so needs no permission and no probe.
	automation string
	// command builds the AppleScript expression of theCommand from theURL.
	command func(executable, shell string) (string, error)
	// run opens a window running theCommand. It may read wasRunning, which
	// the probe sets, and theTerminalCommand, Terminal's command, which every
	// script but Terminal's sets.
	run string
	// loginShell is set for terminals that run bits through the user's login
	// shell rather than typing the command into one, so registration records
	// which shell that is.
	loginShell bool
	// handlers are the handlers run calls besides those every script holds.
	handlers string
}{
	appleTerminal: {"terminal", "Terminal", terminalCommand, `	tell application id "com.apple.Terminal"
		activate
		set reuse to false
		if not wasRunning then
			repeat 30 times
				try
					if (count of windows) = 1 then
						if (count of tabs of window 1) = 1 then
							if not (busy of tab 1 of window 1) then
								set reuse to my idleShell(processes of tab 1 of window 1)
							end if
						end if
					end if
				end try
				if reuse then exit repeat
				delay 0.1
			end repeat
		end if
		if reuse then
			do script theCommand in window 1
		else
			do script theCommand
		end if
	end tell`, false, ""},
	iTerm2: {"iterm2", "iTerm", loginCommand(""), `	tell application id "com.googlecode.iterm2"
		activate
		create window with default profile command theCommand
	end tell`, true, ""},
	// Ghostty types Terminal's command into the user's shell, as Terminal
	// does: in a new window, initial input is written to the shell as is, and
	// return presses Enter.
	//
	// NOTE: Ghostty opens a window when it launches, so a link that launches
	// Ghostty types the command into that window rather than opening a second
	// one, but only when it is provably a fresh, idle local shell: the only
	// window, with one tab holding one terminal whose foreground process,
	// Ghostty's pid property, isShell accepts. Ghostty tells no more about a
	// terminal, so a shell running a script or another shell in that window
	// cannot be told from an idle one. The command must never be typed into
	// an existing session, so a terminal that is already running is never
	// reused, and anything else, including a launch window whose foreground
	// process is still not a shell after about 3 seconds, gets a new window.
	// ps runs in the applet, not in Ghostty, which receives the tell's other
	// commands.
	//
	// NOTE: Ghostty before 1.3 has no scripting dictionary, so registering
	// it fails to compile the applet.
	ghostty: {"ghostty", "Ghostty", textCommand, `	try
		tell application id "com.mitchellh.ghostty"
			activate
			set theTerminal to missing value
			if not wasRunning then
				repeat 30 times
					try
						if (count of windows) = 1 then
							if (count of tabs of window 1) = 1 then
								if (count of terminals of tab 1 of window 1) = 1 then
									set thePid to pid of terminal 1 of tab 1 of window 1
									tell current application to set procName to do shell script "/bin/ps -o comm= -p " & thePid
									if my isShell(procName) then set theTerminal to terminal 1 of tab 1 of window 1
								end if
							end if
						end if
					end try
					if theTerminal is not missing value then exit repeat
					delay 0.1
				end repeat
			end if
			if theTerminal is missing value then
				set theConfig to new surface configuration
				set initial input of theConfig to theTerminalCommand & return
				new window with configuration theConfig
			else
` + typeCommand("theTerminal", "\t\t\t\t") + `
			end if
		end tell
` + scriptingDisabled, false, isShellHandler},
	// cmux runs no command of the applet's choosing when it creates a window,
	// and its socket accepts only processes cmux started, so typing the command
	// into the new window's shell is the only route.
	cmux: {"cmux", "cmux", textCommand, `	try
		tell application id "com.cmuxterm.app"
			activate
			set theWindow to new window
` + typeCommand("focused terminal of selected tab of theWindow", "\t\t\t") + `
		end tell
` + scriptingDisabled, false, ""},
	wezterm:   {"wezterm", "", loginCommand("/usr/bin/open -n -b " + wezterm + " --args start -- "), openRun, true, ""},
	kitty:     {"kitty", "", loginCommand("/usr/bin/open -n -b " + kitty + " --args "), openRun, true, ""},
	alacritty: {"alacritty", "", loginCommand("/usr/bin/open -n -b " + alacritty + " --args -e "), openRun, true, ""},
}

// scriptingDisabled ends the try around the blocks of Ghostty and cmux,
// which refuse every scripting command with macos-applescript = false in
// their config, but still count no windows rather than fail the probe. Their
// error names the setting, and the link then opens in Terminal. Any other
// error ends the link silently, as a failed probe does; a denied Automation
// permission fails the probe, before the block.
const scriptingDisabled = `	on error errMsg
		if errMsg contains "macos-applescript" then openInTerminal(theTerminalCommand)
	end try`

// typeCommand is the part of a block, indented by tabs, that types
// theCommand into terminal, a reference to a Ghostty or cmux terminal,
// through Ghostty's text action, whose \r presses Enter. A terminal and its
// surface appear shortly after the window; until then there is no terminal
// to name, an error, or perform action returns false, having done nothing, so
// the block retries until it returns true.
//
// NOTE: a perform action that timed out after the terminal ran it would be
// retried and type the command twice; the terminal has just answered other
// events, so it is not expected to stall.
func typeCommand(terminal, tabs string) string {
	return tabs + strings.ReplaceAll(`repeat 30 times
	try
		if (perform action ("text:" & theCommand & "\\r") on `+terminal+`) then exit repeat
	end try
	delay 0.1
end repeat`, "\n", "\n"+tabs)
}

// isShellHandler is the applet's isShell handler, which reports whether ps
// names procName, a process's command, as a shell: a login shell's starts
// with -, and a command may be a full path.
const isShellHandler = `
on isShell(procName)
	if procName starts with "-" and (length of procName) > 1 then set procName to text 2 thru -1 of procName
	if procName contains "/" then
		set AppleScript's text item delimiters to "/"
		set procName to last text item of procName
		set AppleScript's text item delimiters to ""
	end if
	return procName is in {"sh", "bash", "zsh", "fish", "dash", "ksh"}
end isShell
`

// openRun runs theCommand, an open command line. An error ends the link
// without a message, as a failed probe does.
const openRun = `	try
		do shell script theCommand
	end try`

// terminalCommand is typed into the user's shell in Terminal.
func terminalCommand(executable, _ string) (string, error) {
	exe, err := shellQuote(executable)
	if err != nil {
		return "", err
	}
	return appleScriptString(exe+" deep-link -- ") + " & quoted form of theURL", nil
}

// textCommand is terminalCommand written for Ghostty's text action, which
// reads Zig string escapes, where only a backslash starts one. The link holds
// no backslash, so its quoted form needs no escaping; the bits path's only
// backslashes are those shellQuote writes for a '.
func textCommand(executable, _ string) (string, error) {
	exe, err := shellQuote(executable)
	if err != nil {
		return "", err
	}
	return appleScriptString(strings.ReplaceAll(exe+" deep-link -- ", `\`, `\\`)) + " & quoted form of theURL", nil
}

// loginCommand returns a command that runs bits through shell, the user's
// login shell, after prefix: nothing for iTerm2, which runs the command
// itself, and the program and its arguments for a terminal run with do shell
// script. The login shell reads the user's startup files: a command a
// terminal runs itself starts with the environment of the GUI session,
// without what .zprofile or .zshrc export. -i makes zsh read .zshrc. After
// bits the inner command execs the shell as a login shell, so the window
// stays open with bits' output as Terminal's does. The AppleScript wraps the
// inner command, with the link's quoted form, in one more quoted form so it
// reaches the shell as one -c argument; it is parsed by sh, bash, zsh, dash,
// ksh and fish alike. do shell script runs the whole command with sh, which
// reads each quoted form as one word. The terminals started with open get a
// new instance of the terminal; without -n, open ignores the arguments when
// the terminal is already running.
//
// NOTE: with -i the shell runs its interactive startup files before bits, so
// their banners and update prompts appear first, and one that execs tmux or
// another program never returns to run the command.
//
// NOTE: the shell exec'ed after bits does not get iTerm2's automatic shell
// integration, which iTerm2 adds only to a shell it starts itself.
//
// NOTE: the paths obey loginParts' rules, which only iTerm2 needs, so one
// quoting serves every terminal.
//
// NOTE: each link starts another instance of the terminals started with
// open, with its own Dock icon in kitty and Alacritty.
func loginCommand(prefix string) func(executable, shell string) (string, error) {
	return func(executable, shell string) (string, error) {
		outer, inner, suffix, err := loginParts(executable, shell)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("%s & quoted form of (%s & quoted form of theURL & %s)",
			appleScriptString(prefix+outer), appleScriptString(inner), appleScriptString(suffix)), nil
	}
}

// loginParts returns the literal parts of the iTerm2 command: outer, then the
// quoted form of inner, the link's quoted form and suffix.
//
// iTerm2 first evaluates the command of a new window as an interpolated
// string, reading \(...) expressions and backslash escapes such as \n and
// \u in its literal parts, then replaces $$NAME$$ placeholders, asking the
// user for unknown ones. It then splits the result itself
// (componentsInShellCommand) and executes the words. That parser reads
// single quotes as sh does, except that it also reads backslash escapes
// inside them, and it skips tilde expansion for quoted words.
//
// NOTE: AppleScript's quoted form writes each ' as a closing quote, \' and
// an opening quote. The outer quoted form puts every backslash of inner
// inside quotes, where iTerm2's parser would read it, so inner must hold
// none: the link and the paths cannot contain a backslash, and the paths
// cannot contain ' either, which shellQuote would write with one. Then the
// only backslashes are the outer quoted form's own \', which the
// interpolation leaves alone and the parser reads outside quotes as ', and
// each quoted form is one word for iTerm2 as for the shells.
//
// NOTE: with "Run command in login shell" on in the default profile, a
// setting of current iTerm2 that is off by default, iTerm2 hands the command
// to the user's login shell instead (ITAddressBookMgr
// commandByWrappingCommandLine:). The quoting holds for POSIX shells and fish
// there too; tcsh, nushell or PowerShell may misparse the bits path, but
// links, which hold no quote or space, still cannot inject a command.
//
// NOTE: a bits path or shell containing $$ cannot be registered for iTerm2,
// since iTerm2 would read it as a placeholder, nor one containing '.
func loginParts(executable, shell string) (outer, inner, suffix string, err error) {
	exe, err := loginQuote(executable)
	if err != nil {
		return "", "", "", err
	}
	sh, err := loginQuote(shell)
	if err != nil {
		return "", "", "", err
	}
	return sh + " '-l' '-i' '-c' ", exe + " deep-link -- ", "; exec " + sh + " -l", nil
}

// loginQuote is shellQuote for a path in the iTerm2 command, which cannot
// hold $$ or ', as loginParts explains.
func loginQuote(p string) (string, error) {
	if strings.Contains(p, "$$") || strings.Contains(p, "'") {
		return "", fmt.Errorf("path %q contains $$ or ', which iTerm2 cannot run", p)
	}
	return shellQuote(p)
}

// loginShells are the shells loginCommand's quoting and flags work for: csh
// and tcsh take -l only alone, and nushell and PowerShell quote differently.
var loginShells = []string{"sh", "bash", "zsh", "fish", "dash", "ksh"}

// validShell reports whether shell can run iTerm2 links: an absolute path
// listed in etcShells, the contents of /etc/shells, that loginQuote accepts,
// naming one of loginShells.
func validShell(shell, etcShells string) bool {
	if !path.IsAbs(shell) || !slices.Contains(loginShells, path.Base(shell)) {
		return false
	}
	if _, err := loginQuote(shell); err != nil {
		return false
	}
	for line := range strings.Lines(etcShells) {
		if strings.TrimSpace(line) == shell {
			return true
		}
	}
	return false
}

// detected maps the environment of the chat that registers links to the
// terminal it runs in: the first row whose TERM_PROGRAM matches and whose
// env, if any, is set wins. cmux sets Ghostty's TERM_PROGRAM, so its row
// comes first. kitty and Alacritty set no TERM_PROGRAM, so their markers
// count only when it is empty: a tmux server they started passes them on to
// its panes, but tmux sets TERM_PROGRAM.
//
// NOTE: a terminal started from another terminal's shell inherits its
// TERM_PROGRAM, and tmux before 3.2 passes on the server's.
//
// NOTE: Warp has no supported way to run a command in a new window, so a
// chat in Warp keeps the previous terminal.
var detected = []struct{ termProgram, env, terminal string }{
	{"ghostty", "CMUX_WORKSPACE_ID", cmux},
	{"ghostty", "", ghostty},
	{"iTerm.app", "", iTerm2},
	{"Apple_Terminal", "", appleTerminal},
	{"WezTerm", "", wezterm},
	{"", "KITTY_WINDOW_ID", kitty},
	{"", "ALACRITTY_WINDOW_ID", alacritty},
}

// terminalFor returns the terminal links open in, read from the environment
// through getenv: BITS_DEEP_LINK_TERMINAL when it names one, else the
// terminal detected, else "", which keeps the previous terminal (Terminal at
// first). The setting lets a chat inside tmux, which hides the terminal,
// choose one.
//
// NOTE: an unknown BITS_DEEP_LINK_TERMINAL is ignored rather than reported:
// registration runs at the start of every chat and must not stop one.
//
// NOTE: a first registration from an unknown terminal stamps "", so a later
// chat in Terminal rebuilds the same applet once.
func terminalFor(getenv func(string) string) string {
	if setting := getenv("BITS_DEEP_LINK_TERMINAL"); setting != "" {
		for id, t := range terminals {
			if t.setting == setting {
				return id
			}
		}
	}
	termProgram := getenv("TERM_PROGRAM")
	for _, d := range detected {
		if d.termProgram == termProgram && (d.env == "" || getenv(d.env) != "") {
			return d.terminal
		}
	}
	return ""
}

// handlerScript is the applet's source. It never echoes a refused link, which
// comes from outside and may be crafted to mislead, and opens no terminal for
// it or once bits is gone, which would only show a shell error. The -- keeps a
// link from being read as a flag. An empty terminal means Terminal.
//
// Errors show in an alert, brought forward because the applet has no window:
// macOS replaces an app's first notification with its permission banner, so
// a fresh install would lose the first error. The alert closes itself, so the
// applet still quits.
//
// idleShell reports whether a Terminal tab's processes are exactly one login
// and one shell, the processes of a fresh window; a second shell may be
// running a script. Every script holds Terminal's block, which uses it.
//
// Another terminal's block runs only when installed finds the terminal.
// Otherwise openInTerminal opens the link in Terminal with Terminal's
// command, so removing the terminal does not break links. A return in
// Terminal's block there ends only the handler, and with it the link.
//
// Before the block of a terminal the applet sends Apple Events to, a probe
// takes the Automation prompt: macOS asks for permission on the applet's
// first Apple Event to the terminal, and that event fails or times out while
// the prompt is up. The probe's count windows has no side effect, so it is
// the only event retried; retrying do script or create window could run the
// link twice if a timed-out event was delivered anyway. It counts windows
// because AppleScript answers running and name locally, without an event. A
// denial shows an alert pointing to System Settings, without the link. Any
// other failure ends the link without a message: an uncaught error would show
// the applet's standard error dialog, which never closes itself and keeps the
// applet running. wasRunning is read before the probe, whose event launches
// the terminal.
//
// NOTE: each event has AppleScript's default 2-minute timeout, so a prompt
// left unanswered past both attempts, about 4 minutes, ends the link silently.
//
// NOTE: when the probe launches the terminal, Terminal still reuses its
// launch window, since wasRunning was read first and the probe only counts
// windows. iTerm2 may open its own launch window, as it did when the tell
// launched it.
//
// NOTE: should macOS ask "Where is …?" for a removed terminal whose block the
// fallback skips, the block can name the terminal through a variable, tell
// application theID inside using terms from application id "…", which
// resolves the application only when the block runs.
//
// NOTE: on macOS 12 the app is called System Preferences, not System
// Settings.
//
// NOTE: bitsInstalled counts any failure to resolve the bits path as not
// installed. A bits in a folder macOS protects, such as Documents, Desktop,
// Downloads, iCloud Drive or a removable volume, may make the applet ask for
// file access, and a denial reads as not installed. A package manager that
// deletes the old version the applet points to shows the message until the
// next chat registers the new one.
func handlerScript(executable, terminal, shell string) (string, error) {
	id := cmp.Or(terminal, appleTerminal)
	t, ok := terminals[id]
	if !ok {
		return "", fmt.Errorf("unknown terminal %q", terminal)
	}
	command, err := t.command(executable, shell)
	if err != nil {
		return "", err
	}
	open, handlers := openBlock(id), ""
	if id != appleTerminal {
		fallback, err := terminalCommand(executable, shell)
		if err != nil {
			return "", err
		}
		open = fmt.Sprintf("\tset theTerminalCommand to %s\n\tif installed(%s) then\n%s\n\telse\n\t\topenInTerminal(theTerminalCommand)\n\tend if",
			fallback, appleScriptString(id), indent(open))
		handlers = "\non openInTerminal(theCommand)\n" + openBlock(appleTerminal) + "\nend openInTerminal\n" + t.handlers + installedHandler
	}
	ids := make([]string, 0, len(linkChars))
	for _, r := range linkChars {
		ids = append(ids, strconv.Itoa(int(r)))
	}
	return fmt.Sprintf(`on open location theURL
	try
		set theCommand to commandFor(theURL)
	on error
		activate
		display alert "Bits CLI" message "That link isn't a valid Bits CLI link." as warning giving up after 10
		return
	end try
	if not bitsInstalled() then
		activate
		display alert "Bits CLI" message "Bits CLI isn't installed anymore." as warning giving up after 10
		return
	end if
%[1]s
end open location

on idleShell(procs)
	set logins to 0
	set shells to 0
	repeat with proc in procs
		set procName to contents of proc
		if procName is "login" then
			set logins to logins + 1
		else
			if procName starts with "-" and (length of procName) > 1 then set procName to text 2 thru -1 of procName
			if procName is not in {"sh", "bash", "zsh", "fish", "dash", "ksh"} then return false
			set shells to shells + 1
		end if
	end repeat
	return logins = 1 and shells = 1
end idleShell

on bitsInstalled()
	set bitsPath to %[2]s
	try
		(POSIX file bitsPath) as alias
		return true
	on error
		return false
	end try
end bitsInstalled

on commandFor(theURL)
	if not (theURL starts with %[3]s) then error "not a Bits CLI link"
	set codePoints to id of theURL
	repeat with i from 1 to count of codePoints
		if (item i of codePoints) is not in {%[4]s} then error "unexpected character"
	end repeat
	return %[5]s
end commandFor
%[6]s`, open, appleScriptString(executable), appleScriptString(scheme+"://"), strings.Join(ids, ", "), command, handlers), nil
}

// installedHandler reports whether the application with bundleID is
// installed. exists application id raises an error for a missing app rather
// than answering false, so a failed lookup counts as not installed. name is
// answered locally, without launching the app or sending it an event.
const installedHandler = `
on installed(bundleID)
	try
		name of application id bundleID
		return true
	on error
		return false
	end try
end installed
`

// openBlock is the part of the applet that opens a window in terminal id
// running theCommand: the probe for a terminal the applet sends Apple Events
// to, then its run block.
func openBlock(id string) string {
	t := terminals[id]
	if t.automation == "" {
		return t.run
	}
	return fmt.Sprintf(`	set wasRunning to running of application id %[1]s
	try
		tell application id %[1]s to count windows
	on error number errNum
		if errNum is not in {-1743, -1712, -600, -609} then return
		delay 1
		try
			tell application id %[1]s to count windows
		on error number errNum
			if errNum is -1743 then
				activate
				display alert "Bits CLI" message %[2]s as warning giving up after 10
			end if
			return
		end try
	end try
%[3]s`, appleScriptString(id),
		appleScriptString("Allow Bits CLI URL Handler to control "+t.automation+" in System Settings → Privacy & Security → Automation."),
		t.run)
}

// indent indents every line of block by one more tab.
func indent(block string) string {
	return "\t" + strings.ReplaceAll(block, "\n", "\n\t")
}

// shellQuote quotes path for the user's login shell, which may be sh, bash,
// zsh or fish, and for iTerm2's command parser. Fish treats \\ and \' as
// escapes even inside single quotes, so a backslash cannot be quoted for
// every shell; control and format characters could hide what the terminal
// runs.
//
// NOTE: in Terminal the command is typed into the user's shell, and this
// quoting covers POSIX shells and fish only: csh and tcsh expand ! in the bits
// path, and PowerShell and nushell quote differently. Links never contain !
// or ', so they cannot inject a command in any of them.
func shellQuote(path string) (string, error) {
	if !utf8.ValidString(path) {
		return "", fmt.Errorf("bits path %q is not valid UTF-8", path)
	}
	if strings.IndexFunc(path, func(r rune) bool { return !unicode.IsGraphic(r) }) >= 0 {
		return "", fmt.Errorf("bits path %q contains control characters", path)
	}
	if strings.Contains(path, `\`) {
		return "", fmt.Errorf(`bits path %q contains \, which macOS terminals cannot run`, path)
	}
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'", nil
}

var appleScriptQuoter = strings.NewReplacer(`\`, `\\`, `"`, `\"`)

func appleScriptString(s string) string {
	return `"` + appleScriptQuoter.Replace(s) + `"`
}

// infoPlist replaces the one osacompile writes so the bundle claims the scheme.
// It keeps the applet's executable, icon, type and signature. LSUIElement
// hides the applet from the Dock while still letting it show an alert.
func infoPlist(version int) string {
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>CFBundleDevelopmentRegion</key>
	<string>en</string>
	<key>CFBundleExecutable</key>
	<string>applet</string>
	<key>CFBundleIconFile</key>
	<string>applet</string>
	<key>CFBundleIdentifier</key>
	<string>%s</string>
	<key>CFBundleInfoDictionaryVersion</key>
	<string>6.0</string>
	<key>CFBundleName</key>
	<string>Bits CLI URL Handler</string>
	<key>CFBundlePackageType</key>
	<string>APPL</string>
	<key>CFBundleSignature</key>
	<string>aplt</string>
	<key>CFBundleURLTypes</key>
	<array>
		<dict>
			<key>CFBundleURLName</key>
			<string>Bits CLI link</string>
			<key>CFBundleURLSchemes</key>
			<array>
				<string>%s</string>
			</array>
		</dict>
	</array>
	<key>CFBundleVersion</key>
	<string>%d</string>
	<key>LSUIElement</key>
	<true/>
	<key>NSAppleEventsUsageDescription</key>
	<string>Bits CLI opens links from Datadog in your terminal.</string>
</dict>
</plist>
`, bundleID, scheme, version)
}
