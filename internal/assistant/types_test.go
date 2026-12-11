package assistant

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestContentDecodesApps(t *testing.T) {
	handle := `"` + strings.Repeat("h", 43) + `"`
	saved := `{"type":"mcp_app_saved","version":1,"tool_call_id":"c1","tool_name":"show_ui","input_digest":"d","server_identity":"s","resource_uri":"ui://apps/dataviz","resource_handle":"dataviz-mcp-ui@prototype"}`
	for _, tt := range []struct {
		name, input string
		want        AppPayload
	}{
		{
			name:  "live with relay and restoration",
			input: `{"type":"mcp_app","tool_call_id":"c1","tool_name":"show_ui","tool_input":{"data_tool_name":"get_widget"},"resource_uri":"ui://apps/dataviz","resource_handle":"dataviz-mcp-ui@prototype","relay_handle":` + handle + `,"tool_result":{"content":[]},"restoration":` + saved + `}`,
			want: AppPayload{
				ToolCallID: "c1", ToolName: "show_ui", ToolInput: json.RawMessage(`{"data_tool_name":"get_widget"}`),
				ResourceURI: "ui://apps/dataviz", Result: json.RawMessage(`{"content":[]}`),
				RelayHandle: strings.Repeat("h", 43), Restorable: true,
			},
		},
		{
			name:  "live without relay or restoration",
			input: `{"type":"mcp_app","tool_call_id":"c1","tool_name":"get_widget","tool_input":{},"resource_uri":"ui://apps/dataviz","relay_handle":null,"tool_result":{},"restoration":null}`,
			want:  AppPayload{ToolCallID: "c1", ToolName: "get_widget", ToolInput: json.RawMessage(`{}`), ResourceURI: "ui://apps/dataviz", Result: json.RawMessage(`{}`)},
		},
		{
			name:  "saved",
			input: saved,
			want:  AppPayload{ToolCallID: "c1", ToolName: "show_ui", ResourceURI: "ui://apps/dataviz", Restorable: true},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var c Content
			if err := json.Unmarshal([]byte(tt.input), &c); err != nil {
				t.Fatal(err)
			}
			if c.Kind() != KindApp || c.App == nil {
				t.Fatalf("content = %+v", c)
			}
			if !reflect.DeepEqual(*c.App, tt.want) {
				t.Fatalf("app = %+v, want %+v", *c.App, tt.want)
			}
		})
	}
}

