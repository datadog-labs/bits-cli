package deeplink

import (
	"errors"
	"strings"
	"testing"
)

const id = "0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0"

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
	{"ignored params", "datadog-bits-cli://open?q=hello&conversation=" + id + "&cwd=%2Ftmp&repo=x", nil},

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
