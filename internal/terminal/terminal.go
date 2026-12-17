// Package terminal names the terminal, multiplexer, and remote session a
// process runs in, from the environment it inherits.
package terminal

import (
	"cmp"
	"slices"
	"strings"
)

// Env holds only names from this package's tables, never an environment
// value, so it cannot carry a path, host, or user name.
type Env struct {
	// Terminal is the emulator or IDE drawing the session, "other" for an
	// unlisted TERM_PROGRAM, or empty when nothing identifies it.
	Terminal string
	// Multiplexer is "tmux", "zellij", or "screen" anywhere between this
	// process and the terminal, which TERM carries over SSH, or empty.
	Multiplexer string
	SSH         bool
}

// Detect reads the environment through getenv, never the terminal. It runs
// per request rather than once: about 40 lookups, ~150ns, since Go caches the
// environment on Unix.
//
// NOTE: Each variable is set by one program and inherited by everything it
// launches, so the environment cannot always tell which terminal is
// innermost. Detect follows one order, trusting first what is rewritten most
// reliably:
//  1. TERM outside a multiplexer: every terminal sets it, even kitty, which
//     keeps an inherited TERM_PROGRAM, and SSH forwards it. tmux and screen
//     set it from their own configuration, so under any multiplexer it is
//     skipped.
//  2. TERMINAL_EMULATOR, as JetBrains IDEs keep an inherited TERM_PROGRAM.
//  3. TERM_PROGRAM, which every terminal that sets it overwrites.
//  4. Markers such as KITTY_WINDOW_ID, only when TERM_PROGRAM is unset or
//     tmux's, as they outlive the terminal that set them.
//
// When these disagree it can name the wrong program: a terminal configured
// with another's TERM (iTerm2 with xterm-kitty) reports that one, a terminal
// launched from another can report its parent, Terminal.app goes unnamed in
// tmux, and a terminal named only by TERM goes unnamed in a multiplexer over
// SSH. Windsurf and Antigravity on Linux or Windows report vscode. A few
// misnamed sessions are noise in usage counts; a consumer that acts on the
// answer must confirm it with the terminal, as graphics does with XTVERSION.
func Detect(getenv func(string) string) Env {
	mux := multiplexer(getenv)
	return Env{
		Terminal:    emulator(getenv, mux),
		Multiplexer: mux,
		SSH:         getenv("SSH_CONNECTION") != "" || getenv("SSH_CLIENT") != "" || getenv("SSH_TTY") != "",
	}
}

// Program names the terminal from TERM_PROGRAM alone, for a caller that needs
// the app a person opened rather than the innermost terminal: SSH does not
// forward TERM_PROGRAM, and tmux replaces it.
func Program(getenv func(string) string) string {
	return programs[strings.ToLower(getenv("TERM_PROGRAM"))]
}

// programs maps lowercase TERM_PROGRAM values, which terminals that set it
// overwrite for their children. kitty and screen never set it and keep an
// inherited one, so neither is listed: kitty is told by TERM and markers.
var programs = map[string]string{
	"apple_terminal": "apple-terminal",
	"ghostty":        "ghostty",
	"hyper":          "hyper",
	"iterm.app":      "iterm2",
	"mintty":         "mintty",
	"rex":            "rex",
	"tabby":          "tabby",
	"warpterminal":   "warp",
	"wezterm":        "wezterm",
	"zed":            "zed",
	// The zellij desktop app, which also sets KITTY_WINDOW_ID.
	"zellij": "zellij",
}

// marker names a terminal when variable is set and, if contains is not empty,
// its lowercase value contains it.
type marker struct {
	variable, contains, name string
}

// terms name a terminal by the TERM it sets.
var terms = []marker{
	{"TERM", "ghostty", "ghostty"},
	{"TERM", "kitty", "kitty"},
	{"TERM", "alacritty", "alacritty"},
	{"TERM", "foot", "foot"},
	{"TERM", "wezterm", "wezterm"},
	{"TERM", "xterm-rex", "rex"},
}

