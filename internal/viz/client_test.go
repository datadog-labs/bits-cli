package viz

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/auth"
	"github.com/datadog-labs/bits-cli/internal/datadogmcp"
	"github.com/datadog-labs/bits-cli/internal/version"
)

const testFrameURL = "https://api.datadoghq.com/api/unstable/dataviz-mcp-ui"

// newTestClient runs a client whose Connect is connect, and whose views open
// tabs. Retry delays are zeroed so inline retries run without waiting.
func newTestClient(t *testing.T, mode Mode, connect func(context.Context) (Backend, error), tabs *fakeTabs) *Client {
	t.Helper()
	prevConnect, prevBrowser := connectRetryDelay, browserRetryDelay
	connectRetryDelay, browserRetryDelay = 0, 0
	t.Cleanup(func() {
		connectRetryDelay, browserRetryDelay = prevConnect, prevBrowser
	})
	c := start(Config{Mode: mode, Connect: connect}, func(browserConfig) browserTabs { return tabs })
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Error(err)
		}
	})
	return c
}

// connectTo connects to b, counting the calls in n.
func connectTo(b Backend, n *atomic.Int32) func(context.Context) (Backend, error) {
	return func(context.Context) (Backend, error) {
		n.Add(1)
		return b, nil
	}
}

// await reads events until id reaches phase.
func await(t *testing.T, c *Client, id ViewID, phase Phase) Event {
	t.Helper()
	guard := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-c.Events():
			if !ok {
				t.Fatal("events closed")
			}
			if ev.View == id && ev.State.Phase == phase {
				return ev
			}
		case <-guard:
			t.Fatalf("view %d never reached phase %d", id, phase)
		}
	}
}

// settle reads events until each of ids is past Loading, and returns the
// event that got it there.
func settle(t *testing.T, c *Client, ids ...ViewID) map[ViewID]Event {
	t.Helper()
	got := make(map[ViewID]Event)
	for len(got) < len(ids) {
		if ev := receive(t, c.Events()); ev.State.Phase != Loading && slices.Contains(ids, ev.View) {
			got[ev.View] = ev
		}
	}
	return got
}

// sized captures a PNG n pixels wide, so a test can tell frames apart.
func sized(n int) []byte {
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, n, 1))); err != nil {
		panic(err)
	}
	return b.Bytes()
}

