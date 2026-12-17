package terminal

import (
	"strings"
	"testing"
)

func TestDetect(t *testing.T) {
	for name, tc := range map[string]struct {
		env  map[string]string
		want Env
	}{
		"nothing":          {env: map[string]string{}, want: Env{}},
		"generic xterm":    {env: map[string]string{"TERM": "xterm-256color"}, want: Env{}},
		"rex":              {env: map[string]string{"TERM": "xterm-256color", "TERM_PROGRAM": "rex"}, want: Env{Terminal: "rex"}},
		"terminal.app":     {env: map[string]string{"TERM_PROGRAM": "Apple_Terminal"}, want: Env{Terminal: "apple-terminal"}},
		"iterm2":           {env: map[string]string{"TERM_PROGRAM": "iTerm.app", "ITERM_SESSION_ID": "w0t0p0:ABC"}, want: Env{Terminal: "iterm2"}},
		"warp":             {env: map[string]string{"TERM_PROGRAM": "WarpTerminal"}, want: Env{Terminal: "warp"}},
		"ghostty":          {env: map[string]string{"TERM": "xterm-ghostty", "TERM_PROGRAM": "ghostty"}, want: Env{Terminal: "ghostty"}},
		"kitty":            {env: map[string]string{"TERM": "xterm-kitty", "KITTY_WINDOW_ID": "1"}, want: Env{Terminal: "kitty"}},
		"alacritty":        {env: map[string]string{"TERM": "alacritty", "ALACRITTY_WINDOW_ID": "1"}, want: Env{Terminal: "alacritty"}},
		"gnome terminal":   {env: map[string]string{"TERM": "xterm-256color", "GNOME_TERMINAL_SCREEN": "/org/gnome/Terminal/screen/1", "VTE_VERSION": "7600"}, want: Env{Terminal: "gnome-terminal"}},
		"other vte":        {env: map[string]string{"TERM": "xterm-256color", "VTE_VERSION": "7600"}, want: Env{Terminal: "vte"}},
		"konsole":          {env: map[string]string{"TERM": "xterm-256color", "KONSOLE_VERSION": "240802"}, want: Env{Terminal: "konsole"}},
		"windows terminal": {env: map[string]string{"WT_SESSION": "4c4b6e2a-0000-0000-0000-000000000000"}, want: Env{Terminal: "windows-terminal"}},
		"cmux":             {env: map[string]string{"TERM": "xterm-256color", "GHOSTTY_RESOURCES_DIR": "/Applications/cmux.app/Contents/Resources/ghostty"}, want: Env{Terminal: "cmux"}},
		"ghostty marker":   {env: map[string]string{"TERM": "xterm-256color", "GHOSTTY_RESOURCES_DIR": "/Applications/Ghostty.app/Contents/Resources/ghostty"}, want: Env{Terminal: "ghostty"}},

		"vscode":   {env: map[string]string{"TERM_PROGRAM": "vscode", "VSCODE_GIT_ASKPASS_MAIN": "/Applications/Visual Studio Code.app/Contents/Resources/app/extensions/git/dist/askpass-main.js"}, want: Env{Terminal: "vscode"}},
		"cursor":   {env: map[string]string{"TERM_PROGRAM": "vscode", "CURSOR_TRACE_ID": "abc"}, want: Env{Terminal: "cursor"}},
		"windsurf": {env: map[string]string{"TERM_PROGRAM": "vscode", "VSCODE_GIT_ASKPASS_MAIN": "/Applications/Windsurf.app/Contents/Resources/app/extensions/git/dist/askpass-main.js"}, want: Env{Terminal: "windsurf"}},
		// TERM_PROGRAM wins over markers inherited from the launching terminal.
		"vscode launched from ghostty":     {env: map[string]string{"TERM_PROGRAM": "vscode", "GHOSTTY_RESOURCES_DIR": "/Applications/Ghostty.app/Contents/Resources/ghostty"}, want: Env{Terminal: "vscode"}},
		"jetbrains with inherited program": {env: map[string]string{"TERMINAL_EMULATOR": "JetBrains-JediTerm", "TERM_PROGRAM": "iTerm.app"}, want: Env{Terminal: "jetbrains"}},
		// Observed: kitty keeps the TERM_PROGRAM of the terminal that launched it.
		"kitty launched from rex": {env: map[string]string{"TERM": "xterm-kitty", "TERM_PROGRAM": "rex", "KITTY_WINDOW_ID": "1"}, want: Env{Terminal: "kitty"}},
		// Observed: screen keeps an inherited TERM_PROGRAM.
		"screen inheriting iterm2":         {env: map[string]string{"TERM": "screen", "TERM_PROGRAM": "iTerm.app", "STY": "123.ttys000.host"}, want: Env{Terminal: "iterm2", Multiplexer: "screen"}},
		"kitty launched from iterm2":       {env: map[string]string{"TERM": "xterm-kitty", "TERM_PROGRAM": "iTerm.app", "KITTY_WINDOW_ID": "1"}, want: Env{Terminal: "kitty"}},
		"vscode for a user named windsurf": {env: map[string]string{"TERM_PROGRAM": "vscode", "VSCODE_GIT_ASKPASS_MAIN": "/home/windsurf/.vscode-server/bin/abc/extensions/git/dist/askpass-main.js"}, want: Env{Terminal: "vscode"}},
		"cursor remote server":             {env: map[string]string{"TERM_PROGRAM": "vscode", "VSCODE_GIT_ASKPASS_MAIN": "/home/dev/.cursor-server/bin/abc/extensions/git/dist/askpass-main.js"}, want: Env{Terminal: "cursor"}},
		// VS Code always sets TERM_PROGRAM, so without one it is not innermost.
		"cmux launched from vscode": {env: map[string]string{
			"GHOSTTY_RESOURCES_DIR":   "/Applications/cmux.app/Contents/Resources/ghostty",
			"VSCODE_GIT_ASKPASS_MAIN": "/Applications/Visual Studio Code.app/Contents/Resources/app/extensions/git/dist/askpass-main.js",
		}, want: Env{Terminal: "cmux"}},
		"kitty launched from jetbrains": {env: map[string]string{"TERM": "xterm-kitty", "TERMINAL_EMULATOR": "JetBrains-JediTerm"}, want: Env{Terminal: "kitty"}},
		"unlisted program":              {env: map[string]string{"TERM_PROGRAM": "SomeNewTerm"}, want: Env{Terminal: "other"}},

		// tmux replaces TERM_PROGRAM and TERM, leaving the outer markers.
		"ghostty in tmux": {env: map[string]string{
			"TERM": "tmux-256color", "TERM_PROGRAM": "tmux", "TMUX": "/private/tmp/tmux-501/default,123,0",
			"GHOSTTY_RESOURCES_DIR": "/Applications/Ghostty.app/Contents/Resources/ghostty",
		}, want: Env{Terminal: "ghostty", Multiplexer: "tmux"}},
		"rex in tmux": {env: map[string]string{
			"TERM": "tmux-256color", "TERM_PROGRAM": "tmux", "TMUX": "/private/tmp/tmux-501/default,123,0",
			"REX_BLOCK": "block:01a28337-bd2f-76f1-867d-127a608ea264",
		}, want: Env{Terminal: "rex", Multiplexer: "tmux"}},
		// The IDE terminal runs inside the terminal that launched the IDE.
		"cursor in tmux": {env: map[string]string{
			"TERM": "tmux-256color", "TERM_PROGRAM": "tmux", "TMUX": "/tmp/tmux-501/default,1,0",
			"CURSOR_TRACE_ID": "abc", "GHOSTTY_RESOURCES_DIR": "/Applications/Ghostty.app/Contents/Resources/ghostty",
		}, want: Env{Terminal: "cursor", Multiplexer: "tmux"}},
		"vscode in tmux": {env: map[string]string{
			"TERM": "tmux-256color", "TERM_PROGRAM": "tmux", "TMUX": "/tmp/tmux-501/default,1,0",
			"VSCODE_GIT_ASKPASS_MAIN": "/Applications/Visual Studio Code.app/Contents/Resources/app/extensions/git/dist/askpass-main.js",
		}, want: Env{Terminal: "vscode", Multiplexer: "tmux"}},
		"iterm2 in tmux with kitty terminfo": {env: map[string]string{
			"TERM": "xterm-kitty", "TERM_PROGRAM": "tmux", "TMUX": "/tmp/tmux-501/default,1,0", "ITERM_SESSION_ID": "w0t0p0:ABC",
		}, want: Env{Terminal: "iterm2", Multiplexer: "tmux"}},
		// tmux before 3.2 keeps the outer TERM_PROGRAM.
		"iterm2 in old tmux with kitty terminfo": {env: map[string]string{
			"TERM": "xterm-kitty", "TERM_PROGRAM": "iTerm.app", "TMUX": "/tmp/tmux-501/default,1,0", "ITERM_SESSION_ID": "w0t0p0:ABC",
		}, want: Env{Terminal: "iterm2", Multiplexer: "tmux"}},
		"iterm2 in screen with kitty terminfo": {env: map[string]string{
			"TERM": "xterm-kitty", "TERM_PROGRAM": "iTerm.app", "STY": "123.ttys000.host",
		}, want: Env{Terminal: "iterm2", Multiplexer: "screen"}},
		"tmux with screen term": {env: map[string]string{"TERM": "screen-256color", "TMUX": "/tmp/tmux-1000/default,1,0"}, want: Env{Multiplexer: "tmux"}},
		"kitty in screen":       {env: map[string]string{"TERM": "screen", "STY": "1234.pts-0.host", "KITTY_WINDOW_ID": "1"}, want: Env{Terminal: "kitty", Multiplexer: "screen"}},
		"zellij":                {env: map[string]string{"TERM": "xterm-256color", "ZELLIJ": "0", "KITTY_WINDOW_ID": "1"}, want: Env{Terminal: "kitty", Multiplexer: "zellij"}},
		// The zellij desktop app sets TERM_PROGRAM and a KITTY_WINDOW_ID of its own.
		"zellij app":             {env: map[string]string{"TERM": "xterm-256color", "TERM_PROGRAM": "zellij", "KITTY_WINDOW_ID": "1"}, want: Env{Terminal: "zellij", Multiplexer: "zellij"}},
		"zellij by session name": {env: map[string]string{"ZELLIJ_SESSION_NAME": "work"}, want: Env{Multiplexer: "zellij"}},

		// SSH forwards TERM and, from macOS, LC_*, but not TERM_PROGRAM.
		"ghostty over ssh": {env: map[string]string{"TERM": "xterm-ghostty", "SSH_CONNECTION": "10.0.0.1 52000 10.0.0.2 22"}, want: Env{Terminal: "ghostty", SSH: true}},
		"rex over ssh":     {env: map[string]string{"TERM": "xterm-rex", "SSH_CONNECTION": "10.0.0.1 52000 10.0.0.2 22"}, want: Env{Terminal: "rex", SSH: true}},
		"iterm2 over ssh":  {env: map[string]string{"TERM": "xterm-256color", "LC_TERMINAL": "iTerm2", "SSH_TTY": "/dev/pts/0"}, want: Env{Terminal: "iterm2", SSH: true}},
		"ssh client only":  {env: map[string]string{"SSH_CLIENT": "10.0.0.1 52000 22"}, want: Env{SSH: true}},
		// A forwarded agent socket is set on local shells too.
		"local agent socket": {env: map[string]string{"SSH_AUTH_SOCK": "/private/tmp/agent.sock"}, want: Env{}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := Detect(func(key string) string { return tc.env[key] }); got != tc.want {
				t.Fatalf("Detect() = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// Every variable holds personal data here: none of it may surface.
func TestDetectNeverEchoesEnvironment(t *testing.T) {
	const secret = "/Users/alice/secret alice@host.example"
	got := Detect(func(string) string { return secret })
	for _, field := range []string{got.Terminal, got.Multiplexer} {
		if strings.Contains(field, "alice") {
			t.Fatalf("Detect() = %+v leaks the environment", got)
		}
	}
}
