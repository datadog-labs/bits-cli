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
	{"ignored params", "datadog-bits-cli://open?q=hello&conversation=" + id + "&cwd=%2Ftmp&repo=x", Link{Conversation: id}, nil},
	{"with org_uuid and site", "datadog-bits-cli://open?conversation=" + id + "&org_uuid=" + orgUUID + "&site=US3.datadoghq.com", Link{Conversation: id, OrgUUID: orgUUID, Site: "us3.datadoghq.com"}, nil},
	{"with https site", "datadog-bits-cli://open?conversation=" + id + "&site=https%3A%2F%2Fapp.datadoghq.eu", Link{Conversation: id, Site: "app.datadoghq.eu"}, nil},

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
	{"missing conversation", "datadog-bits-cli://open", Link{}, errConversationCount},
	{"empty conversation", "datadog-bits-cli://open?conversation=", Link{}, errInvalidConversation},
	{"duplicate conversation", "datadog-bits-cli://open?conversation=" + id + "&conversation=" + id, Link{}, errConversationCount},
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
	{"semicolon separator", "datadog-bits-cli://open?conversation=" + id + ";q=x", Link{}, errInvalidLink},
	{"bad escape", "datadog-bits-cli://open?conversation=" + id + "&q=%zz", Link{}, errInvalidLink},
	{"escape", "datadog-bits-cli://open?conversation=" + id + "\x1b", Link{}, errInvalidLink},
	{"nul", "datadog-bits-cli://open?conversation=" + id + "\x00", Link{}, errInvalidLink},
	{"bidi override in ignored param", "datadog-bits-cli://open?conversation=" + id + "&q=\u202e", Link{}, errInvalidLink},
	{"bidi isolate", "datadog-bits-cli://open\u2066?conversation=" + id, Link{}, errInvalidLink},
	{"invalid UTF-8", "datadog-bits-cli://open?conversation=" + id + "&q=\xff", Link{}, errInvalidLink},
	{"percent-encoded control", "datadog-bits-cli://open?conversation=%1b" + id, Link{}, errInvalidConversation},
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
	if got, want := Build(Link{Conversation: id}), "datadog-bits-cli://open?conversation="+id; got != want {
		t.Fatalf("Build = %q, want %q", got, want)
	}
	full := Link{Conversation: id, OrgUUID: orgUUID, Site: "us3.datadoghq.com"}
	if got, want := Build(full), "datadog-bits-cli://open?conversation="+id+"&org_uuid="+orgUUID+"&site=us3.datadoghq.com"; got != want {
		t.Fatalf("Build(full) = %q, want %q", got, want)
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