// blocking captures once release closes or the task ends, after announcing
// each tab on started.
func blocking(started chan<- *fakeTab, release <-chan struct{}) func(context.Context, *fakeTab) ([]byte, error) {
	return func(ctx context.Context, f *fakeTab) ([]byte, error) {
		started <- f
		select {
		case <-release:
			return imageBytes(), nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
	}
	t.Fatal("nothing received")
	var zero T
	return zero
}

func savedRequest() Request {
	return Request{App: assistant.AppPayload{ResourceURI: DatavizURI, Restorable: true}, ConversationID: "conv", MessageID: "msg"}
}

// A view loads through Loading to a still drawn in its theme.
func TestShowLoadsAStill(t *testing.T) {
	var connects atomic.Int32
	tabs := &fakeTabs{}
	c := newTestClient(t, Browser, connectTo(Backend{API: &fakeAssistant{}, FrameURL: testFrameURL}, &connects), tabs)
	theme := Theme{Dark: true, Background: "#22252f"}
	c.Show(1, Request{App: chartApp(`{"type":"timeseries","title":"CPU"}`, 1, 2), Theme: theme})
	if ev := await(t, c, 1, Loading); ev.Mode != Browser || ev.State.Summary.Title != "CPU" {
		t.Fatalf("loading = %+v", ev)
	}
	ev := await(t, c, 1, Still)
	if ev.Frame == nil || ev.Frame.Width() != 2 || ev.Mode != Browser || ev.State.Summary.Chart == nil {
		t.Fatalf("still = %+v", ev)
	}
	opened := tabs.tabs()
	if len(opened) != 1 || opened[0].theme != theme || connects.Load() != 1 {
		t.Fatalf("tabs = %d, theme = %+v, connects = %d", len(opened), opened[0].theme, connects.Load())
	}
}

// Drop cancels a load in flight and closes its tab, and nothing about the
// view follows.
func TestDropCancelsAndSilences(t *testing.T) {
	started := make(chan *fakeTab, 1)
	tabs := &fakeTabs{}
	tabs.capture = func(ctx context.Context, f *fakeTab) ([]byte, error) {
		if f.presented.RelayHandle != "block" {
			return imageBytes(), nil
		}
		return blocking(started, nil)(ctx, f)
	}
	var connects atomic.Int32
	c := newTestClient(t, Browser, connectTo(Backend{API: &fakeAssistant{}, FrameURL: testFrameURL}, &connects), tabs)
	blocked := chartApp(`{"type":"timeseries"}`, 1, 2)
	blocked.RelayHandle = "block"
	c.Show(1, Request{App: blocked})
	tab := receive(t, started)
	c.Drop(1)
	tab.waitClosed(t)
	c.Show(2, Request{App: chartApp(`{"type":"timeseries"}`, 1, 2)})
	guard := time.After(5 * time.Second)
	for {
		select {
		case ev := <-c.Events():
			if ev.View == 1 {
				t.Fatalf("event after Drop: %+v", ev)
			}
			if ev.State.Phase == Still {
				return
			}
		case <-guard:
			t.Fatal("view 2 never loaded")
		}
	}
}

// A reader that falls behind gets each view's latest state and frame, not
// every one.
func TestEventsCoalesceFramesPerView(t *testing.T) {
	var captures atomic.Int32
	captured := make(chan struct{}, 1)
	tabs := &fakeTabs{capture: func(context.Context, *fakeTab) ([]byte, error) {
		n := captures.Add(1)
		captured <- struct{}{}
		return sized(int(n)), nil
	}}
	var connects atomic.Int32
	c := newTestClient(t, Browser, connectTo(Backend{API: &fakeAssistant{}, FrameURL: testFrameURL}, &connects), tabs)
	c.Show(1, Request{App: chartApp(`{"type":"timeseries"}`, 1, 2)})
	receive(t, captured)
	// Each theme after a capture loads exactly once more, whether or not
	// the client saw the capture end.
	const frames = 100
	for i := range frames - 1 {
		c.SetTheme(1, Theme{Dark: i%2 == 0})
		receive(t, captured)
	}
	for n := 1; ; n++ {
		ev := receive(t, c.Events())
		if ev.State.Phase == Still && ev.Frame != nil && ev.Frame.Width() == frames {
			if n > 2 {
				t.Fatalf("%d events for %d frames", n, frames)
			}
			return
		}
	}
}

// Pointer returns at once, whatever the tab and the reader do: the client
// bounds the input it keeps.
func TestPointerNeverBlocks(t *testing.T) {
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	tabs := liveTabs()
	tabs.dispatch = func(Input) error {
		<-gate
		return nil
	}
	c := liveClient(t, tabs)
	t.Cleanup(release)
	c.Pointer(1, Input{Kind: Move})
	show(t, c, receive(t, tabs.streams), opaque(4))
	receive(t, tabs.inputs) // held at the gate
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 10000 {
			c.Pointer(1, Input{Kind: InputKind(i % 3), X: float64(i%10) / 10, Button: ButtonLeft})
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Pointer blocked")
	}
}

// A ninth browser view closes the tab of the still shown least recently.
func TestTabsEvictLeastRecentlyUsedStill(t *testing.T) {
	tabs := &fakeTabs{}
	var connects atomic.Int32
	c := newTestClient(t, Browser, connectTo(Backend{API: &fakeAssistant{}, FrameURL: testFrameURL}, &connects), tabs)
	for id := ViewID(1); id <= maxTabs+1; id++ {
		c.Show(id, Request{App: chartApp(`{"type":"timeseries"}`, 1, 2)})
		await(t, c, id, Still)
	}
	opened := tabs.tabs()
	opened[0].waitClosed(t)
	for i, tab := range opened[1:] {
		if tab.closes.Load() != 0 {
			t.Fatalf("tab %d closed", i+2)
		}
	}
}

// Browser loads wait for one of their slots, and a snapshot passes them.
func TestLoadsQueueBeyondSlots(t *testing.T) {
	started := make(chan *fakeTab, maxBrowserLoads+1)
	release := make(chan struct{})
	tabs := &fakeTabs{capture: blocking(started, release)}
	var connects atomic.Int32
	c := newTestClient(t, Browser, connectTo(Backend{API: &fakeAssistant{}, FrameURL: testFrameURL}, &connects), tabs)
	for id := ViewID(1); id <= maxBrowserLoads+1; id++ {
		c.Show(id, Request{App: chartApp(`{"type":"timeseries"}`, 1, 2)})
	}
	relayless := chartApp(`{"type":"timeseries"}`, 1, 2)
	relayless.RelayHandle = ""
	c.Show(10, Request{App: relayless})
	for range maxBrowserLoads {
		receive(t, started)
	}
	await(t, c, 10, Still)
	if n := len(tabs.tabs()); n != maxBrowserLoads {
		t.Fatalf("%d tabs opened beyond the slots", n)
	}
	close(release)
	await(t, c, maxBrowserLoads+1, Still)
}

// A failed Connect retries once inline, succeeding on the second try or
// failing every waiting view after two attempts.
func TestConnectOnceAndRetryAfterFailure(t *testing.T) {
	t.Run("recovers", func(t *testing.T) {
		var connects atomic.Int32
		release := make(chan struct{})
		connect := func(context.Context) (Backend, error) {
			if connects.Add(1) == 1 {
				<-release
				return Backend{}, errors.New("no login")
			}
			return Backend{API: &fakeAssistant{}, FrameURL: testFrameURL}, nil
		}
		c := newTestClient(t, Browser, connect, &fakeTabs{})
		c.Show(1, Request{App: chartApp(`{"type":"timeseries"}`, 1, 2)})
		c.Show(2, Request{App: chartApp(`{"type":"toplist"}`, 1, 2)})
		await(t, c, 1, Loading)
		await(t, c, 2, Loading)
		close(release)
		got := settle(t, c, 1, 2)
		for _, id := range []ViewID{1, 2} {
			if got[id].State.Phase != Still {
				t.Fatalf("view %d = %+v", id, got[id])
			}
		}
		if connects.Load() != 2 {
			t.Fatalf("connects = %d, want 2", connects.Load())
		}
	})

	t.Run("fails after two tries", func(t *testing.T) {
		var connects atomic.Int32
		connect := func(context.Context) (Backend, error) {
			connects.Add(1)
			return Backend{}, errors.New("no login")
		}
		c := newTestClient(t, Browser, connect, &fakeTabs{})
		c.Show(1, Request{App: chartApp(`{"type":"timeseries"}`, 1, 2)})
		if ev := await(t, c, 1, Failed); ev.State.Reason != "Visualization access could not be initialized." {
			t.Fatalf("failed = %+v", ev)
		}
		if connects.Load() != 2 {
			t.Fatalf("connects = %d, want 2", connects.Load())
		}
	})

	t.Run("timeout skips retry", func(t *testing.T) {
		var connects atomic.Int32
		connect := func(context.Context) (Backend, error) {
			connects.Add(1)
			return Backend{}, context.DeadlineExceeded
		}
		c := newTestClient(t, Browser, connect, &fakeTabs{})
		c.Show(1, Request{App: chartApp(`{"type":"timeseries"}`, 1, 2)})
		if ev := await(t, c, 1, Failed); ev.State.Reason != "Visualization access could not be initialized." {
			t.Fatalf("failed = %+v", ev)
		}
		if connects.Load() != 1 {
			t.Fatalf("connects = %d, want 1", connects.Load())
		}
	})
}

// Views the browser cannot host render as Datadog snapshots, without a tab.
func TestSnapshotRoute(t *testing.T) {
	relayless := chartApp(`{"type":"timeseries"}`, 1, 2)
	relayless.RelayHandle = ""
	var content assistant.Content
	if err := json.Unmarshal([]byte(`{"type":"widget_def","widget_def":{"type":"timeseries"}}`), &content); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		mode     Mode
		frameURL string
		request  Request
		want     Mode
	}{
		"no local frame":                  {Browser, "", Request{App: chartApp(`{"type":"timeseries"}`, 1, 2)}, Snapshots},
		"relayless chart":                 {Browser, testFrameURL, Request{App: relayless}, Browser},
		"legacy chart without direct MCP": {Browser, testFrameURL, Request{LegacyWidget: content.Widget}, Browser},
		"snapshots mode":                  {Snapshots, testFrameURL, Request{App: chartApp(`{"type":"timeseries"}`, 1, 2)}, Snapshots},
		"saved app in snapshots mode":     {Snapshots, testFrameURL, savedRequest(), Snapshots},
	} {
		t.Run(name, func(t *testing.T) {
			var snapshots atomic.Int32
			api := &fakeAssistant{
				restore: func(string, string) (assistant.AppPayload, error) {
					return chartApp(`{"type":"timeseries"}`, 1, 2), nil
				},
				snapshot: func(assistant.SnapshotOptions) ([]byte, error) {
					snapshots.Add(1)
					return imageBytes(), nil
				},
			}
			tabs := &fakeTabs{}
			var connects atomic.Int32
			c := newTestClient(t, tc.mode, connectTo(Backend{API: api, FrameURL: tc.frameURL}, &connects), tabs)
			c.Show(1, tc.request)
			if ev := await(t, c, 1, Still); ev.Mode != tc.want || ev.Frame == nil || snapshots.Load() != 1 || len(tabs.tabs()) != 0 {
				t.Fatalf("still = %+v, snapshots = %d, tabs = %d", ev, snapshots.Load(), len(tabs.tabs()))
			}
		})
	}
}