// vscodeForks tell VS Code forks apart: they all set TERM_PROGRAM=vscode. The
// askpass path is matched on the app bundle or remote server directory, never
// on a bare name a home directory could contain.
var vscodeForks = []marker{
	{"CURSOR_TRACE_ID", "", "cursor"},
	{"VSCODE_GIT_ASKPASS_MAIN", "/cursor.app/", "cursor"},
	{"VSCODE_GIT_ASKPASS_MAIN", "/.cursor-server/", "cursor"},
	{"VSCODE_GIT_ASKPASS_MAIN", "/windsurf.app/", "windsurf"},
	{"VSCODE_GIT_ASKPASS_MAIN", "/.windsurf-server/", "windsurf"},
	{"VSCODE_GIT_ASKPASS_MAIN", "/antigravity.app/", "antigravity"},
}

// ides name the IDE whose TERM_PROGRAM tmux replaced: it usually runs inside
// the terminal that launched the IDE, so it wins over markers.
var ides = append(slices.Clone(vscodeForks), marker{"VSCODE_GIT_ASKPASS_MAIN", "", "vscode"})

// markers apply when TERM_PROGRAM is unset or tmux's, in order. VTE_VERSION
// follows the VTE-based terminals that set it too.
var markers = []marker{
	// cmux embeds Ghostty but sets neither TERM nor TERM_PROGRAM.
	{"GHOSTTY_RESOURCES_DIR", "/cmux.app/", "cmux"},
	{"GHOSTTY_RESOURCES_DIR", "", "ghostty"},
	{"REX_BLOCK", "", "rex"},
	{"KITTY_WINDOW_ID", "", "kitty"},
	{"WEZTERM_PANE", "", "wezterm"},
	{"ITERM_SESSION_ID", "", "iterm2"},
	// iTerm2 sets LC_TERMINAL because SSH forwards LC_* by default on macOS.
	{"LC_TERMINAL", "iterm2", "iterm2"},
	{"ALACRITTY_WINDOW_ID", "", "alacritty"},
	{"KONSOLE_VERSION", "", "konsole"},
	{"GNOME_TERMINAL_SCREEN", "", "gnome-terminal"},
	{"TILIX_ID", "", "tilix"},
	{"TERMINATOR_UUID", "", "terminator"},
	{"VTE_VERSION", "", "vte"},
	{"WT_SESSION", "", "windows-terminal"},
	{"ConEmuPID", "", "conemu"},
}

func emulator(getenv func(string) string, mux string) string {
	if mux == "" {
		if name := match(terms, getenv); name != "" {
			return name
		}
	}
	if getenv("TERMINAL_EMULATOR") == "JetBrains-JediTerm" {
		return "jetbrains"
	}
	switch program := strings.ToLower(getenv("TERM_PROGRAM")); program {
	case "":
		return match(markers, getenv)
	case "tmux":
		return cmp.Or(match(ides, getenv), match(markers, getenv))
	case "vscode":
		return cmp.Or(match(vscodeForks, getenv), "vscode")
	default:
		return cmp.Or(Program(getenv), "other")
	}
}

func match(markers []marker, getenv func(string) string) string {
	for _, m := range markers {
		if value := getenv(m.variable); value != "" && strings.Contains(strings.ToLower(value), m.contains) {
			return m.name
		}
	}
	return ""
}

// multiplexer reads the variables each multiplexer sets, and TERM, which
// outlives them over SSH. It keeps every hint graphics ever vetoed on, even
// unverified ones: a false match only costs inline images, hover, and TERM as
// a terminal name. tmux defaults TERM to screen-256color, so it is checked
// first.
//
// NOTE: over SSH, tmux with a screen-* TERM reports screen.
func multiplexer(getenv func(string) string) string {
	term, program := getenv("TERM"), strings.ToLower(getenv("TERM_PROGRAM"))
	switch {
	case getenv("TMUX") != "" || program == "tmux" || strings.HasPrefix(term, "tmux"):
		return "tmux"
	case getenv("ZELLIJ") != "" || getenv("ZELLIJ_SESSION_NAME") != "" || program == "zellij" || strings.HasPrefix(term, "zellij"):
		return "zellij"
	case getenv("STY") != "" || program == "screen" || strings.HasPrefix(term, "screen"):
		return "screen"
	}
	return ""
}
