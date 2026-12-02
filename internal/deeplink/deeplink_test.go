package deeplink

import (
	"errors"
	"net/url"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const id = "0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0"

// root and escapedRoot are the filesystem root of the GOOS running the test,
// plain and as Build encodes it.
var root, escapedRoot = func() (string, string) {
	if runtime.GOOS == "windows" {
		return `C:\`, "C%3A%5C"
	}
	return "/", "%2F"
}()

const sep = string(filepath.Separator)

var parseCases = []struct {
	name string
	raw  string
	// want is the error Parse returns; nil means Parse accepts raw.
	want error
}{
	{"canonical", "datadog-bits-cli://open?conversation=" + id, nil},
	{"uppercase scheme and host", "DATADOG-BITS-CLI://OPEN?conversation=" + id, nil},
	{"root path", "datadog-bits-cli://open/?conversation=" + id, nil},
	{"percent-encoded id", "datadog-bits-cli://open?conversation=" + strings.ReplaceAll(id, "-", "%2D"), nil},
	{"ignored params", "datadog-bits-cli://open?q=hello&conversation=" + id + "&branch=x", nil},

	{"https", "https://open?conversation=" + id, errInvalidLink},
	{"unparsable URL", "datadog-bits-cli://op%zzen?conversation=" + id, errInvalidLink},
	{"other scheme", "datadog-bits://open?conversation=" + id, errInvalidLink},
	{"opaque", "datadog-bits-cli:open?conversation=" + id, errInvalidLink},
	{"userinfo", "datadog-bits-cli://user@open?conversation=" + id, errInvalidLink},
	{"port", "datadog-bits-cli://open:80?conversation=" + id, errInvalidLink},
	{"empty port", "datadog-bits-cli://open:?conversation=" + id, errInvalidLink},
	{"other host", "datadog-bits-cli://close?conversation=" + id, errInvalidLink},
	{"path", "datadog-bits-cli://open/x?conversation=" + id, errInvalidLink},
	{"fragment", "datadog-bits-cli://open?conversation=" + id + "#a", errInvalidLink},
	{"bare fragment", "datadog-bits-cli://open?conversation=" + id + "#", errInvalidLink},
	{"missing conversation", "datadog-bits-cli://open", errConversationCount},
	{"empty conversation", "datadog-bits-cli://open?conversation=", errInvalidConversation},
	{"duplicate cwd", "datadog-bits-cli://open?conversation=" + id + "&cwd=%2F&cwd=%2F", errInvalidCwd},
	{"duplicate conversation", "datadog-bits-cli://open?conversation=" + id + "&conversation=" + id, errConversationCount},
	{"short id", "datadog-bits-cli://open?conversation=" + id[:len(id)-1], errInvalidConversation},
	{"long id", "datadog-bits-cli://open?conversation=" + id + "0", errInvalidConversation},
	{"uppercase id", "datadog-bits-cli://open?conversation=" + strings.ToUpper(id), errInvalidConversation},
	{"padded id", "datadog-bits-cli://open?conversation=%20" + id + "%20", errInvalidConversation},
	{"semicolon separator", "datadog-bits-cli://open?conversation=" + id + ";q=x", errInvalidLink},
	{"bad escape", "datadog-bits-cli://open?conversation=" + id + "&q=%zz", errInvalidLink},
	{"escape", "datadog-bits-cli://open?conversation=" + id + "\x1b", errInvalidLink},
	{"nul", "datadog-bits-cli://open?conversation=" + id + "\x00", errInvalidLink},
	{"bidi override in ignored param", "datadog-bits-cli://open?conversation=" + id + "&q=\u202e", errInvalidLink},
	{"bidi isolate", "datadog-bits-cli://open\u2066?conversation=" + id, errInvalidLink},
	{"invalid UTF-8", "datadog-bits-cli://open?conversation=" + id + "&q=\xff", errInvalidLink},
	{"percent-encoded control", "datadog-bits-cli://open?conversation=%1b" + id, errInvalidConversation},
}

func TestParse(t *testing.T) {
	for _, tc := range parseCases {
		t.Run(tc.name, func(t *testing.T) {
			link, err := Parse(tc.raw)
			if tc.want != nil {
				if !errors.Is(err, tc.want) {
					t.Fatalf("Parse(%q) = %+v, %v; want %v", tc.raw, link, err, tc.want)
				}
				return
			}
			if err != nil || link != (Link{Conversation: id}) {
				t.Fatalf("Parse(%q) = %+v, %v; want conversation %s", tc.raw, link, err, id)
			}
		})
	}
}

var cwdCases = []struct {
	name string
	cwd  string
	// want is the parsed Cwd; empty means Parse rejects cwd with errInvalidCwd.
	want string
}{
	{"folder", root + "work", root + "work"},
	{"root", root, root},
	{"trailing separator", root + "work" + sep, root + "work"},
	{"spaces and unicode", root + "my work" + sep + "café", root + "my work" + sep + "café"},
	{"query characters", root + "a&b=c+d%2F", root + "a&b=c+d%2F"},

	{"empty", "", ""},
	{"relative", "work", ""},
	{"dot", ".", ""},
	{"drive relative", "C:work", ""},
	{"rooted without drive", `\work`, ""},
	{"parent segment", root + "work" + sep + ".." + sep + "etc", ""},
	{"trailing parent", root + "work" + sep + "..", ""},
	{"parent behind other separator", root + `work/..\etc`, ""},
	{"double separator", root + "a" + sep + sep + "b", ""},
	{"dot segment", root + "a" + sep + "." + sep + "b", ""},
	{"UNC", `\\server\share`, ""},
	{"UNC with slashes", "//server/share", ""},
	{"device", `\\?\C:\work`, ""},
	{"device with slashes", "//?/C:/work", ""},
	{"local device", `\\.\pipe\x`, ""},
	{"NT object path", `\??\C:\work`, ""},
	{"nul", root + "a\x00", ""},
	{"escape", root + "a\x1b[31m", ""},
	{"newline", root + "a\nb", ""},
	{"bidi override", root + "a\u202eb", ""},
	{"zero-width space", root + "a\u200bb", ""},
	{"byte order mark", root + "\ufeffa", ""},
	{"line separator", root + "a\u2028b", ""},
	{"paragraph separator", root + "a\u2029b", ""},
	{"too long", root + strings.Repeat("a", 4096), ""},
	{"invalid UTF-8", root + "a\xff", ""},
}

func cwdLink(cwd string) string {
	return "datadog-bits-cli://open?conversation=" + id + "&cwd=" + url.QueryEscape(cwd)
}

func TestParseCwd(t *testing.T) {
	for _, tc := range cwdCases {
		t.Run(tc.name, func(t *testing.T) {
			raw := cwdLink(tc.cwd)
			link, err := Parse(raw)
			if tc.want == "" {
				if !errors.Is(err, errInvalidCwd) {
					t.Fatalf("Parse(%q) = %+v, %v; want %v", raw, link, err, errInvalidCwd)
				}
				return
			}
			if err != nil || link != (Link{Conversation: id, Cwd: tc.want}) {
				t.Fatalf("Parse(%q) = %+v, %v; want cwd %q", raw, link, err, tc.want)
			}
		})
	}
}

var repoCases = []struct {
	name string
	raw  string
	// want is the parsed Repo; empty means Parse rejects raw with
	// errInvalidRepo.
	want string
}{
	{"slug", repoLink("acme/widgets"), "acme/widgets"},
	{"mixed case", repoLink("DataDog/Bits-CLI"), "datadog/bits-cli"},
	{"shortest", repoLink("a/b"), "a/b"},
	{"dots and underscores", repoLink("acme/my_repo.v2"), "acme/my_repo.v2"},
	{"dot github", repoLink("acme/.github"), "acme/.github"},
	{"trailing hyphen owner", repoLink("acme-/widgets"), "acme-/widgets"},
	{"longest owner", repoLink(strings.Repeat("a", 39) + "/n"), strings.Repeat("a", 39) + "/n"},
	{"longest name", repoLink("o/" + strings.Repeat("n", 100)), "o/" + strings.Repeat("n", 100)},
	{"slash unescaped", "datadog-bits-cli://open?conversation=" + id + "&repo=acme/widgets", "acme/widgets"},

	{"empty", repoLink(""), ""},
	{"no slash", repoLink("widgets"), ""},
	{"two slashes", repoLink("acme/widgets/x"), ""},
	{"empty owner", repoLink("/widgets"), ""},
	{"empty name", repoLink("acme/"), ""},
	{"double slash", repoLink("acme//widgets"), ""},
	{"leading hyphen owner", repoLink("-acme/widgets"), ""},
	{"underscore owner", repoLink("ac_me/widgets"), ""},
	{"dot owner", repoLink("ac.me/widgets"), ""},
	{"owner too long", repoLink(strings.Repeat("a", 40) + "/n"), ""},
	{"name too long", repoLink("o/" + strings.Repeat("n", 101)), ""},
	{"dot name", repoLink("acme/."), ""},
	{"parent name", repoLink("acme/.."), ""},
	{"encoded parent name", "datadog-bits-cli://open?conversation=" + id + "&repo=acme%2F%2E%2E", ""},
	{"space", repoLink("acme/wid gets"), ""},
	{"backslash", repoLink(`acme\widgets`), ""},
	{"non-ASCII", repoLink("acmé/widgets"), ""},
	{"zero-width space", repoLink("acme/wid\u200bgets"), ""},
	{"percent-encoded control", repoLink("acme/wid\x1bgets"), ""},
	{"duplicate", repoLink("acme/widgets") + "&repo=acme%2Fwidgets", ""},
	{"duplicate empty", repoLink("acme/widgets") + "&repo=", ""},
}

func repoLink(repo string) string {
	return "datadog-bits-cli://open?conversation=" + id + "&repo=" + url.QueryEscape(repo)
}

func TestParseRepo(t *testing.T) {
	for _, tc := range repoCases {
		t.Run(tc.name, func(t *testing.T) {
			link, err := Parse(tc.raw)
			if tc.want == "" {
				if !errors.Is(err, errInvalidRepo) || err.Error() != "invalid repo" {
					t.Fatalf("Parse(%q) = %+v, %v; want errInvalidRepo", tc.raw, link, err)
				}
				return
			}
			if err != nil || link != (Link{Conversation: id, Repo: tc.want}) {
				t.Fatalf("Parse(%q) = %+v, %v; want repo %q", tc.raw, link, err, tc.want)
			}
		})
	}
}

func TestBuild(t *testing.T) {
	cases := []struct {
		link Link
		want string
	}{
		{Link{Conversation: id}, "datadog-bits-cli://open?conversation=" + id},
		{Link{Conversation: id, Cwd: root + "my work"}, "datadog-bits-cli://open?conversation=" + id + "&cwd=" + escapedRoot + "my+work"},
		{Link{Conversation: id, Repo: "acme/widgets"}, "datadog-bits-cli://open?conversation=" + id + "&repo=acme%2Fwidgets"},
		{Link{Conversation: id, Cwd: root + "w", Repo: "acme/widgets"}, "datadog-bits-cli://open?conversation=" + id + "&cwd=" + escapedRoot + "w&repo=acme%2Fwidgets"},
	}
	for _, tc := range cases {
		if got := Build(tc.link); got != tc.want {
			t.Fatalf("Build(%+v) = %q, want %q", tc.link, got, tc.want)
		}
	}
}

func FuzzParse(f *testing.F) {
	for _, tc := range parseCases {
		f.Add(tc.raw)
	}
	for _, tc := range cwdCases {
		f.Add(cwdLink(tc.cwd))
	}
	for _, tc := range repoCases {
		f.Add(tc.raw)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		link, err := Parse(raw)
		if err != nil {
			return
		}
		built := Build(link)
		again, err := Parse(built)
		if err != nil || again != link {
			t.Fatalf("Parse(Build(%+v)) = %+v, %v", link, again, err)
		}
		if rebuilt := Build(again); rebuilt != built {
			t.Fatalf("Build changed from %q to %q", built, rebuilt)
		}
	})
}