// A browser that cannot run moves every view to snapshots: charts render
// there, waiting loads too, and other views fail.
func TestBrowserUnavailableSwitchesToSnapshots(t *testing.T) {
	var snapshots atomic.Int32
	api := &fakeAssistant{snapshot: func(assistant.SnapshotOptions) ([]byte, error) {
		snapshots.Add(1)
		return imageBytes(), nil
	}}
	tabs := &fakeTabs{err: &startError{err: os.ErrNotExist}}
	var connects atomic.Int32
	c := newTestClient(t, Browser, connectTo(Backend{API: api, FrameURL: testFrameURL}, &connects), tabs)
	incident := assistant.AppPayload{ResourceURI: DatavizURI, Result: json.RawMessage(`{}`), RelayHandle: "h"}
	c.Show(1, Request{App: incident})
	for id := ViewID(2); id <= maxBrowserLoads+2; id++ {
		c.Show(id, Request{App: chartApp(`{"type":"timeseries"}`, 1, 2)})
	}
	got := settle(t, c, 1, 2, 3, 4)
	if ev := got[1]; ev.State.Phase != Failed || ev.Mode != Snapshots || ev.State.Reason != cannotShow {
		t.Fatalf("view without a chart = %+v", ev)
	}
	for id := ViewID(2); id <= maxBrowserLoads+2; id++ {
		if ev := got[id]; ev.State.Phase != Still || ev.Mode != Snapshots {
			t.Fatalf("view %d = %+v", id, ev)
		}
	}
	if snapshots.Load() != maxBrowserLoads+1 {
		t.Fatalf("snapshots = %d", snapshots.Load())
	}
}

