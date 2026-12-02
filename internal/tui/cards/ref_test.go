package cards

import "testing"

func TestParseTag(t *testing.T) {
	for _, tc := range []struct {
		tag  string
		want Ref
		ok   bool
		page string
		card bool
	}{
		{"service:checkout-api", Ref{Kind: Service, Key: "checkout-api"}, true, "/apm/entity/service:checkout-api", true},
		{"service:a/b", Ref{Kind: Service, Key: "a/b"}, true, "/apm/entity/service:a%2Fb", true},
		{"team:payments", Ref{Kind: Team, Key: "payments"}, true, "", true},
		{"host:i-0a4f", Ref{Kind: Host, Key: "i-0a4f"}, true, "/infrastructure?host=i-0a4f", false},
		{"host:a:b&c", Ref{Kind: Host, Key: "a:b&c"}, true, "/infrastructure?host=a%3Ab%26c", false},
		{"monitor:12345", Ref{Kind: Monitor, Key: "12345"}, true, "/monitors/12345", true},
		{"incident:42", Ref{Kind: Incident, Key: "42"}, true, "/incidents/42", true},
		{"monitor:latency", Ref{}, false, "", false}, // a monitor is keyed by its number
		{"incident:-1", Ref{}, false, "", false},
		{"monitor:007", Ref{}, false, "", false}, // monitor:7 is the one tag of that monitor
		{"monitor:0", Ref{}, false, "", false},
		{"env:prod", Ref{}, false, "", false}, // no entity: no card
		{"service:", Ref{}, false, "", false},
		{"service: x", Ref{}, false, "", false},
		{"service:a b", Ref{}, false, "", false},
		{"checkout-api", Ref{}, false, "", false},
	} {
		t.Run(tc.tag, func(t *testing.T) {
			got, ok := ParseTag(tc.tag)
			if got != tc.want || ok != tc.ok {
				t.Fatalf("ParseTag(%q) = %+v, %v; want %+v, %v", tc.tag, got, ok, tc.want, tc.ok)
			}
			if got.HasCard() != tc.card {
				t.Errorf("HasCard() = %v, want %v", got.HasCard(), tc.card)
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
