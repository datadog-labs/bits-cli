package cards

import (
	"net/url"
	"testing"
)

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
		{"host:i-0a4f", Ref{Kind: Host, Key: "i-0a4f"}, true, "/infrastructure/hosts?sp=" + url.QueryEscape(`[{"i":"resource-catalog-main-panel","p":{"resourceType":"host","resourceId":"na","hostname":"i-0a4f"}}]`), false},
		{"host:a:b&c", Ref{Kind: Host, Key: "a:b&c"}, true, "/infrastructure/hosts?sp=" + url.QueryEscape(`[{"i":"resource-catalog-main-panel","p":{"resourceType":"host","resourceId":"na","hostname":"a:b\u0026c"}}]`), false},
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

func TestParseLink(t *testing.T) {
	for _, tc := range []struct {
		link string
		want Ref
	}{
		{"https://app.datadoghq.com/monitors/12345?from_ts=1&to_ts=2", Ref{Kind: Monitor, Key: "12345"}},
		{"/monitors/12345/", Ref{Kind: Monitor, Key: "12345"}},
		{"/incidents/42", Ref{Kind: Incident, Key: "42"}},
		{"/apm/entity/service%3Acheckout-api?env=prod", Ref{Kind: Service, Key: "checkout-api"}},
		{"/apm/entity/env:prod,service:checkout-api", Ref{Kind: Service, Key: "checkout-api"}},
		{"/apm/services/checkout-api", Ref{Kind: Service, Key: "checkout-api"}},
		{"/apm/service/checkout-api", Ref{Kind: Service, Key: "checkout-api"}},
		{"/apm/services/a%2Fb", Ref{Kind: Service, Key: "a/b"}},
		// What the service calls is not the service.
		{"/apm/entity/service:checkout-api,peer.db.name:orders", Ref{}},
		{"/apm/entity/env:prod", Ref{}},
		// Pages within an entity, and lists, open as pages.
		{"/monitors/12345/edit", Ref{}},
		{"/apm/services/checkout-api/operations/http.request", Ref{}},
		{"/monitors/manage", Ref{}},
		{"/monitors", Ref{}},
		{"/incidents/settings", Ref{}},
		{"/dashboard/abc-def", Ref{}},
		{"/monitors//12345", Ref{}},
	} {
		t.Run(tc.link, func(t *testing.T) {
			u, err := url.Parse(tc.link)
			if err != nil {
				t.Fatal(err)
			}
			got, ok := ParseLink(u)
			if got != tc.want || ok != (tc.want != Ref{}) {
				t.Fatalf("ParseLink(%q) = %+v, %v; want %+v", tc.link, got, ok, tc.want)
			}
		})
	}
}

func TestSearchRef(t *testing.T) {
	for _, tc := range []struct {
		entityType, id string
		want           Ref
	}{
		{"service", "checkout-api", Ref{Kind: Service, Key: "checkout-api"}},
		{"incident", "42", Ref{Kind: Incident, Key: "42"}},
		// Search names a team by its UUID: no handle.
		{"team", "3564eeaa-b3d9", Ref{Kind: Team, ID: "3564eeaa-b3d9"}},
		{"monitor", "latency", Ref{}},
		{"dashboard", "abc-def", Ref{}},
	} {
		got, ok := SearchRef(tc.entityType, tc.id)
		if got != tc.want || ok != (tc.want != Ref{}) {
			t.Errorf("SearchRef(%q, %q) = %+v, %v; want %+v", tc.entityType, tc.id, got, ok, tc.want)
		}
	}
}