// A chart the browser fails to draw falls back to a single Datadog snapshot
// (never auto-retried), and the mode stays. Fast transient browser errors
// retry once inline before falling back; timeouts and permanent errors fall
// back immediately.
func TestTransientFailureFallsBackPerView(t *testing.T) {
	broken := &outcomeError{outcome: failed, reason: "Broken chart."}
	for name, tc := range map[string]struct {
		browser, snapshot error
		phase             Phase
		reason            string
		wantTabs          int
	}{
		"snapshot stands in":         {browser: context.DeadlineExceeded, phase: Still, wantTabs: 1},
		"snapshot of a broken chart": {browser: broken, phase: Still, wantTabs: 1},
		"transient browser retries":  {browser: errors.New("boom"), phase: Still, wantTabs: 2},
		"both fail for good":         {browser: broken, snapshot: &assistant.APIError{StatusCode: 400, Detail: "Unknown widget."}, phase: Failed, reason: "Broken chart.", wantTabs: 1},
		"browser may pass":           {browser: context.DeadlineExceeded, snapshot: &assistant.APIError{StatusCode: 400, Detail: "Unknown widget."}, phase: Failed, reason: "Visualization timed out.", wantTabs: 1},
		"snapshot may pass":          {browser: broken, snapshot: &assistant.APIError{StatusCode: 503}, phase: Failed, reason: "Visualization could not be loaded.", wantTabs: 1},
		"snapshots refused":          {browser: context.DeadlineExceeded, snapshot: &assistant.APIError{StatusCode: 403}, phase: Failed, reason: "Visualization timed out.", wantTabs: 1},
	} {
		t.Run(name, func(t *testing.T) {
			var snapshots atomic.Int32
			api := &fakeAssistant{snapshot: func(assistant.SnapshotOptions) ([]byte, error) {
				snapshots.Add(1)
				if tc.snapshot != nil {
					return nil, tc.snapshot
				}
				return imageBytes(), nil
			}}
			tabs := &fakeTabs{capture: func(context.Context, *fakeTab) ([]byte, error) { return nil, tc.browser }}
			var connects atomic.Int32
			c := newTestClient(t, Browser, connectTo(Backend{API: api, FrameURL: testFrameURL}, &connects), tabs)
			c.Show(1, Request{App: chartApp(`{"type":"timeseries"}`, 1, 2)})
			ev := await(t, c, 1, tc.phase)
			if ev.State.Reason != tc.reason || ev.Mode != Browser || (ev.Frame != nil) != (tc.phase == Still) {
				t.Fatalf("event = %+v", ev)
			}
			if snapshots.Load() != 1 {
				t.Fatalf("snapshots = %d, want 1 (POST /api/v2/snapshot must not auto-retry)", snapshots.Load())
			}
			opened := tabs.tabs()
			if len(opened) != tc.wantTabs {
				t.Fatalf("tabs opened = %d, want %d", len(opened), tc.wantTabs)
			}
			opened[0].waitClosed(t)
			if tc.phase == Still {
				// Theme changes stay on the snapshot fallback without retrying the failed browser route.
				c.SetTheme(1, Theme{Dark: true})
				await(t, c, 1, Still)
				if got := len(tabs.tabs()); got != tc.wantTabs {
					t.Fatalf("tabs after snapshot fallback theme switch = %d, want %d", got, tc.wantTabs)
				}
			}
		})
	}
}

