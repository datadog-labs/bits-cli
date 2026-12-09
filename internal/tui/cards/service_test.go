package cards

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/datadog-labs/bits-cli/internal/assistant"
)

func TestServiceCard(t *testing.T) {
	catalog := assistant.Service{
		Name: "checkout-api", Owner: "checkout", Type: "web", Tier: "1", Languages: []string{"go"},
		Contacts: []assistant.Contact{{Contact: "#checkout"}},
	}
	critical := assistant.ServiceHealth{
		Status: "critical",
		Signals: []assistant.HealthSignal{
			{Status: "critical", Type: "paging_monitor_alert", Count: 2},
			{Status: "warning", Type: "paging_monitor_warning", Count: 7},
			{Status: "warning", Type: "open_issue", Count: 1},
			{Status: "warning", Type: "trace_metric_errors", Count: 12},
			{Status: "warning", Type: "brand_new_signal", Count: 3},
			{Status: "warning", Type: "database_issue", Count: 2, RootCause: "query_regression"},
			{Status: "ok", Type: "paging_monitor_healthy", Count: 4},
		},
		Traffic: &assistant.ServiceTraffic{RequestsPerSecond: 1234.5, ErrorPercent: 0.004, LatencyP95: 812400 * time.Microsecond},
	}
	monitors := []assistant.MonitorCount{{Status: "OK", Count: 9}, {Status: "Warn", Count: 1}, {Status: "Alert", Count: 3}}
	for _, tc := range []struct {
		name     string
		data     ServiceData
		status   *Status
		signals  []Span
		metrics  []Metric
		context  []Span
		prompts  []Prompt
		cardName string
	}{
		{
			name:    "critical",
			data:    ServiceData{Service: catalog, Health: critical, Monitors: monitors},
			status:  &Status{"critical", Alert},
			signals: []Span{{Text: "2 alerting · 7 warning service health monitors", Tone: Alert}, {Text: "3 monitors alerting", Tone: Alert, AlertingMonitors: true}, {Text: "1 new issue", Tone: Warn}, {Text: "12% of requests erroring", Tone: Warn}, {Text: "3 brand new signal", Tone: Warn}, {Text: "2 query regressions", Tone: Warn}, {Text: "1 monitor warning", Tone: Warn}},
			metrics: []Metric{{Value: "1234", Unit: "req/s"}, {Value: "<0.01%", Unit: "errors"}, {Value: "812ms", Unit: "p95"}},
			context: []Span{{Ref: Ref{Kind: Team, Key: "checkout"}}, {Text: "web", Tone: Muted}, {Text: "tier 1", Tone: Muted}, {Text: "go", Tone: Muted}, {Text: "#checkout", Tone: Muted}},
			prompts: []Prompt{{Text: "Why is checkout-api critical?"}, {Text: "What changed in checkout-api in the last hour?"}},
		},
		{
			name:     "ok without owner",
			data:     ServiceData{Service: assistant.Service{Name: "cart", DisplayName: "Cart", Tier: "tier2"}, Health: assistant.ServiceHealth{Status: "ok"}},
			status:   &Status{"ok", OK},
			context:  []Span{{Text: "tier2", Tone: Muted}},
			prompts:  []Prompt{{Text: "What changed in cart in the last hour?"}, {Text: "Who owns cart?"}},
			cardName: "Cart",
		},
		{
			name:    "unknown to APM",
			data:    ServiceData{Service: assistant.Service{Name: "cart"}, HealthErr: assistant.ErrNotFound},
			prompts: []Prompt{{Text: "What changed in cart in the last hour?"}, {Text: "Who owns cart?"}},
		},
		{
			name:    "lookups failed",
			data:    ServiceData{Service: assistant.Service{Name: "cart"}, HealthErr: errors.New("boom"), MonitorsErr: errors.New("boom")},
			signals: []Span{{Text: "health could not load", Tone: Muted}, {Text: "monitors could not load", Tone: Muted}},
			prompts: []Prompt{{Text: "What changed in cart in the last hour?"}, {Text: "Who owns cart?"}},
		},
		{
			name:    "no status, slow traffic",
			data:    ServiceData{Service: assistant.Service{Name: "cart"}, Health: assistant.ServiceHealth{Traffic: &assistant.ServiceTraffic{RequestsPerSecond: 0.00001, LatencyP95: 250 * time.Microsecond}}},
			metrics: []Metric{{Value: "<0.01", Unit: "req/s"}, {Value: "0%", Unit: "errors"}, {Value: "250µs", Unit: "p95"}},
			prompts: []Prompt{{Text: "What changed in cart in the last hour?"}, {Text: "Who owns cart?"}},
		},
		{
			name: "a warning service health monitor",
			data: ServiceData{Service: assistant.Service{Name: "cart"}, Health: assistant.ServiceHealth{Status: "warning", Signals: []assistant.HealthSignal{
				{Status: "warning", Type: "paging_monitor_warning", Count: 1},
			}}},
			status:  &Status{"warning", Warn},
			signals: []Span{{Text: "1 warning service health monitor", Tone: Warn}},
			prompts: []Prompt{{Text: "Why is cart warning?"}, {Text: "What changed in cart in the last hour?"}, {Text: "Who owns cart?"}},
		},
		{
			name:    "unknown status",
			data:    ServiceData{Service: assistant.Service{Name: "cart"}, Health: assistant.ServiceHealth{Status: "no_data"}},
			status:  &Status{"no_data", Muted},
			prompts: []Prompt{{Text: "What changed in cart in the last hour?"}, {Text: "Who owns cart?"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := tc.data.Card()
			if c.Ref != (Ref{Kind: Service, Key: tc.data.Service.Name}) || c.Page != c.Ref.Page() || c.Name != tc.cardName {
				t.Errorf("identity = %+v, %q, %q", c.Ref, c.Page, c.Name)
			}
			if (c.Status == nil) != (tc.status == nil) || c.Status != nil && *c.Status != *tc.status {
				t.Errorf("status = %+v, want %+v", c.Status, tc.status)
			}
			if !slices.Equal(c.Signals, tc.signals) {
				t.Errorf("signals = %+v\nwant %+v", c.Signals, tc.signals)
			}
			if !slices.Equal(c.Metrics, tc.metrics) {
				t.Errorf("metrics = %+v, want %+v", c.Metrics, tc.metrics)
			}
			if !slices.Equal(c.Context, tc.context) {
				t.Errorf("context = %+v, want %+v", c.Context, tc.context)
			}
			if !slices.Equal(c.Prompts, tc.prompts) {
				t.Errorf("prompts = %+v, want %+v", c.Prompts, tc.prompts)
			}
		})
	}
}
