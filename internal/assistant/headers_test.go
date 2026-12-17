package assistant

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
)

func TestParseCustomHeaders(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
		want http.Header
	}{
		{name: "unset", raw: "", want: nil},
		{name: "whitespace", raw: "   ", want: nil},
		{name: "trailing comma", raw: "a=1,", want: http.Header{"A": {"1"}}},
		{
			name: "single pair",
			raw:  "x-route-hint=1",
			want: http.Header{"X-Route-Hint": {"1"}},
		},
		{
			name: "several pairs with padding",
			raw:  " x-route-hint = 1 , x-trace-me=abc ",
			want: http.Header{"X-Route-Hint": {"1"}, "X-Trace-Me": {"abc"}},
		},
		{
			name: "value keeps later equals signs",
			raw:  "x-token=a=b=c",
			want: http.Header{"X-Token": {"a=b=c"}},
		},
		{name: "empty value", raw: "x-empty=", want: http.Header{"X-Empty": {""}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseCustomHeaders(tc.raw)
			if err != nil {
				t.Fatalf("ParseCustomHeaders(%q) = %v", tc.raw, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("ParseCustomHeaders(%q) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}

func TestParseCustomHeadersRejects(t *testing.T) {
	for _, tc := range []struct{ name, raw string }{
		{"no separator", "just-a-name"},
		{"empty name", "=1"},
		{"name with space", "bad name=1"},
		{"name with colon", "bad:name=1"},
		{"name with newline", "bad\nname=1"},
		{"value with CRLF", "x-a=1\r\nauthorization: Bearer x"},
		{"value with newline", "x-a=1\nx"},
		{"value non-ascii", "x-a=café"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseCustomHeaders(tc.raw); err == nil {
				t.Errorf("ParseCustomHeaders(%q) = nil error, want a rejection", tc.raw)
			}
		})
	}
}

func TestParseCustomHeadersRejectsManagedHeaders(t *testing.T) {
	// Credentials and the client's own headers must not be settable, in any
	// casing, so a request can never present an identity other than the one the
	// selected authentication mode established.
	for _, raw := range []string{
		"authorization=Bearer attacker",
		"Authorization=Bearer attacker",
		"AUTHORIZATION=Bearer attacker",
		"dd-api-key=leak",
		"DD-APPLICATION-KEY=leak",
		"content-type=text/plain",
		"x-datadog-bits-surface=browser",
		"X-Datadog-Bits-Cli-Terminal=spoofed",
		// Go sends the host from the request URL, so accepting this would be a
		// silent no-op.
		"host=backend.example",
		"Host=backend.example",
	} {
		if _, err := ParseCustomHeaders(raw); err == nil {
			t.Errorf("ParseCustomHeaders(%q) = nil error, want a rejection", raw)
		}
	}
}

func TestParseRequiredResponseHeaderAcceptsManagedResponseNames(t *testing.T) {
	for _, raw := range []string{"Content-Type=text/event-stream", "X-Datadog-Bits-Surface=cli"} {
		name, value, err := ParseRequiredResponseHeader(raw)
		if err != nil || name == "" || value == "" {
			t.Fatalf("ParseRequiredResponseHeader(%q) = %q, %q, %v", raw, name, value, err)
		}
		if _, err := ParseCustomHeaders(raw); err == nil {
			t.Fatalf("ParseCustomHeaders(%q) unexpectedly accepted a managed request header", raw)
		}
	}
}

func TestParseRequiredResponseHeaderRejectsInvalidRequirements(t *testing.T) {
	for _, raw := range []string{
		"Content-Type=", "X-First=one,X-Second=two", "bad name=value",
		"X-Name=value\r\nInjected: yes",
	} {
		if _, _, err := ParseRequiredResponseHeader(raw); err == nil {
			t.Errorf("ParseRequiredResponseHeader(%q) accepted invalid requirement", raw)
		}
	}
}

func TestRequestCarriesCustomHeaders(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("x-route-hint"); got != "1" {
			t.Errorf("x-route-hint = %q, want 1", got)
		}
		if r.Header.Get("DD-API-KEY") != "api" || r.Header.Get("DD-APPLICATION-KEY") != "app" {
			t.Error("credentials were displaced by a custom header")
		}
		if got := r.Header.Get("X-Datadog-Bits-Surface"); got != "cli" {
			t.Errorf("surface = %q, want cli", got)
		}
		_, _ = fmt.Fprint(w, `{"data":{"id":"u","type":"user","attributes":{}}}`)
	})
	c.CustomHeaders = http.Header{"X-Route-Hint": {"1"}}
	_, _ = c.CurrentUser(context.Background())
}

// A value that bypassed ParseCustomHeaders still must not displace a managed
// header, since the client sets those last.
func TestManagedHeadersWinOverUnvalidatedCustomHeaders(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "" {
			t.Errorf("Authorization = %q, want it absent for api-key auth", got)
		}
		if r.Header.Get("DD-API-KEY") != "api" {
			t.Error("DD-API-KEY was displaced")
		}
		_, _ = fmt.Fprint(w, `{"data":{"id":"u","type":"user","attributes":{}}}`)
	})
	c.CustomHeaders = http.Header{
		"Authorization": {"Bearer attacker"},
		"Dd-Api-Key":    {"attacker"},
	}
	_, _ = c.CurrentUser(context.Background())
}

// The terminal headers carry only what the environment says: absent when it
// identifies nothing, even if a custom header bypassed ParseCustomHeaders, and
// absent beside a custom User-Agent, which stands for another client.
func TestRequestCarriesTerminalHeaders(t *testing.T) {
	ghosttyTmuxSSH := map[string]string{"TERM": "tmux-256color", "TERM_PROGRAM": "tmux", "TMUX": "/tmp/tmux-501/default,1,0", "GHOSTTY_RESOURCES_DIR": "/Applications/Ghostty.app/Contents/Resources/ghostty", "SSH_TTY": "/dev/pts/0"}
	for name, tc := range map[string]struct {
		env       map[string]string
		userAgent string
		want      map[string]string
	}{
		"custom user agent": {env: ghosttyTmuxSSH, userAgent: "other-client/1.0", want: map[string]string{}},
		"unidentified":      {env: map[string]string{}, want: map[string]string{}},
		"ghostty in tmux over ssh": {
			env:  ghosttyTmuxSSH,
			want: map[string]string{"X-Datadog-Bits-Cli-Terminal": "ghostty", "X-Datadog-Bits-Cli-Multiplexer": "tmux", "X-Datadog-Bits-Cli-Remote": "ssh"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			for _, kv := range os.Environ() {
				// Windows lists per-drive directories as =C:=C:\dir, with no key.
				if key, _, _ := strings.Cut(kv, "="); key != "" {
					t.Setenv(key, "")
				}
			}
			for key, value := range tc.env {
				t.Setenv(key, value)
			}
			c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				for _, header := range []string{"X-Datadog-Bits-Cli-Terminal", "X-Datadog-Bits-Cli-Multiplexer", "X-Datadog-Bits-Cli-Remote"} {
					if got := r.Header.Get(header); got != tc.want[header] {
						t.Errorf("%s = %q, want %q", header, got, tc.want[header])
					}
				}
				_, _ = fmt.Fprint(w, `{"data":{"id":"u","type":"user","attributes":{}}}`)
			})
			c.CustomHeaders = http.Header{"X-Datadog-Bits-Cli-Terminal": {"spoofed"}}
			if tc.userAgent != "" {
				c.CustomHeaders.Set("User-Agent", tc.userAgent)
			}
			if _, err := c.CurrentUser(context.Background()); err != nil {
				t.Fatalf("CurrentUser: %v", err)
			}
		})
	}
}