// Datadog refusing snapshots turns a snapshots client to links; a browser
// client keeps its mode, and only that view fails.
func TestSnapshotsDenied(t *testing.T) {
	relayless := chartApp(`{"type":"timeseries"}`, 1, 2)
	relayless.RelayHandle = ""
	for name, tc := range map[string]struct {
		mode Mode
		want Mode
	}{
		"snapshots": {Snapshots, Links},
		"browser":   {Browser, Browser},
	} {
		t.Run(name, func(t *testing.T) {
			api := &fakeAssistant{snapshot: func(assistant.SnapshotOptions) ([]byte, error) {
				return nil, &assistant.APIError{StatusCode: 403}
			}}
			var connects atomic.Int32
			c := newTestClient(t, tc.mode, connectTo(Backend{API: api, FrameURL: testFrameURL}, &connects), &fakeTabs{})
			c.Show(1, Request{App: relayless})
			if ev := await(t, c, 1, Failed); ev.Mode != tc.want || ev.State.Reason != cannotShow {
				t.Fatalf("event = %+v", ev)
			}
		})
	}
}

// A saved app restores once: its payload serves every later load.
func TestRestoredAppIsReused(t *testing.T) {
	var restores atomic.Int32
	api := &fakeAssistant{restore: func(string, string) (assistant.AppPayload, error) {
		restores.Add(1)
		return chartApp(`{"type":"timeseries","title":"Restored"}`, 1, 2), nil
	}}
	api.snapshot = func(assistant.SnapshotOptions) ([]byte, error) { return nil, &assistant.APIError{StatusCode: 503} }
	// The redraw in place fails, then the load that replaces it.
	var captures atomic.Int32
	tabs := &fakeTabs{capture: func(context.Context, *fakeTab) ([]byte, error) {
		if n := captures.Add(1); n == 2 || n == 3 {
			return nil, &outcomeError{outcome: retryable, reason: "Try again."}
		}
		return imageBytes(), nil
	}}
	var connects atomic.Int32
	c := newTestClient(t, Browser, connectTo(Backend{API: api, FrameURL: testFrameURL}, &connects), tabs)
	c.Show(1, savedRequest())
	if ev := await(t, c, 1, Still); ev.State.Summary.Title != "Restored" {
		t.Fatalf("still = %+v", ev)
	}
	c.SetTheme(1, Theme{Dark: true})
	await(t, c, 1, Still)
	if restores.Load() != 1 || captures.Load() != 4 {
		t.Fatalf("restores = %d, captures = %d", restores.Load(), captures.Load())
	}
}

