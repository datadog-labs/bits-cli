package viz

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/datadog-labs/bits-cli/internal/assistant"
)

// A chart renders over its window, or the last hour without one, in the
// terminal's theme.
func TestRenderSnapshot(t *testing.T) {
	var got assistant.SnapshotOptions
	api := &fakeAssistant{snapshot: func(o assistant.SnapshotOptions) ([]byte, error) {
		got = o
		return imageBytes(), nil
	}}
	windowed := assistant.Chart{Definition: json.RawMessage(`{"type":"timeseries"}`), Start: time.Unix(1, 0), End: time.Unix(5, 0)}
	if _, err := renderSnapshot(context.Background(), api, windowed, true); err != nil {
		t.Fatal(err)
	}
	if !got.Start.Equal(windowed.Start) || !got.End.Equal(windowed.End) || !got.Dark || string(got.Definition) != `{"type":"timeseries"}` || got.Width != 820 || got.Height != 450 {
		t.Fatalf("options = %+v", got)
	}
	before := time.Now()
	if _, err := renderSnapshot(context.Background(), api, assistant.Chart{Definition: windowed.Definition}, false); err != nil {
		t.Fatal(err)
	}
	if got.End.Before(before) || got.End.Sub(got.Start) != time.Hour || got.Dark {
		t.Fatalf("options without a window = %+v", got)
	}
}
