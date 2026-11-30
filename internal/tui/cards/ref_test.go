package cards

import "testing"

func TestParseTag(t *testing.T) {
	for _, tc := range []struct {
		tag  string
		want Ref
		ok   bool
		page string
	}{
		{"service:checkout-api", Ref{Service, "checkout-api"}, true, "/apm/entity/service:checkout-api"},
		{"service:a/b", Ref{Service, "a/b"}, true, "/apm/entity/service:a%2Fb"},
		{"team:payments", Ref{Team, "payments"}, true, ""},
		{"host:i-0a4f", Ref{Host, "i-0a4f"}, true, "/infrastructure?host=i-0a4f"},
		{"host:a:b&c", Ref{Host, "a:b&c"}, true, "/infrastructure?host=a%3Ab%26c"},
		{"env:prod", Ref{}, false, ""},
		{"service:", Ref{}, false, ""},
		{"service: x", Ref{}, false, ""},
		{"service:a b", Ref{}, false, ""},
		{"checkout-api", Ref{}, false, ""},
	} {
		t.Run(tc.tag, func(t *testing.T) {
			got, ok := ParseTag(tc.tag)
			if got != tc.want || ok != tc.ok {
				t.Fatalf("ParseTag(%q) = %+v, %v; want %+v, %v", tc.tag, got, ok, tc.want, tc.ok)
			}
			if !ok {
				return
			}
			if got.Tag() != tc.tag {
				t.Errorf("Tag() = %q, want %q", got.Tag(), tc.tag)
			}
			if got.Page() != tc.page {
				t.Errorf("Page() = %q, want %q", got.Page(), tc.page)
			}
		})
	}
}
