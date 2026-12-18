package viz

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"testing"

	"github.com/datadog-labs/bits-cli/internal/assistant"
)

func imageBytes() []byte {
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 2, 3))); err != nil {
		panic(err)
	}
	return b.Bytes()
}

// chartApp is a relayed get_widget result for definition, over Unix seconds
// from..to.
func chartApp(definition string, from, to int64) assistant.AppPayload {
	result := fmt.Sprintf(`{"structuredContent":{"source_tool":"get_widget","widget_definition":%s,"from_ts":%d,"to_ts":%d}}`, definition, from, to)
	return assistant.AppPayload{ResourceURI: DatavizURI, Result: json.RawMessage(result), RelayHandle: "h"}
}

func TestSnapshotOwnsItsBytes(t *testing.T) {
	data := imageBytes()
	snapshot, err := NewSnapshot(data, true)
	if err != nil {
		t.Fatal(err)
	}
	data[0] = 0
	encoded := snapshot.PNG()
	if &encoded[0] != &snapshot.PNG()[0] {
		t.Fatal("PNG copied the encoded image")
	}
	if snapshot.PNG()[0] != 137 {
		t.Fatal("snapshot bytes were mutated")
	}
	if snapshot.Width() != 2 || snapshot.Height() != 3 || !snapshot.Local() {
		t.Fatal("snapshot size or origin changed")
	}
	if lw, lh := snapshot.LayoutSize(); lw != 2 || lh != 3 {
		t.Fatalf("default LayoutSize = %dx%d, want 2x3", lw, lh)
	}
	capped := snapshot.WithLayoutSize(2080, 900)
	if capped.Width() != 2 || capped.Height() != 3 {
		t.Fatalf("capped encoded size = %dx%d, want 2x3", capped.Width(), capped.Height())
	}
	if lw, lh := capped.LayoutSize(); lw != 2080 || lh != 900 {
		t.Fatalf("capped LayoutSize = %dx%d, want 2080x900", lw, lh)
	}
	if lw, lh := snapshot.LayoutSize(); lw != 2 || lh != 3 {
		t.Fatalf("WithLayoutSize mutated original: %dx%d", lw, lh)
	}
	if lw, lh := capped.WithLayoutSize(0, 0).LayoutSize(); lw != 2 || lh != 3 {
		t.Fatalf("reset LayoutSize = %dx%d, want 2x3", lw, lh)
	}
	if _, err := NewSnapshot([]byte("invalid"), false); err == nil {
		t.Fatal("accepted invalid PNG")
	}
}

// Each mode works on the views it can draw, so a caller reserves space only
// for those.
func TestModeShows(t *testing.T) {
	chart := chartApp(`{"type":"timeseries"}`, 0, 0)
	relayless := chart
	relayless.RelayHandle = ""
	incident := assistant.AppPayload{ResourceURI: DatavizURI, Result: json.RawMessage(`{"_meta":{"datadog/show_ui":{"view_spec":{"view":{"name":"incident_detail"}}}}}`), RelayHandle: "h"}
	relaylessIncident := incident
	relaylessIncident.RelayHandle = ""
	savedIncident := relaylessIncident
	savedIncident.Restorable = true
	saved := assistant.AppPayload{ResourceURI: DatavizURI, Restorable: true}
	other := chart
	other.ResourceURI = "ui://apps/other"
	legacy := func(definition string) Request {
		var content assistant.Content
		if err := json.Unmarshal([]byte(`{"type":"widget_def","widget_def":`+definition+`}`), &content); err != nil {
			t.Fatal(err)
		}
		return Request{LegacyWidget: content.Widget}
	}
	app := func(app assistant.AppPayload) Request {
		return Request{App: app, ConversationID: "conv", MessageID: "msg"}
	}
	for name, tc := range map[string]struct {
		request            Request
		browser, snapshots bool
	}{
		"legacy chart":                   {legacy(`{"type":"timeseries"}`), true, true},
		"legacy tile":                    {legacy(`{"title":"Notes"}`), false, false},
		"another app":                    {app(other), false, false},
		"relayed chart":                  {app(chart), true, true},
		"relayed view":                   {app(incident), true, false},
		"saved app":                      {app(saved), true, true},
		"saved view with its result":     {app(savedIncident), true, false},
		"relayless chart":                {app(relayless), true, true},
		"relayless view":                 {app(relaylessIncident), false, false},
		"saved app without its identity": {Request{App: saved}, false, false},
	} {
		got := []bool{Browser.Shows(tc.request), Snapshots.Shows(tc.request), Links.Shows(tc.request)}
		if want := []bool{tc.browser, tc.snapshots, false}; fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s: Browser, Snapshots, Links show = %v, want %v", name, got, want)
		}
	}
}

func TestRequestSummary(t *testing.T) {
	var content assistant.Content
	if err := json.Unmarshal([]byte(`{"type":"widget_def","widget_def":{"type":"timeseries","title":"Legacy"}}`), &content); err != nil {
		t.Fatal(err)
	}
	app := chartApp(`{"type":"toplist","title":"App"}`, 1, 2)
	if s := (Request{App: app, LegacyWidget: content.Widget}).Summary(); s.Title != "Legacy" || s.Chart == nil || string(s.Chart.Definition) != `{"type":"timeseries","title":"Legacy"}` {
		t.Fatalf("legacy summary = %+v", s)
	}
	if s := (Request{App: app}).Summary(); s.Title != "App" || s.Chart == nil || s.Chart.End.Unix() != 2 {
		t.Fatalf("app summary = %+v", s)
	}
}
