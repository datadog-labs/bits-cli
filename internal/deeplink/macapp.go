package deeplink

import (
	"cmp"
	"fmt"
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
	// linkChars are the only characters Build emits: url.Values escapes
	// everything else and turns spaces into +. The applet refuses any other
	// character before the link reaches a shell.
	linkChars = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-._~%+&=?/:"
)

// terminals holds what differs per terminal: command builds theCommand up to
// the quoted link, and tell runs it in a window. The script holds only the
// chosen terminal's block: AppleScript loads the terminal's dictionary to
// compile it, so a block for a terminal that is not installed does not
// compile.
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
	command func(executable string) (string, error)
	tell    string
}{
	appleTerminal: {terminalCommand, `	set wasRunning to running of application id "com.apple.Terminal"
	tell application id "com.apple.Terminal"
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
	end tell`},
	iTerm2: {itermCommand, `	tell application id "com.googlecode.iterm2"
		activate
		create window with default profile command theCommand
	end tell`},
}

// terminalCommand is typed into the user's shell in Terminal.
func terminalCommand(executable string) (string, error) {
	exe, err := shellQuote(executable)
	if err != nil {
		return "", err
	}
	return exe + " deep-link -- ", nil
}

// itermScript runs bits with the link, then the user's login shell, so the
// window stays open with bits' output as Terminal's does. Bits and the link
// arrive as $1 and $2, so the script holds no outside text.
//
// NOTE: that login shell does not get iTerm2's automatic shell integration,
// which iTerm2 adds only to a shell it starts itself. When the default
// profile uses a custom shell, it is the account's shell instead, since
// iTerm2 sets SHELL to the account's shell.
const itermScript = `"$1" deep-link -- "$2"; exec "${SHELL:-/bin/zsh}" -l`

// itermCommand starts sh with itermScript. iTerm2 first evaluates the
// command of a new window as an interpolated string, reading \(...)
// expressions and backslash escapes in its literal parts, then replaces
// $$NAME$$ placeholders, asking the user for unknown ones. It then splits the
// result itself (componentsInShellCommand) and executes the words. That
// parser reads single quotes as sh does, except that it also reads backslash
// escapes inside them, and it skips tilde expansion for quoted words. The
// bits path cannot contain a backslash, which both steps would read, so
// shellQuote's form is one word for it.
//
// NOTE: with "Run command in login shell" on in the default profile, a
// setting of current iTerm2 that is off by default, iTerm2 hands the command
// to the user's login shell instead (ITAddressBookMgr
// commandByWrappingCommandLine:). shellQuote's form holds for POSIX shells
// and fish there too; tcsh, nushell or PowerShell may misparse the bits path,
// but links, which hold no quote or space, still cannot inject a command.
//
// NOTE: a bits path containing $$ cannot be registered for iTerm2, since
// iTerm2 would read it as a placeholder.
func itermCommand(executable string) (string, error) {
	if strings.Contains(executable, "$$") {
		return "", fmt.Errorf("bits path %q contains $$, which iTerm2 cannot run", executable)
	}
	exe, err := shellQuote(executable)
	if err != nil {
		return "", err
	}
	return "'/bin/sh' '-c' '" + itermScript + "' 'sh' " + exe + " ", nil
}

// terminalFor maps TERM_PROGRAM to the terminal links open in:
//
//	iTerm.app      → iTerm2
//	Apple_Terminal → Terminal
//	anything else  → "", which keeps the previous terminal (Terminal at first)
//
// NOTE: a first registration from an unknown terminal stamps "", so a later
// chat in Terminal rebuilds the same applet once.
func terminalFor(termProgram string) string {
	switch termProgram {
	case "iTerm.app":
		return iTerm2
	case "Apple_Terminal":
		return appleTerminal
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
// running a script. Every script holds it, so only one
// script differs per terminal.
//
// NOTE: bitsInstalled counts any failure to resolve the bits path as not
// installed. A bits in a folder macOS protects, such as Documents, Desktop,
// Downloads, iCloud Drive or a removable volume, may make the applet ask for
// file access, and a denial reads as not installed. A package manager that
// deletes the old version the applet points to shows the message until the
// next chat registers the new one.
func handlerScript(executable, terminal string) (string, error) {
	t, ok := terminals[cmp.Or(terminal, appleTerminal)]
	if !ok {
		return "", fmt.Errorf("unknown terminal %q", terminal)
	}
	command, err := t.command(executable)
	if err != nil {
		return "", err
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
%s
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
	set bitsPath to %s
	try
		(POSIX file bitsPath) as alias
		return true
	on error
		return false
	end try
end bitsInstalled

on commandFor(theURL)
	if not (theURL starts with %s) then error "not a Bits CLI link"
	set codePoints to id of theURL
	repeat with i from 1 to count of codePoints
		if (item i of codePoints) is not in {%s} then error "unexpected character"
	end repeat
	return %s & quoted form of theURL
end commandFor
`, t.tell, appleScriptString(executable), appleScriptString(scheme+"://"), strings.Join(ids, ", "), appleScriptString(command)), nil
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
