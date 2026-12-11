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
	{"ignored params", "datadog-bits-cli://open?conversation=" + id + "&cwd=%2Ftmp&repo=x", nil},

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
	{"missing conversation", "datadog-bits-cli://open", errInvalidLink},
	{"empty conversation", "datadog-bits-cli://open?conversation=", errInvalidConversation},
	{"duplicate conversation", "datadog-bits-cli://open?conversation=" + id + "&conversation=" + id, errInvalidLink},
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
	{"long prompt", "datadog-bits-cli://open?conversation=" + id + "&q=" + strings.Repeat("x", 5001), errInvalidPrompt},
	{"too many lines in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a" + strings.Repeat("%0A", 500), errInvalidPrompt},
	{"long multibyte prompt", "datadog-bits-cli://open?conversation=" + id + "&q=" + strings.Repeat("%C3%A9", 5001), errInvalidPrompt},
	{"escape in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%1b%5B2J", errInvalidPrompt},
	{"nul in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%00", errInvalidPrompt},
	{"carriage return in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%0D", errInvalidPrompt},
	{"C1 control in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%C2%85", errInvalidPrompt},
	{"bidi override in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%E2%80%AE", errInvalidPrompt},
	{"invalid UTF-8 in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%FF", errInvalidPrompt},
	{"zero-width space in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=hi%E2%80%8B", errInvalidPrompt},
	{"replacement character in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%EF%BF%BDb", errInvalidPrompt},
	{"tab in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=tab%09here", errInvalidPrompt},
	{"combining grapheme joiner in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%CD%8F", errInvalidPrompt},
	{"hangul choseong filler in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%E1%85%9F", errInvalidPrompt},
	{"hangul filler in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%E3%85%A4", errInvalidPrompt},
	{"supplementary variation selector in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%F3%A0%84%80", errInvalidPrompt},
	{"variation selector in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%EF%B8%80", errInvalidPrompt},
	{"mongolian variation selector in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%E1%A0%8B", errInvalidPrompt},
	{"leading emoji selector in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=%EF%B8%8F", errInvalidPrompt},
	{"repeated emoji selector in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%EF%B8%8F%EF%B8%8F", errInvalidPrompt},
	{"emoji selector after a newline in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%0A%EF%B8%8F", errInvalidPrompt},
	{"emoji selector after a space in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a+%EF%B8%8F", errInvalidPrompt},
	{"joiner run in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%E2%80%8C%E2%80%8D", errInvalidPrompt},
	{"leading joiner in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=%E2%80%8Dx", errInvalidPrompt},
	{"joiner after a space in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a+%E2%80%8D", errInvalidPrompt},
	{"emoji selector after a joiner in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%E2%80%8D%EF%B8%8F", errInvalidPrompt},
	{"line separator in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%E2%80%A8b", errInvalidPrompt},
	{"paragraph separator in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%E2%80%A9b", errInvalidPrompt},
	{"tag character in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=hi%F3%A0%81%B2%F3%A0%81%AD", errInvalidPrompt},
	{"duplicate prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a&q=b", errInvalidPrompt},
	{"missing conversation, empty prompt", "datadog-bits-cli://open?q=", errInvalidLink},
	{"missing conversation, other params", "datadog-bits-cli://open?cwd=%2Ftmp", errInvalidLink},
	{"missing conversation, escape in prompt", "datadog-bits-cli://open?q=a%1b", errInvalidPrompt},
	{"missing conversation, duplicate prompt", "datadog-bits-cli://open?q=a&q=b", errInvalidPrompt},
	{"empty conversation with prompt", "datadog-bits-cli://open?conversation=&q=a", errInvalidConversation},
}

// promptCases are links Parse accepts, keyed by the link.
var promptCases = map[string]Link{
	"datadog-bits-cli://open?conversation=" + id + "&q=hello":                                   {Conversation: id, DraftPrompt: "hello"},
	"datadog-bits-cli://open?q=two+words&conversation=" + id:                                    {Conversation: id, DraftPrompt: "two words"},
	"datadog-bits-cli://open?conversation=" + id + "&q=1%2B1":                                   {Conversation: id, DraftPrompt: "1+1"},
	"datadog-bits-cli://open?conversation=" + id + "&q=line%0Abreak":                            {Conversation: id, DraftPrompt: "line\nbreak"},
	"datadog-bits-cli://open?conversation=" + id + "&q=":                                        {Conversation: id, DraftPrompt: ""},
	"datadog-bits-cli://open?conversation=" + id + "&q=a" + strings.Repeat("%0A", 499):          {Conversation: id, DraftPrompt: "a" + strings.Repeat("\n", 499)},
	"datadog-bits-cli://open?conversation=" + id + "&q=" + strings.Repeat("x", 5000):            {Conversation: id, DraftPrompt: strings.Repeat("x", 5000)},
	"datadog-bits-cli://open?conversation=" + id + "&q=" + strings.Repeat("%C3%A9", 5000):       {Conversation: id, DraftPrompt: strings.Repeat("é", 5000)},
	"datadog-bits-cli://open?conversation=" + id + "&q=%F0%9F%91%A9%E2%80%8D%F0%9F%92%BB":       {Conversation: id, DraftPrompt: "👩\u200d💻"},
	"datadog-bits-cli://open?conversation=" + id + "&q=%E2%9D%A4%EF%B8%8F":                      {Conversation: id, DraftPrompt: "\u2764\ufe0f"},
	"datadog-bits-cli://open?conversation=" + id + "&q=%E2%9D%A4%EF%B8%8F%E2%80%8D%F0%9F%94%A5": {Conversation: id, DraftPrompt: "\u2764\ufe0f\u200d🔥"},
	"datadog-bits-cli://open?conversation=" + id + "&q=%E0%A4%95%E0%A5%8D%E2%80%8D%E0%A4%B7":    {Conversation: id, DraftPrompt: "\u0915\u094d\u200d\u0937"},
	"datadog-bits-cli://open?conversation=" + id + "&q=a%EF%B8%8E":                              {Conversation: id, DraftPrompt: "a\ufe0e"},
	"datadog-bits-cli://open?conversation=" + id + "&q=%2Fpermissions+%E2%9C%93":                {Conversation: id, DraftPrompt: "/permissions ✓"},
	"datadog-bits-cli://open?q=hello":                                                           {DraftPrompt: "hello"},
	"datadog-bits-cli://open/?q=two+words&cwd=%2Ftmp":                                           {DraftPrompt: "two words"},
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

func TestParsePrompt(t *testing.T) {
	for raw, want := range promptCases {
		link, err := Parse(raw)
		if err != nil || link != want {
			t.Fatalf("Parse(%q) = %+v, %v; want %+v", raw, link, err, want)
		}
	}
}

func TestBuild(t *testing.T) {
	for _, tc := range []struct {
		link Link
		want string
	}{
		{Link{Conversation: id}, "datadog-bits-cli://open?conversation=" + id},
		{Link{Conversation: id, DraftPrompt: "/new & go"}, "datadog-bits-cli://open?conversation=" + id + "&q=%2Fnew+%26+go"},
		{Link{DraftPrompt: "hello"}, "datadog-bits-cli://open?q=hello"},
	} {
		if got := Build(tc.link); got != tc.want {
			t.Fatalf("Build(%+v) = %q, want %q", tc.link, got, tc.want)
		}
	}
}

func FuzzParse(f *testing.F) {
	for _, tc := range parseCases {
		f.Add(tc.raw)
	}
	for raw := range promptCases {
		f.Add(raw)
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
