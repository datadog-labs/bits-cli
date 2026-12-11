package viz

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"sync/atomic"
	"testing"
	"time"

	"github.com/datadog-labs/bits-cli/internal/assistant"
)

type fakeSnapshots struct {
	fakeAPI
	got assistant.SnapshotOptions
	err error
}

func (f *fakeSnapshots) RenderSnapshot(ctx context.Context, o assistant.SnapshotOptions) ([]byte, error) {
	f.got = o
	if f.err != nil {
		return nil, f.err
	}
	var b bytes.Buffer
	_ = png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 40, 22)))
	return b.Bytes(), nil
}

// blockingSnapshots renders until canceled.
type blockingSnapshots struct {
	fakeAPI
	started  chan struct{}
	returned atomic.Bool
}

func (b *blockingSnapshots) RenderSnapshot(ctx context.Context, _ assistant.SnapshotOptions) ([]byte, error) {
	close(b.started)
	<-ctx.Done()
	b.returned.Store(true)
	return nil, ctx.Err()
}

var timeseries = chartApp(`{"type":"timeseries"}`, 0, 0)

// Charts render over their result's window, other views have no preview, and
// errors keep the server's reason where it is the widget's fault.
func TestRemoteRender(t *testing.T) {
	api := &fakeSnapshots{}
	c := NewRemote(api)
	app := chartApp(`{"type":"timeseries","title":"CPU"}`, 1, 5)
	if r := c.Render(context.Background(), Request{App: app, Dark: true}); r.Status.Phase != Succeeded || r.Image.Interactive().Available {
		t.Fatalf("result = %+v", r)
	}
	if api.got.Start.Unix() != 1 || api.got.End.Unix() != 5 || !api.got.Dark || string(api.got.Definition) != `{"type":"timeseries","title":"CPU"}` {
		t.Fatalf("options = %+v", api.got)
	}
	if r := c.Render(context.Background(), Request{App: timeseries}); r.Status.Phase != Succeeded || api.got.End.Sub(api.got.Start) != time.Hour {
		t.Fatalf("no window: result = %+v, options = %+v", r, api.got)
	}
	legacy := legacyWidgetRequest(t, `{"type":"timeseries","time":{"type":"fixed","from":1123.0,"to":5456.0}}`)
	if r := c.Render(context.Background(), legacy); r.Status.Phase != Succeeded || api.got.Start.UnixMilli() != 1123 || api.got.End.UnixMilli() != 5456 ||
		string(api.got.Definition) != string(legacy.LegacyWidget.Definition) {
		t.Fatalf("legacy snapshot: result = %+v, options = %+v", r, api.got)
	}
	incident := assistant.AppPayload{ResourceURI: DatavizURI, Result: json.RawMessage(`{"_meta":{"datadog/show_ui":{"view_spec":{"view":{"name":"incident_detail"}}}}}`)}
	if s := c.Render(context.Background(), Request{App: incident}).Status; s.Phase != Failed || s.Retry != RetryNotUseful {
		t.Fatalf("incident view = %+v", s)
	}
	codeExecChart := assistant.AppPayload{ResourceURI: DatavizURI, Result: json.RawMessage(`{"_meta":{"datadog/inline-chart-collection":{"version":1,"id":"b1","entries":[{"id":"c1","payload":{"widget_definition":{"type":"timeseries","title":"CPU"},"from_ts":10,"to_ts":20}}]}}}`)}
	if r := c.Render(context.Background(), Request{App: codeExecChart}); r.Status.Phase != Succeeded || api.got.Start.Unix() != 10 || api.got.End.Unix() != 20 {
		t.Fatalf("single-chart execute_code: result = %+v, options = %+v", r, api.got)
	}
	codeExecMixed := assistant.AppPayload{ResourceURI: DatavizURI, Result: json.RawMessage(`{"_meta":{"datadog/code-exec-views":{"version":1,"id":"v1","entries":[{"id":"view-1","result":{"_meta":{"datadog/show_ui":{"view_spec":{"view":{"name":"monitor_list"}}}}}}]},"datadog/inline-chart-collection":{"version":1,"id":"b1","entries":[{"id":"c1","payload":{"widget_definition":{"type":"timeseries","title":"CPU"},"from_ts":10,"to_ts":20}}]}}}`)}
	if s := c.Render(context.Background(), Request{App: codeExecMixed}).Status; s.Phase != Failed || s.Retry != RetryNotUseful {
		t.Fatalf("multi-view execute_code = %+v", s)
	}
	if r := c.Render(context.Background(), Request{App: codeExecMixed, Chart: codeExecMixed.Summary().Items[1].Chart}); r.Status.Phase != Succeeded || api.got.Start.Unix() != 10 || api.got.End.Unix() != 20 {
		t.Fatalf("multi-view execute_code item chart: result = %+v, options = %+v", r, api.got)
	}
	supplied := assistant.AppPayload{ResourceURI: DatavizURI, Result: json.RawMessage(`{"structuredContent":{"data_origin":"supplied","from_ts":10,"to_ts":20,"widget_definition":{"type":"query_value"}}}`)}
	if s := c.Render(context.Background(), Request{App: supplied}).Status; s.Phase != Failed || s.Retry != RetryNotUseful {
		t.Fatalf("supplied widget_data = %+v", s)
	}
	for _, tc := range []struct {
		err   error
		phase Phase
		retry RetryAdvice
	}{
		{&assistant.APIError{StatusCode: 400, Detail: "Unknown widget type: x"}, Failed, RetryNotUseful},
		{&assistant.APIError{StatusCode: 403}, Unavailable, RetryNotUseful},
		{&assistant.APIError{StatusCode: 503}, Failed, RetryAllowed},
	} {
		api.err = tc.err
		if s := c.Render(context.Background(), Request{App: app}).Status; s.Phase != tc.phase || s.Retry != tc.retry {
			t.Errorf("%v: status = %+v", tc.err, s)
		}
	}
}

// Close cancels and joins running work, and nothing starts after it.
func TestRemoteClose(t *testing.T) {
	api := &blockingSnapshots{started: make(chan struct{})}
	c := NewRemote(api)
	done := make(chan Status, 1)
	go func() { done <- c.Render(context.Background(), Request{App: timeseries}).Status }()
	<-api.started
	_ = c.Close()
	if !api.returned.Load() {
		t.Fatal("Close returned before its render")
	}
	if s := <-done; s.Phase != Canceled {
		t.Fatalf("running render = %+v", s)
	}
	if s := c.Render(context.Background(), Request{App: timeseries}).Status; s.Phase != Canceled {
		t.Fatalf("render after Close = %+v", s)
	}
}