// A relay that expires while loading restores a saved app once inline;
// another app's chart stands in as a snapshot.
func TestExpiredRelay(t *testing.T) {
	gone := func(ctx context.Context, f *fakeTab) ([]byte, error) {
		if _, err := f.tools(ctx, "_dd_wfd", nil); err != nil && !errors.Is(err, assistant.ErrGone) {
			return nil, err
		}
		return imageBytes(), nil
	}
	for name, tc := range map[string]struct {
		restorable, alwaysGone, timeoutFresh bool
		wantPhase                            Phase
		wantRestores                         int32
		wantSnapshots                        int32
	}{
		"saved":                  {restorable: true, wantPhase: Still, wantRestores: 1},
		"saved stays gone":       {restorable: true, alwaysGone: true, wantPhase: Failed, wantRestores: 1},
		"saved timeout snapshot": {restorable: true, timeoutFresh: true, wantPhase: Still, wantRestores: 1, wantSnapshots: 1},
		"unsaved":                {restorable: false, wantPhase: Still, wantSnapshots: 1},
	} {
		t.Run(name, func(t *testing.T) {
			var restores, snapshots atomic.Int32
			api := &fakeAssistant{
				restore: func(string, string) (assistant.AppPayload, error) {
					restores.Add(1)
					fresh := chartApp(`{"type":"timeseries"}`, 1, 2)
					fresh.RelayHandle, fresh.Restorable = "fresh", true
					return fresh, nil
				},
				call: func(handle, _ string) (json.RawMessage, error) {
					if handle == "h" || tc.alwaysGone {
						return nil, assistant.ErrGone
					}
					if tc.timeoutFresh {
						return nil, context.DeadlineExceeded
					}
					return json.RawMessage(`{}`), nil
				},
				snapshot: func(assistant.SnapshotOptions) ([]byte, error) {
					snapshots.Add(1)
					return imageBytes(), nil
				},
			}
			var connects atomic.Int32
			c := newTestClient(t, Browser, connectTo(Backend{API: api, FrameURL: testFrameURL}, &connects), &fakeTabs{capture: gone})
			app := chartApp(`{"type":"timeseries"}`, 1, 2)
			app.Restorable = tc.restorable
			c.Show(1, Request{App: app, ConversationID: "conv", MessageID: "msg"})
			ev := await(t, c, 1, tc.wantPhase)
			if tc.wantPhase == Failed && ev.State.Reason != expiredReason {
				t.Fatalf("failed = %+v, want %q", ev, expiredReason)
			}
			if tc.wantPhase == Still && ev.Frame == nil {
				t.Fatalf("still without frame = %+v", ev)
			}
			if restores.Load() != tc.wantRestores || snapshots.Load() != tc.wantSnapshots {
				t.Fatalf("restores = %d (want %d), snapshots = %d (want %d)", restores.Load(), tc.wantRestores, snapshots.Load(), tc.wantSnapshots)
			}
		})
	}
}