func TestViewSummary(t *testing.T) {
	chart := func(window string) string {
		return `{"structuredContent":{"widget_definition":{"type":"timeseries","title":"CPU"}` + window + `}}`
	}
	autoEntry := func(title, window string) string {
		return `{"id":"c1","completedAt":1700000000000,"payload":{"schema_version":1,"version":"datadog_data","source_tool":"get_widget","origin_tool":"execute_code","widget_definition":{"type":"timeseries","title":` + title + `}` + window + `}}`
	}
	viewEntry := func(sourceTool, nested string) string {
		return `{"id":"view-1","origin":"explicit","source_tool":"` + sourceTool + `","result":` + nested + `}`
	}
	monitorList := `{"_meta":{"datadog/show_ui":{"view_spec":{"view":{"name":"monitor_list","version":1}}}}}`
	suppliedScalar := `{"_meta":{"datadog/show_ui_presentation":{"caption":"Error logs"}},"structuredContent":{"data_origin":"supplied","from_ts":10,"to_ts":20,"widget_definition":{"type":"query_value","requests":[{"response_format":"scalar","queries":[],"formulas":[{"formula":"query1"}]}]}}}`
	suppliedNoCaption := `{"structuredContent":{"data_origin":"supplied","from_ts":10,"to_ts":20,"widget_definition":{"type":"query_value"}}}`
	type wantItem struct {
		title      string
		chart      bool
		start, end int64
	}
	for _, tt := range []struct {
		name, result string
		title        string
		chart        bool
		start, end   int64 // Unix seconds; zero for no window
		items        []wantItem
	}{
		{name: "chart", result: chart(`,"from_ts":10,"to_ts":20`), title: "CPU", chart: true, start: 10, end: 20},
		{name: "chart without window", result: chart(``), title: "CPU", chart: true},
		{name: "chart with inverted window", result: chart(`,"from_ts":20,"to_ts":10`), title: "CPU", chart: true},
		{name: "show_ui view", result: `{"_meta":{"datadog/show_ui":{"view_spec":{"view":{"name":"incident_detail","version":1}}}}}`, title: "Incident detail"},
		{name: "show_ui view with caption", result: `{"_meta":{"datadog/show_ui":{"view_spec":{"view":{"name":"monitor_list"}}},"datadog/show_ui_presentation":{"caption":"Alerting checkout monitors"}}}`, title: "Alerting checkout monitors"},
		{name: "supplied widget_data with caption", result: suppliedScalar, title: "Error logs"},
		{name: "supplied widget_data without caption", result: suppliedNoCaption, title: "Query value"},
		{name: "chart from any source tool", result: `{"structuredContent":{"source_tool":"renamed","widget_definition":{"type":"timeseries"}}}`, chart: true},
		{name: "other payload", result: `{"structuredContent":{"incident_id":"1"}}`},
		{name: "invalid widget", result: `{"structuredContent":{"widget_definition":{}}}`},
		{name: "saved"},
		{
			name:   "code_exec single automatic chart",
			result: `{"content":[{"type":"text","text":"ok"}],"_meta":{"datadog/inline-chart-collection":{"version":1,"id":"b1","entries":[` + autoEntry(`"avg:system.cpu.user{*}"`, `,"from_ts":100,"to_ts":200`) + `]}}}`,
			title:  "avg:system.cpu.user{*}",
			chart:  true,
			start:  100,
			end:    200,
		},
		{
			name:   "code_exec multiple automatic charts",
			result: `{"_meta":{"datadog/inline-chart-collection":{"version":1,"id":"b1","entries":[` + autoEntry(`"CPU"`, `,"from_ts":10,"to_ts":20`) + `,` + autoEntry(`"Memory"`, `,"from_ts":30,"to_ts":40`) + `]}}}`,
			title:  "CPU (+1 more)",
			items: []wantItem{
				{title: "CPU", chart: true, start: 10, end: 20},
				{title: "Memory", chart: true, start: 30, end: 40},
			},
		},
		{
			name:   "code_exec untitled automatic charts",
			result: `{"_meta":{"datadog/inline-chart-collection":{"version":1,"id":"b1","entries":[` + autoEntry(`""`, ``) + `,` + autoEntry(`""`, ``) + `]}}}`,
			title:  "2 charts",
			items:  []wantItem{{chart: true}, {chart: true}},
		},
		{
			name:   "code_exec single explicit chart with details",
			result: `{"_meta":{"datadog/code-exec-views":{"version":1,"id":"v1","entries":[` + viewEntry("get_widget", chart(`,"from_ts":50,"to_ts":90`)) + `]},"datadog/code-exec-details":{"version":1,"id":"d1","code":"return 1","calls":[]}}}`,
			title:  "CPU",
			chart:  true,
			start:  50,
			end:    90,
		},
		{
			name:   "code_exec single explicit view without chart",
			result: `{"_meta":{"datadog/code-exec-views":{"version":1,"id":"v1","entries":[` + viewEntry("search_datadog_monitors", monitorList) + `]}}}`,
			title:  "Monitor list",
		},
		{
			name:   "code_exec single explicit widget_data",
			result: `{"_meta":{"datadog/code-exec-views":{"version":1,"id":"v1","entries":[` + viewEntry("", suppliedScalar) + `]}}}`,
			title:  "Error logs",
		},
		{
			name:   "code_exec mixed explicit and automatic views",
			result: `{"_meta":{"datadog/code-exec-views":{"version":1,"id":"v1","entries":[` + viewEntry("search_datadog_monitors", monitorList) + `,` + viewEntry("", suppliedScalar) + `]},"datadog/inline-chart-collection":{"version":1,"id":"b1","entries":[` + autoEntry(`"CPU"`, `,"from_ts":10,"to_ts":20`) + `]}}}`,
			title:  "Monitor list (+2 more)",
			items: []wantItem{
				{title: "Monitor list"},
				{title: "Error logs"},
				{title: "CPU", chart: true, start: 10, end: 20},
			},
		},
		{
			name:   "code_exec mixed views with outline goal",
			result: `{"_meta":{"datadog/code-exec-views":{"version":1,"id":"v1","entries":[` + viewEntry("search_datadog_monitors", monitorList) + `]},"datadog/inline-chart-collection":{"version":1,"id":"b1","entries":[` + autoEntry(`"CPU"`, `,"from_ts":10,"to_ts":20`) + `]},"datadog/code-exec-details":{"version":1,"id":"d1","code":"// Goal: Check checkout errors","calls":[],"outline":{"version":1,"goal":"Check checkout errors"}}}}`,
			title:  "Check checkout errors (2 views)",
			items: []wantItem{
				{title: "Monitor list"},
				{title: "CPU", chart: true, start: 10, end: 20},
			},
		},
		{
			name:   "code_exec details without views uses outline goal",
			result: `{"_meta":{"datadog/inline-chart-collection":{"version":1,"id":"b1","entries":[]},"datadog/code-exec-details":{"version":1,"id":"d1","code":"// Goal: Check error spike","calls":[],"outline":{"version":1,"goal":"Check error spike"}}}}`,
			title:  "Check error spike",
		},
		{
			name:   "code_exec details without views or goal",
			result: `{"_meta":{"datadog/code-exec-details":{"version":1,"id":"d1","code":"return 42","calls":[]}}}`,
			title:  "Code execution",
		},
		{
			name:   "code_exec ignores unknown versions and empty widget entries",
			result: `{"_meta":{"datadog/inline-chart-collection":{"version":2,"entries":[` + autoEntry(`"CPU"`, ``) + `]},"datadog/code-exec-views":{"version":1,"entries":[{"id":"v1","result":{"structuredContent":{"widget_definition":{}}}}]}}}`,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			app := AppPayload{Result: json.RawMessage(tt.result)}
			if tt.result == "" {
				app.Result = nil
			}
			got := app.Summary()
			if got.Title != tt.title || (got.Chart != nil) != tt.chart {
				t.Fatalf("summary = %+v, want title=%q chart=%v", got, tt.title, tt.chart)
			}
			if got.Chart != nil {
				var start, end int64
				if !got.Chart.End.IsZero() {
					start, end = got.Chart.Start.Unix(), got.Chart.End.Unix()
				}
				if start != tt.start || end != tt.end || !strings.Contains(string(got.Chart.Definition), `"type":"timeseries"`) {
					t.Fatalf("chart = %+v", got.Chart)
				}
			}
			if len(got.Items) != len(tt.items) {
				t.Fatalf("items = %+v, want %d items", got.Items, len(tt.items))
			}
			for i, want := range tt.items {
				item := got.Items[i]
				if item.Title != want.title || (item.Chart != nil) != want.chart {
					t.Fatalf("item[%d] = %+v, want %+v", i, item, want)
				}
				if item.Chart != nil {
					var start, end int64
					if !item.Chart.End.IsZero() {
						start, end = item.Chart.Start.Unix(), item.Chart.End.Unix()
					}
					if start != want.start || end != want.end {
						t.Fatalf("item[%d].Chart = %+v, want window %d..%d", i, item.Chart, want.start, want.end)
					}
				}
			}
		})
	}
}
