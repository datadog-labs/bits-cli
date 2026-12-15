package deeplink

import (
	"errors"
	"strings"
	"testing"
)

const (
	id      = "0b1c2d3e-4f50-6172-8394-a5b6c7d8e9f0"
	orgUUID = "11111111-2222-3333-4444-55555555aaaa"
)

var parseCases = []struct {
	name     string
	raw      string
	wantLink Link
	// want is the error Parse returns; nil means Parse accepts raw.
	want error
}{
	{"canonical", "datadog-bits-cli://open?conversation=" + id, Link{Conversation: id}, nil},
	{"uppercase scheme and host", "DATADOG-BITS-CLI://OPEN?conversation=" + id, Link{Conversation: id}, nil},
	{"root path", "datadog-bits-cli://open/?conversation=" + id, Link{Conversation: id}, nil},
	{"percent-encoded id", "datadog-bits-cli://open?conversation=" + strings.ReplaceAll(id, "-", "%2D"), Link{Conversation: id}, nil},
	{"ignored params", "datadog-bits-cli://open?conversation=" + id + "&cwd=%2Ftmp&repo=x", Link{Conversation: id}, nil},
	{"with org_uuid and site", "datadog-bits-cli://open?conversation=" + id + "&org_uuid=" + orgUUID + "&site=US3.datadoghq.com", Link{Conversation: id, OrgUUID: orgUUID, Site: "us3.datadoghq.com"}, nil},
	{"with https site", "datadog-bits-cli://open?conversation=" + id + "&site=https%3A%2F%2Fapp.datadoghq.eu", Link{Conversation: id, Site: "app.datadoghq.eu"}, nil},
	{"prompt", "datadog-bits-cli://open?conversation=" + id + "&q=hello", Link{Conversation: id, DraftPrompt: "hello"}, nil},
	{"prompt before conversation", "datadog-bits-cli://open?q=two+words&conversation=" + id, Link{Conversation: id, DraftPrompt: "two words"}, nil},
	{"plus in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=1%2B1", Link{Conversation: id, DraftPrompt: "1+1"}, nil},
	{"newline in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=line%0Abreak", Link{Conversation: id, DraftPrompt: "line\nbreak"}, nil},
	{"empty prompt", "datadog-bits-cli://open?conversation=" + id + "&q=", Link{Conversation: id, DraftPrompt: ""}, nil},
	{"most lines in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a" + strings.Repeat("%0A", 499), Link{Conversation: id, DraftPrompt: "a" + strings.Repeat("\n", 499)}, nil},
	{"longest prompt", "datadog-bits-cli://open?conversation=" + id + "&q=" + strings.Repeat("x", 5000), Link{Conversation: id, DraftPrompt: strings.Repeat("x", 5000)}, nil},
	{"longest multibyte prompt", "datadog-bits-cli://open?conversation=" + id + "&q=" + strings.Repeat("%C3%A9", 5000), Link{Conversation: id, DraftPrompt: strings.Repeat("é", 5000)}, nil},
	{"emoji joiner in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=%F0%9F%91%A9%E2%80%8D%F0%9F%92%BB", Link{Conversation: id, DraftPrompt: "👩\u200d💻"}, nil},
	{"emoji selector in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=%E2%9D%A4%EF%B8%8F", Link{Conversation: id, DraftPrompt: "\u2764\ufe0f"}, nil},
	{"emoji selector then joiner in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=%E2%9D%A4%EF%B8%8F%E2%80%8D%F0%9F%94%A5", Link{Conversation: id, DraftPrompt: "\u2764\ufe0f\u200d🔥"}, nil},
	{"joiner after a virama in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=%E0%A4%95%E0%A5%8D%E2%80%8D%E0%A4%B7", Link{Conversation: id, DraftPrompt: "\u0915\u094d\u200d\u0937"}, nil},
	{"text selector in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%EF%B8%8E", Link{Conversation: id, DraftPrompt: "a\ufe0e"}, nil},
	{"command text in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=%2Fpermissions+%E2%9C%93", Link{Conversation: id, DraftPrompt: "/permissions ✓"}, nil},
	{"prompt without conversation", "datadog-bits-cli://open?q=hello", Link{DraftPrompt: "hello"}, nil},
	{"prompt without conversation, root path", "datadog-bits-cli://open/?q=two+words&cwd=%2Ftmp", Link{DraftPrompt: "two words"}, nil},
	{"prompt with org_uuid and site", "datadog-bits-cli://open?q=hello&org_uuid=" + orgUUID + "&site=datadoghq.eu", Link{OrgUUID: orgUUID, Site: "datadoghq.eu", DraftPrompt: "hello"}, nil},

	{"https", "https://open?conversation=" + id, Link{}, errInvalidLink},
	{"unparsable URL", "datadog-bits-cli://op%zzen?conversation=" + id, Link{}, errInvalidLink},
	{"other scheme", "datadog-bits://open?conversation=" + id, Link{}, errInvalidLink},
	{"opaque", "datadog-bits-cli:open?conversation=" + id, Link{}, errInvalidLink},
	{"userinfo", "datadog-bits-cli://user@open?conversation=" + id, Link{}, errInvalidLink},
	{"port", "datadog-bits-cli://open:80?conversation=" + id, Link{}, errInvalidLink},
	{"empty port", "datadog-bits-cli://open:?conversation=" + id, Link{}, errInvalidLink},
	{"other host", "datadog-bits-cli://close?conversation=" + id, Link{}, errInvalidLink},
	{"path", "datadog-bits-cli://open/x?conversation=" + id, Link{}, errInvalidLink},
	{"fragment", "datadog-bits-cli://open?conversation=" + id + "#a", Link{}, errInvalidLink},
	{"bare fragment", "datadog-bits-cli://open?conversation=" + id + "#", Link{}, errInvalidLink},
	{"missing conversation", "datadog-bits-cli://open", Link{}, errInvalidLink},
	{"empty conversation", "datadog-bits-cli://open?conversation=", Link{}, errInvalidConversation},
	{"duplicate conversation", "datadog-bits-cli://open?conversation=" + id + "&conversation=" + id, Link{}, errInvalidLink},
	{"short id", "datadog-bits-cli://open?conversation=" + id[:len(id)-1], Link{}, errInvalidConversation},
	{"long id", "datadog-bits-cli://open?conversation=" + id + "0", Link{}, errInvalidConversation},
	{"uppercase id", "datadog-bits-cli://open?conversation=" + strings.ToUpper(id), Link{}, errInvalidConversation},
	{"padded id", "datadog-bits-cli://open?conversation=%20" + id + "%20", Link{}, errInvalidConversation},
	{"duplicate org_uuid", "datadog-bits-cli://open?conversation=" + id + "&org_uuid=" + orgUUID + "&org_uuid=" + orgUUID, Link{}, errOrgUUIDCount},
	{"invalid org_uuid", "datadog-bits-cli://open?conversation=" + id + "&org_uuid=not-a-uuid", Link{}, errInvalidOrgUUID},
	{"uppercase org_uuid", "datadog-bits-cli://open?conversation=" + id + "&org_uuid=" + strings.ToUpper(orgUUID), Link{}, errInvalidOrgUUID},
	{"duplicate site", "datadog-bits-cli://open?conversation=" + id + "&site=datadoghq.com&site=datadoghq.eu", Link{}, errSiteCount},
	{"empty site", "datadog-bits-cli://open?conversation=" + id + "&site=", Link{}, errInvalidSite},
	{"non-datadog site", "datadog-bits-cli://open?conversation=" + id + "&site=evil.example", Link{}, errInvalidSite},
	{"site with shell metacharacters", "datadog-bits-cli://open?conversation=" + id + "&site=$(whoami).datadoghq.com", Link{}, errInvalidSite},
	{"site with path", "datadog-bits-cli://open?conversation=" + id + "&site=datadoghq.com%2Ffoo", Link{}, errInvalidSite},
	{"invalid org_uuid without conversation", "datadog-bits-cli://open?q=hello&org_uuid=not-a-uuid", Link{}, errInvalidOrgUUID},
	{"semicolon separator", "datadog-bits-cli://open?conversation=" + id + ";q=x", Link{}, errInvalidLink},
	{"bad escape", "datadog-bits-cli://open?conversation=" + id + "&q=%zz", Link{}, errInvalidLink},
	{"escape", "datadog-bits-cli://open?conversation=" + id + "\x1b", Link{}, errInvalidLink},
	{"nul", "datadog-bits-cli://open?conversation=" + id + "\x00", Link{}, errInvalidLink},
	{"bidi override in ignored param", "datadog-bits-cli://open?conversation=" + id + "&q=\u202e", Link{}, errInvalidLink},
	{"bidi isolate", "datadog-bits-cli://open\u2066?conversation=" + id, Link{}, errInvalidLink},
	{"invalid UTF-8", "datadog-bits-cli://open?conversation=" + id + "&q=\xff", Link{}, errInvalidLink},
	{"percent-encoded control", "datadog-bits-cli://open?conversation=%1b" + id, Link{}, errInvalidConversation},
	{"long prompt", "datadog-bits-cli://open?conversation=" + id + "&q=" + strings.Repeat("x", 5001), Link{}, errInvalidPrompt},
	{"long multibyte prompt", "datadog-bits-cli://open?conversation=" + id + "&q=" + strings.Repeat("%C3%A9", 5001), Link{}, errInvalidPrompt},
	{"escape in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%1b%5B2J", Link{}, errInvalidPrompt},
	{"nul in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%00", Link{}, errInvalidPrompt},
	{"carriage return in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%0D", Link{}, errInvalidPrompt},
	{"C1 control in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%C2%85", Link{}, errInvalidPrompt},
	{"bidi override in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%E2%80%AE", Link{}, errInvalidPrompt},
	{"bidi isolate in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%E2%81%A6b", Link{}, errInvalidPrompt},
	{"left-to-right mark in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%E2%80%8Eb", Link{}, errInvalidPrompt},
	{"arabic letter mark in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%D8%9Cb", Link{}, errInvalidPrompt},
	{"invalid UTF-8 in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%FF", Link{}, errInvalidPrompt},
	{"zero-width space in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=hi%E2%80%8B", Link{}, errInvalidPrompt},
	{"replacement character in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%EF%BF%BDb", Link{}, errInvalidPrompt},
	{"tab in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=tab%09here", Link{}, errInvalidPrompt},
	{"combining grapheme joiner in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%CD%8F", Link{}, errInvalidPrompt},
	{"hangul choseong filler in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%E1%85%9F", Link{}, errInvalidPrompt},
	{"hangul filler in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%E3%85%A4", Link{}, errInvalidPrompt},
	{"supplementary variation selector in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%F3%A0%84%80", Link{}, errInvalidPrompt},
	{"variation selector in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%EF%B8%80", Link{}, errInvalidPrompt},
	{"mongolian variation selector in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%E1%A0%8B", Link{}, errInvalidPrompt},
	{"leading emoji selector in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=%EF%B8%8F", Link{}, errInvalidPrompt},
	{"repeated emoji selector in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%EF%B8%8F%EF%B8%8F", Link{}, errInvalidPrompt},
	{"too many lines in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a" + strings.Repeat("%0A", 500), Link{}, errInvalidPrompt},
	{"emoji selector after a newline in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%0A%EF%B8%8F", Link{}, errInvalidPrompt},
	{"emoji selector after a space in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a+%EF%B8%8F", Link{}, errInvalidPrompt},
	{"joiner run in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%E2%80%8C%E2%80%8D", Link{}, errInvalidPrompt},
	{"leading joiner in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=%E2%80%8Dx", Link{}, errInvalidPrompt},
	{"joiner after a space in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a+%E2%80%8D", Link{}, errInvalidPrompt},
	{"emoji selector after a joiner in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%E2%80%8D%EF%B8%8F", Link{}, errInvalidPrompt},
	{"line separator in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%E2%80%A8b", Link{}, errInvalidPrompt},
	{"paragraph separator in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%E2%80%A9b", Link{}, errInvalidPrompt},
	{"no-break space in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%C2%A0b", Link{}, errInvalidPrompt},
	{"figure space in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%E2%80%87b", Link{}, errInvalidPrompt},
	{"ideographic space in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%E3%80%80b", Link{}, errInvalidPrompt},
	{"braille blank in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a%E2%A0%80b", Link{}, errInvalidPrompt},
	{"tag character in prompt", "datadog-bits-cli://open?conversation=" + id + "&q=hi%F3%A0%81%B2%F3%A0%81%AD", Link{}, errInvalidPrompt},
	{"duplicate prompt", "datadog-bits-cli://open?conversation=" + id + "&q=a&q=b", Link{}, errInvalidPrompt},
	{"missing conversation, empty prompt", "datadog-bits-cli://open?q=", Link{}, errInvalidLink},
	{"missing conversation, other params", "datadog-bits-cli://open?cwd=%2Ftmp", Link{}, errInvalidLink},
	{"missing conversation, escape in prompt", "datadog-bits-cli://open?q=a%1b", Link{}, errInvalidPrompt},
	{"missing conversation, duplicate prompt", "datadog-bits-cli://open?q=a&q=b", Link{}, errInvalidPrompt},
	{"missing conversation, duplicate prompt after an empty one", "datadog-bits-cli://open?q=&q=x", Link{}, errInvalidPrompt},
	{"empty conversation with prompt", "datadog-bits-cli://open?conversation=&q=a", Link{}, errInvalidConversation},
}

func TestParse(t *testing.T) {
	t.Setenv("BITS_STAGING_SITE", "")
	t.Setenv("BITS_STAGING_DOMAIN", "")
	t.Setenv("BITS_STAGING_CLIENT_ID", "")
	for _, tc := range parseCases {
		t.Run(tc.name, func(t *testing.T) {
			link, err := Parse(tc.raw)
			if tc.want != nil {
				if !errors.Is(err, tc.want) {
					t.Fatalf("Parse(%q) = %+v, %v; want %v", tc.raw, link, err, tc.want)
				}
				return
			}
			if err != nil || link != tc.wantLink {
				t.Fatalf("Parse(%q) = %+v, %v; want %+v", tc.raw, link, err, tc.wantLink)
			}
		})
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
		{Link{Conversation: id, OrgUUID: orgUUID, Site: "us3.datadoghq.com"}, "datadog-bits-cli://open?conversation=" + id + "&org_uuid=" + orgUUID + "&site=us3.datadoghq.com"},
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