// A theme change redraws a parked tab in place, queues behind a load in
// flight, and loads a fresh tab if redrawing fails.
func TestSetThemeInPlaceAndFallback(t *testing.T) {
	started := make(chan *fakeTab, 1)
	release := make(chan struct{})
	var failTheme atomic.Bool
	dark := Theme{Dark: true, Background: "#22252f"}
	light := Theme{Dark: false, Background: "#fdfdfe"}
	tabs := &fakeTabs{}
	tabs.capture = func(ctx context.Context, f *fakeTab) ([]byte, error) {
		if len(tabs.tabs()) == 1 && f.theme == (Theme{}) {
			return blocking(started, release)(ctx, f)
		}
		if failTheme.CompareAndSwap(true, false) {
			return nil, errors.New("sync failed")
		}
		if f.theme == dark {
			return sized(20), nil
		}
		return sized(30), nil
	}
	var connects atomic.Int32
	c := newTestClient(t, Browser, connectTo(Backend{API: &fakeAssistant{}, FrameURL: testFrameURL}, &connects), tabs)
	awaitWidth := func(want int) {
		t.Helper()
		for {
			ev := receive(t, c.Events())
			if ev.View == 1 && ev.State.Phase == Still && ev.Frame != nil && ev.Frame.Width() == want {
				return
			}
		}
	}
	c.Show(1, Request{App: chartApp(`{"type":"timeseries"}`, 1, 2)})
	first := receive(t, started)
	// Theme changed while loading redraws the same tab once the load finishes.
	c.SetTheme(1, dark)
	close(release)
	awaitWidth(20)
	if opened := tabs.tabs(); len(opened) != 1 || first.theme != dark {
		t.Fatalf("tabs = %d, theme = %+v", len(opened), first.theme)
	}
	// A theme change on a parked still redraws in place without opening a tab.
	c.SetTheme(1, light)
	awaitWidth(30)
	if opened := tabs.tabs(); len(opened) != 1 || first.theme != light {
		t.Fatalf("in-place tabs = %d, theme = %+v", len(opened), first.theme)
	}
	// If redrawing fails, the tab is closed and a fresh tab loads the theme.
	failTheme.Store(true)
	c.SetTheme(1, dark)
	awaitWidth(20)
	select {
	case <-first.closed:
	default:
		t.Fatal("failed tab was not closed")
	}
	if opened := tabs.tabs(); len(opened) != 2 || opened[1].theme != dark {
		t.Fatalf("fallback tabs = %d, secondTheme = %+v", len(opened), opened[len(opened)-1].theme)
	}
}

// Close stops every view, closes their tabs before the browser, then closes
// Events. Nothing runs after it.
func TestCloseOrder(t *testing.T) {
	started := make(chan *fakeTab, 1)
	tabs := &fakeTabs{}
	tabs.capture = func(ctx context.Context, f *fakeTab) ([]byte, error) {
		if f.presented.RelayHandle != "block" {
			return imageBytes(), nil
		}
		return blocking(started, nil)(ctx, f)
	}
	var connects atomic.Int32
	c := start(Config{Mode: Browser, Connect: connectTo(Backend{API: &fakeAssistant{}, FrameURL: testFrameURL}, &connects)},
		func(browserConfig) browserTabs { return tabs })
	c.Show(1, Request{App: chartApp(`{"type":"timeseries"}`, 1, 2)})
	await(t, c, 1, Still)
	blocked := chartApp(`{"type":"timeseries"}`, 1, 2)
	blocked.RelayHandle = "block"
	c.Show(2, Request{App: blocked})
	receive(t, started)
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	for ev := range c.Events() {
		t.Fatalf("event after Close: %+v", ev)
	}
	if !tabs.closed || tabs.early != 0 {
		t.Fatalf("browser closed = %v with %d tabs open", tabs.closed, tabs.early)
	}
	c.Show(3, Request{App: chartApp(`{"type":"timeseries"}`, 1, 2)})
	c.SetTheme(1, Theme{Dark: true})
	c.Drop(1)
	if err := c.Close(); err != nil || connects.Load() != 1 {
		t.Fatalf("second Close = %v, connects = %d", err, connects.Load())
	}
}

