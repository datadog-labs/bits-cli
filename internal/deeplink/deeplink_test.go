package deeplink

import (
	"strings"
	"testing"
)

const id = "0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0"

var parseCases = []struct {
	name string
	raw  string
	// want is a substring of the error; empty means Parse accepts raw.
	want string
}{
	{"canonical", "datadog-bits-cli://open?conversation=" + id, ""},
	{"uppercase scheme and host", "DATADOG-BITS-CLI://OPEN?conversation=" + id, ""},
	{"root path", "datadog-bits-cli://open/?conversation=" + id, ""},
	{"percent-encoded id", "datadog-bits-cli://open?conversation=" + strings.ReplaceAll(id, "-", "%2D"), ""},
	{"ignored params", "datadog-bits-cli://open?q=hello&conversation=" + id + "&cwd=%2Ftmp&repo=x", ""},

	{"https", "https://open?conversation=" + id, "scheme"},
	{"other scheme", "datadog-bits://open?conversation=" + id, "scheme"},
	{"opaque", "datadog-bits-cli:open?conversation=" + id, "must start with"},
	{"userinfo", "datadog-bits-cli://user@open?conversation=" + id, "user information"},
	{"port", "datadog-bits-cli://open:80?conversation=" + id, "host"},
	{"empty port", "datadog-bits-cli://open:?conversation=" + id, "host"},
	{"other host", "datadog-bits-cli://close?conversation=" + id, "host"},
	{"path", "datadog-bits-cli://open/x?conversation=" + id, "path"},
	{"fragment", "datadog-bits-cli://open?conversation=" + id + "#a", "fragment"},
	{"bare fragment", "datadog-bits-cli://open?conversation=" + id + "#", "fragment"},
	{"missing conversation", "datadog-bits-cli://open", "exactly one"},
	{"empty conversation", "datadog-bits-cli://open?conversation=", "invalid conversation id"},
	{"duplicate conversation", "datadog-bits-cli://open?conversation=" + id + "&conversation=" + id, "exactly one"},
	{"uppercase id", "datadog-bits-cli://open?conversation=" + strings.ToUpper(id), "invalid conversation id"},
	{"padded id", "datadog-bits-cli://open?conversation=%20" + id + "%20", "invalid conversation id"},
	{"semicolon separator", "datadog-bits-cli://open?conversation=" + id + ";q=x", "query is malformed"},
	{"bad escape", "datadog-bits-cli://open?conversation=" + id + "&q=%zz", "query is malformed"},
	{"escape", "datadog-bits-cli://open?conversation=" + id + "\x1b", "control characters"},
	{"nul", "datadog-bits-cli://open?conversation=" + id + "\x00", "control characters"},
	{"bidi override in ignored param", "datadog-bits-cli://open?conversation=" + id + "&q=\u202e", "control characters"},
	{"bidi isolate", "datadog-bits-cli://open\u2066?conversation=" + id, "control characters"},
	{"invalid UTF-8", "datadog-bits-cli://open?conversation=" + id + "&q=\xff", "UTF-8"},
	{"percent-encoded control", "datadog-bits-cli://open?conversation=%1b" + id, "invalid conversation id"},
}

func TestParse(t *testing.T) {
	for _, tc := range parseCases {
		t.Run(tc.name, func(t *testing.T) {
			link, err := Parse(tc.raw)
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("Parse(%q) = %+v, %v; want error containing %q", tc.raw, link, err, tc.want)
				}
				return
			}
			if err != nil || link != (Link{Conversation: id}) {
				t.Fatalf("Parse(%q) = %+v, %v; want conversation %s", tc.raw, link, err, id)
			}
		})
	}
}

func TestBuild(t *testing.T) {
	if got, want := Build(Link{Conversation: id}), "datadog-bits-cli://open?conversation="+id; got != want {
		t.Fatalf("Build = %q, want %q", got, want)
	}
}

func FuzzParse(f *testing.F) {
	for _, tc := range parseCases {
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