type noSnapshotAPI struct{ API }

func (noSnapshotAPI) RenderSnapshot(context.Context, assistant.SnapshotOptions) ([]byte, error) {
	return nil, errors.New("unexpected snapshot fallback")
}

// TestVisualizationE2E renders through a real login: a CPU chart as a Datadog
// snapshot, and a legacy chart through direct MCP and a local browser. Set
// BITS_VIZ_E2E_APP=conversation/message to also restore and render that saved
// app.
func TestVisualizationE2E(t *testing.T) {
	if os.Getenv("BITS_VIZ_E2E") != "1" {
		t.Skip("set BITS_VIZ_E2E=1 with a Bits login")
	}
	source, err := auth.NewSource(context.Background(), auth.DefaultStore(), nil)
	if err != nil {
		t.Fatal(err)
	}
	api, err := assistant.NewOAuthClient(source.Site(), source)
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := datadogmcp.New(api)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := legacy.Close(); err != nil {
			t.Error(err)
		}
	}()
	backend := Backend{API: api, CallLegacyTool: legacy.CallToolJSON, FrameURL: api.BaseURL + "/api/unstable/dataviz-mcp-ui"}
	render := func(t *testing.T, mode Mode, r Request) {
		t.Helper()
		b := backend
		if mode == Browser {
			b.API = noSnapshotAPI{backend.API}
		}
		c := New(Config{
			Mode:        mode,
			Connect:     func(context.Context) (Backend, error) { return b, nil },
			BrowserPath: os.Getenv("BITS_BROWSER"),
			Version:     version.Build(),
		})
		defer func() {
			if err := c.Close(); err != nil {
				t.Error(err)
			}
		}()
		c.Show(1, r)
		for ev := range c.Events() {
			switch ev.State.Phase {
			case Loading, Live:
				continue
			case Still:
				if ev.Mode != mode {
					t.Fatalf("render degraded to mode %d, want %d", ev.Mode, mode)
				}
				t.Logf("captured %dx%d PNG (%d bytes) in mode %d", ev.Frame.Width(), ev.Frame.Height(), len(ev.Frame.PNG()), ev.Mode)
			case Failed:
				t.Fatalf("render: %+v", ev.State)
			}
			return
		}
	}
	t.Run("snapshot", func(t *testing.T) {
		render(t, Snapshots, Request{App: chartApp(`{"type":"timeseries","requests":[{"q":"avg:system.cpu.user{*}","display_type":"line"}]}`, 0, 0)})
	})
	t.Run("legacy", func(t *testing.T) {
		render(t, Browser, legacyWidgetRequest(t, `{"type":"timeseries","title":"CPU","requests":[{"q":"avg:system.cpu.user{*}","display_type":"line"}],"time":{"type":"live","value":4,"unit":"hour"}}`))
	})
	if saved := os.Getenv("BITS_VIZ_E2E_APP"); saved != "" {
		t.Run("saved app", func(t *testing.T) {
			conversation, message, ok := strings.Cut(saved, "/")
			if !ok {
				t.Fatal("BITS_VIZ_E2E_APP must be conversation/message")
			}
			render(t, Browser, Request{App: assistant.AppPayload{ResourceURI: DatavizURI, Restorable: true}, ConversationID: conversation, MessageID: message})
		})
	}
}
