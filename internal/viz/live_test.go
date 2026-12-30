package viz

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/datadog-labs/bits-cli/internal/assistant"
)

// opaque is a PNG n pixels wide that a live tab paints.
func opaque(n int) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, n, 2))
	for i := range img.Pix {
		img.Pix[i] = 0xff
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		panic(err)
	}
	return b.Bytes()
}

// restWidth is the width of the still a fake tab captures once it streamed.
const restWidth = 7

// restingCapture captures stills as a fake tab does, and the chart at rest,
// restWidth pixels wide, once the tab streamed.
func restingCapture(_ context.Context, f *fakeTab) ([]byte, error) {
	if f.ends.Load() == 0 {
		return imageBytes(), nil
	}
	return sized(restWidth), nil
}

// liveClient shows view 1 as a still the local browser drew, in tabs.
func liveClient(t *testing.T, tabs *fakeTabs) *Client {
	t.Helper()
	var connects atomic.Int32
	c := newTestClient(t, Browser, connectTo(Backend{API: &fakeAssistant{}, FrameURL: testFrameURL}, &connects), tabs)
	c.Show(1, Request{App: chartApp(`{"type":"timeseries"}`, 1, 2)})
	if ev := await(t, c, 1, Still); !ev.Frame.Local() {
		t.Fatalf("still = %+v, want a local frame", ev)
	}
	return c
}

func liveTabs() *fakeTabs {
	return &fakeTabs{capture: restingCapture, streams: make(chan *fakeTab, 4), inputs: make(chan Input, 256)}
}

var barriers atomic.Uint64

// barrier returns the events delivered until the client handled every
// command sent before it.
func barrier(t *testing.T, c *Client) []Event {
	t.Helper()
	id := ViewID(1<<32 + barriers.Add(1))
	c.Show(id, Request{App: assistant.AppPayload{ResourceURI: "ui://apps/other"}})
	var events []Event
	for {
		ev := receive(t, c.Events())
		if ev.View == id {
			return events
		}
		events = append(events, ev)
	}
}

// show streams frame on view 1's tab and waits until the reader took it.
func show(t *testing.T, c *Client, tab *fakeTab, frame []byte) {
	t.Helper()
	tab.frames <- liveFrame{data: frame}
	for {
		ev := receive(t, c.Events())
		if ev.View == 1 && ev.State.Phase == Live && ev.Frame != nil {
			if !bytes.Equal(ev.Frame.PNG(), frame) || !ev.Frame.Local() {
				t.Fatalf("live frame = %+v", ev.Frame)
			}
			return
		}
	}
}

// goLive starts view 1's session at a move, which reaches the tab once the
// reader took a frame, and returns the tab.
func goLive(t *testing.T, c *Client, tabs *fakeTabs, move Input) *fakeTab {
	t.Helper()
	c.Pointer(1, move)
	tab := receive(t, tabs.streams)
	show(t, c, tab, opaque(4))
	if got := receive(t, tabs.inputs); got != move {
		t.Fatalf("first input = %+v, want %+v", got, move)
	}
	return tab
}

// untilStill reads view 1's events until it rests, and returns them.
func untilStill(t *testing.T, c *Client) []Event {
	t.Helper()
	var events []Event
	for {
		ev := receive(t, c.Events())
		if ev.View != 1 {
			continue
		}
		events = append(events, ev)
		if ev.State.Phase == Still {
			return events
		}
	}
}

func takeInputs(t *testing.T, inputs <-chan Input, n int) []Input {
	t.Helper()
	got := make([]Input, n)
	for i := range got {
		got[i] = receive(t, inputs)
	}
	return got
}

// Input reaches the tab only once its frames replace the still: the latest
// move then shows the hover at once, while a click on the still never lands
// blind. A move drags the button pressed in the chart.
func TestLiveForwardsInputOnceShown(t *testing.T) {
	tabs := liveTabs()
	c := liveClient(t, tabs)
	click := func(x float64) {
		c.Pointer(1, Input{Kind: Move, X: x, Y: x})
		c.Pointer(1, Input{Kind: Press, X: x, Y: x, Button: ButtonLeft})
		c.Pointer(1, Input{Kind: Release, X: x, Y: x, Button: ButtonLeft})
	}
	click(0.1) // starts the session
	tab := receive(t, tabs.streams)
	if tab != tabs.tabs()[0] || tab.settled != 0 {
		t.Fatalf("streamed a new tab, settled %v; want the still's parked tab", tab.settled)
	}
	click(0.2) // while it streams unseen
	c.Pointer(1, Input{Kind: Move, X: 0.3, Y: 0.3})
	barrier(t, c)
	show(t, c, tab, opaque(4))
	if got := receive(t, tabs.inputs); got != (Input{Kind: Move, X: 0.3, Y: 0.3}) {
		t.Fatalf("first input = %+v, want the latest move", got)
	}
	for _, in := range []Input{
		{Kind: Release, X: 0.5, Y: 0.5, Button: ButtonLeft}, // pressed outside the chart
		{Kind: Press, X: 0.5, Y: 0.5, Button: ButtonLeft},
		{Kind: Move, X: 0.6, Y: 0.6},
		{Kind: Release, X: 0.6, Y: 0.6, Button: ButtonLeft},
	} {
		c.Pointer(1, in)
	}
	want := []Input{
		{Kind: Press, X: 0.5, Y: 0.5, Button: ButtonLeft},
		{Kind: Move, X: 0.6, Y: 0.6, Button: ButtonLeft},
		{Kind: Release, X: 0.6, Y: 0.6, Button: ButtonLeft},
	}
	if got := takeInputs(t, tabs.inputs, len(want)); !slices.Equal(got, want) {
		t.Fatalf("dispatched %+v, want %+v", got, want)
	}
}

// A slow tab receives the latest of the moves that piled up, still before
// the click that followed them.
func TestLiveCoalescesMoves(t *testing.T) {
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	tabs := liveTabs()
	tabs.dispatch = func(in Input) error {
		if in == (Input{Kind: Move}) {
			<-gate
		}
		return nil
	}
	c := liveClient(t, tabs)
	t.Cleanup(release)
	goLive(t, c, tabs, Input{Kind: Move}) // held at the gate
	for i := range 5 {
		c.Pointer(1, Input{Kind: Move, X: float64(i+1) / 10})
	}
	c.Pointer(1, Input{Kind: Press, X: 0.5, Button: ButtonRight})
	barrier(t, c)
	release()
	want := []Input{{Kind: Move, X: 0.5}, {Kind: Press, X: 0.5, Button: ButtonRight}}
	if got := takeInputs(t, tabs.inputs, len(want)); !slices.Equal(got, want) {
		t.Fatalf("dispatched %+v, want %+v", got, want)
	}
}

// A session parks its tab once it rests, unless a button is still held:
// releasing it would click where the user dragged away, and keeping it would
// drag in the next session. A parked tab the user saw rests off the pointer,
// and its still replaces the live frames.
func TestLiveParksOnlyACleanTab(t *testing.T) {
	press := Input{Kind: Press, X: 0.5, Y: 0.5, Button: ButtonLeft}
	for name, tc := range map[string]struct {
		unseen   bool
		input    []Input
		endErr   error
		restErr  error
		parked   bool
		rested   bool
		wantLive LiveState
	}{
		"untouched":    {parked: true, rested: true, wantLive: LiveReady},
		"unseen":       {unseen: true, parked: true, wantLive: LiveReady},
		"clicked":      {input: []Input{press, {Kind: Release, X: 0.5, Y: 0.5, Button: ButtonLeft}}, parked: true, rested: true, wantLive: LiveReady},
		"held":         {input: []Input{press}, wantLive: LiveReady},
		"stop failure": {endErr: context.DeadlineExceeded, wantLive: LiveFailed},
		"rest failure": {restErr: context.DeadlineExceeded, parked: true, wantLive: LiveReady},
	} {
		t.Run(name, func(t *testing.T) {
			prev := liveLinkGrace
			liveLinkGrace = 0
			t.Cleanup(func() { liveLinkGrace = prev })
			var last Input // the worker dispatches and captures in turn
			tabs := liveTabs()
			tabs.endErr = tc.endErr
			tabs.dispatch = func(in Input) error {
				last = in
				return nil
			}
			tabs.capture = func(ctx context.Context, f *fakeTab) ([]byte, error) {
				if f.ends.Load() != 0 && last != (Input{Kind: Move}) {
					t.Errorf("the chart rested under the pointer at %+v", last)
				}
				data, err := restingCapture(ctx, f)
				if f.ends.Load() != 0 && tc.restErr != nil {
					return nil, tc.restErr
				}
				return data, err
			}
			c := liveClient(t, tabs)
			hover := Input{Kind: Move, X: 0.5, Y: 0.5}
			var first *fakeTab
			if tc.unseen {
				c.Pointer(1, hover)
				first = receive(t, tabs.streams)
				// Wait for the stream loop to be active (and the actor in
				// workLive) without delivering a frame.
				const ready = "https://app.datadoghq.com/ready"
				first.links <- ready
				for receive(t, c.Events()).Link != ready {
				}
			} else {
				first = goLive(t, c, tabs, hover)
			}
			for _, in := range tc.input {
				c.Pointer(1, in)
			}
			takeInputs(t, tabs.inputs, len(tc.input))
			c.Rest(1)
			events := untilStill(t, c)
			still := events[len(events)-1]
			if still.State.Live != tc.wantLive {
				t.Fatalf("still.State.Live = %v, want %v", still.State.Live, tc.wantLive)
			}
			if rested := still.Frame != nil && still.Frame.Width() == restWidth; rested != tc.rested {
				t.Fatalf("still = %+v, want the chart at rest %v", still, tc.rested)
			}
			if closed := first.closes.Load() != 0; closed == tc.parked {
				t.Fatalf("tab closed = %v, want parked %v", closed, tc.parked)
			}

			c.Pointer(1, hover)
			second := receive(t, tabs.streams)
			if reused := second == first; reused != tc.parked {
				t.Fatalf("reused = %v, want %v", reused, tc.parked)
			}
			want := liveSettle // a new tab
			if tc.parked {
				want = 0
			}
			if second.settled != want {
				t.Fatalf("tab settled %v, want %v", second.settled, want)
			}
		})
	}
}

// A resting session still delivers the link the app opens for its last
// click, which the app asks for asynchronously, before the chart at rest;
// without a click it rests at once.
func TestLiveDeliversTheLastClicksLink(t *testing.T) {
	prev := liveLinkGrace
	liveLinkGrace = time.Minute
	t.Cleanup(func() { liveLinkGrace = prev })
	tabs := liveTabs()
	c := liveClient(t, tabs)
	hover := Input{Kind: Move, X: 0.5, Y: 0.5}
	tab := goLive(t, c, tabs, hover)
	c.Rest(1)
	for _, ev := range untilStill(t, c) {
		if ev.Link != "" {
			t.Fatalf("untouched session opened %q", ev.Link)
		}
	}
	if got := receive(t, tabs.inputs); got != (Input{Kind: Move}) {
		t.Fatalf("dispatched %+v, want the pointer moved to the corner", got)
	}

	if goLive(t, c, tabs, hover) != tab {
		t.Fatal("the session did not reuse its parked tab")
	}
	c.Pointer(1, Input{Kind: Press, Button: ButtonLeft})
	c.Pointer(1, Input{Kind: Release, Button: ButtonLeft})
	takeInputs(t, tabs.inputs, 2)
	c.Rest(1)
	if got := receive(t, tabs.inputs); got != (Input{Kind: Move}) {
		t.Fatalf("dispatched %+v, want the pointer moved to the corner", got)
	}
	const link = "https://app.datadoghq.com/dash/1"
	tab.links <- link
	var links []string
	events := untilStill(t, c)
	for _, ev := range events {
		if ev.Link != "" {
			links = append(links, ev.Link)
		}
	}
	if still := events[len(events)-1]; !slices.Equal(links, []string{link}) || still.Frame == nil || still.Frame.Width() != restWidth {
		t.Fatalf("links = %q, still = %+v; want the link, then the chart at rest", links, still)
	}
	if tab.ends.Load() != 2 || tab.closes.Load() != 0 {
		t.Fatalf("ends = %d, closes = %d; want the tab parked twice", tab.ends.Load(), tab.closes.Load())
	}
}

// A session that fails to start, or whose tab goes away, leaves the view
// still and refuses the pointer until it leaves: a chart that cannot stream
// does not retry under every move.
func TestLiveStartFailureRefusedUntilRest(t *testing.T) {
	for name, exits := range map[string]bool{"start fails": false, "tab exits": true} {
		t.Run(name, func(t *testing.T) {
			tabs := liveTabs()
			c := liveClient(t, tabs)
			if exits {
				tab := goLive(t, c, tabs, Input{Kind: Move})
				tab.close()
			} else {
				tabs.stream = func(context.Context, *fakeTab) error { return errors.New("no screencast") }
				c.Pointer(1, Input{Kind: Move})
				receive(t, tabs.streams)
			}
			untilStill(t, c)
			tabs.tabs()[0].waitClosed(t)
			c.Pointer(1, Input{Kind: Move})
			for _, ev := range barrier(t, c) {
				if ev.View == 1 {
					t.Fatalf("a refused view went on: %+v", ev)
				}
			}
			c.Rest(1)
			c.Pointer(1, Input{Kind: Move})
			if tab := receive(t, tabs.streams); tab == tabs.tabs()[0] || tab.settled != liveSettle {
				t.Fatalf("restarted in the closed tab, or settled %v", tab.settled)
			}
		})
	}
}

// Rest while the session starts cancels it and closes its tab; the view may
// go live again at once.
func TestRestDuringStartCancels(t *testing.T) {
	tabs := liveTabs()
	tabs.stream = func(ctx context.Context, _ *fakeTab) error {
		<-ctx.Done()
		return ctx.Err()
	}
	c := liveClient(t, tabs)
	c.Pointer(1, Input{Kind: Move})
	tab := receive(t, tabs.streams)
	c.Rest(1)
	untilStill(t, c)
	tab.waitClosed(t)
	tabs.stream = nil
	c.Pointer(1, Input{Kind: Move})
	if receive(t, tabs.streams) == tab {
		t.Fatal("restarted in the closed tab")
	}
}

// A release that cannot queue ends the session, whose tab, with the button
// held, closes rather than dragging in the next.
func TestReleaseOverflowRests(t *testing.T) {
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	tabs := liveTabs()
	tabs.dispatch = func(in Input) error {
		if in.Kind == Press {
			<-gate
		}
		return nil
	}
	c := liveClient(t, tabs)
	t.Cleanup(release)
	tab := goLive(t, c, tabs, Input{Kind: Move})
	c.Pointer(1, Input{Kind: Press, Button: ButtonLeft})
	receive(t, tabs.inputs) // held at the gate
	for i := range maxQueuedInputs {
		if i%2 == 0 {
			c.Pointer(1, Input{Kind: Move, X: float64(i+1) / 100})
		} else {
			c.Pointer(1, Input{Kind: Press, Button: ButtonRight})
		}
	}
	c.Pointer(1, Input{Kind: Release, Button: ButtonLeft})
	barrier(t, c)
	release()
	untilStill(t, c)
	tab.waitClosed(t)
	select {
	case in := <-tabs.inputs:
		t.Fatalf("dispatched %+v after the overflow", in)
	default:
	}
}

// A view going live rests the one that was.
func TestOnlyOneViewLive(t *testing.T) {
	tabs := liveTabs()
	c := liveClient(t, tabs)
	c.Show(2, Request{App: chartApp(`{"type":"toplist"}`, 1, 2)})
	await(t, c, 2, Still)
	one := goLive(t, c, tabs, Input{Kind: Move, X: 0.5})
	c.Pointer(2, Input{Kind: Move, X: 0.5})
	two := receive(t, tabs.streams)
	events := untilStill(t, c)
	if still := events[len(events)-1]; still.Frame == nil || still.Frame.Width() != restWidth || two == one || one.ends.Load() != 1 {
		t.Fatalf("view 1 = %+v, ends = %d; want it at rest", still, one.ends.Load())
	}
}

// Until the reader takes a frame, blank ones keep the still: a new tab paints
// nothing until its chart mounts. Once shown, every frame counts.
func TestTransparentFramesBeforeShown(t *testing.T) {
	tabs := liveTabs()
	c := liveClient(t, tabs)
	hover := Input{Kind: Move, X: 0.5, Y: 0.5}
	c.Pointer(1, hover)
	tab := receive(t, tabs.streams)
	tab.frames <- liveFrame{data: imageBytes()}
	const link = "https://app.datadoghq.com/dash/1"
	tab.links <- link
	for {
		ev := receive(t, c.Events())
		if ev.View == 1 && ev.Frame != nil {
			t.Fatalf("blank frame shown: %+v", ev)
		}
		if ev.Link == link {
			break
		}
	}
	show(t, c, tab, opaque(4))
	receive(t, tabs.inputs) // shown
	tab.frames <- liveFrame{data: imageBytes()}
	for {
		ev := receive(t, c.Events())
		if ev.View == 1 && ev.Frame != nil {
			if !bytes.Equal(ev.Frame.PNG(), imageBytes()) {
				t.Fatalf("frame = %+v, want the blank one", ev.Frame)
			}
			return
		}
	}
}

// A theme change reaches a live tab in place: no still, no Loading, and the
// chart rests in the new theme.
func TestLiveThemeInPlace(t *testing.T) {
	tabs := liveTabs()
	tabs.themes = make(chan Theme, 2)
	var restedIn Theme
	tabs.capture = func(ctx context.Context, f *fakeTab) ([]byte, error) {
		restedIn = f.theme
		return restingCapture(ctx, f)
	}
	c := liveClient(t, tabs)
	tab := goLive(t, c, tabs, Input{Kind: Move})
	dark := Theme{Dark: true, Background: "#22252f"}
	c.SetTheme(1, dark)
	receive(t, tabs.themes)
	c.Rest(1)
	events := untilStill(t, c)
	events = append(events, barrier(t, c)...)
	for _, ev := range events {
		if ev.View == 1 && ev.State.Phase == Loading {
			t.Fatalf("the theme reloaded the view: %+v", ev)
		}
	}
	if tab.synced.Load() != 1 || tab.theme != dark || restedIn != dark || len(tabs.tabs()) != 1 {
		t.Fatalf("synced %d times to %+v, rested in %+v, tabs = %d", tab.synced.Load(), tab.theme, restedIn, len(tabs.tabs()))
	}
	if in := receive(t, tabs.inputs); in != (Input{Kind: Move}) {
		t.Fatalf("resting input = %+v, want rest move", in)
	}

	// If live ends before emitting a frame in the new theme (e.g. held button),
	// unlive reloads the still instead of keeping stale pixels.
	tab = goLive(t, c, tabs, Input{Kind: Move})
	c.Pointer(1, Input{Kind: Press, Button: ButtonLeft})
	if in := receive(t, tabs.inputs); in.Kind != Press {
		t.Fatalf("input = %+v, want Press", in)
	}
	light := Theme{Dark: false, Background: "#fdfdfe"}
	c.SetTheme(1, light)
	c.Rest(1)
	tab.waitClosed(t)
	for {
		ev := receive(t, c.Events())
		if ev.View == 1 && ev.State.Phase == Still && ev.Frame != nil {
			break
		}
	}
	if opened := tabs.tabs(); len(opened) != 2 || opened[1].theme != light {
		t.Fatalf("tabs = %d, reloaded theme = %+v, want %+v", len(opened), opened[len(opened)-1].theme, light)
	}
}

// Leaving a chart right after clicking still delivers an already-queued button
// release before resting, so the click completes and the tab stays parked.
func TestRestDeliversQueuedRelease(t *testing.T) {
	prev := liveLinkGrace
	liveLinkGrace = 0
	t.Cleanup(func() { liveLinkGrace = prev })
	pressStarted := make(chan struct{})
	releasePress := make(chan struct{})
	tabs := liveTabs()
	tabs.dispatch = func(in Input) error {
		if in.Kind == Press {
			close(pressStarted)
			<-releasePress
		}
		return nil
	}
	c := liveClient(t, tabs)
	tab := goLive(t, c, tabs, Input{Kind: Move, X: 0.5, Y: 0.5})
	press := Input{Kind: Press, X: 0.5, Y: 0.5, Button: ButtonLeft}
	release := Input{Kind: Release, X: 0.5, Y: 0.5, Button: ButtonLeft}
	c.Pointer(1, press)
	receive(t, pressStarted)
	// Queue Release + trailing Move while Press is still in flight, then Rest.
	c.Pointer(1, release)
	c.Pointer(1, Input{Kind: Move, X: 0.9, Y: 0.9})
	c.Rest(1)
	barrier(t, c)
	close(releasePress)
	if got := takeInputs(t, tabs.inputs, 3); got[0] != press || got[1] != release || got[2] != (Input{Kind: Move}) {
		t.Fatalf("inputs = %+v, want Press, Release, rest Move", got)
	}
	events := untilStill(t, c)
	if still := events[len(events)-1]; still.Frame == nil || still.Frame.Width() != restWidth || tab.closes.Load() != 0 {
		t.Fatalf("still = %+v, closes = %d; want parked tab at rest", still, tab.closes.Load())
	}
}

// Re-hovering a chart before its rest capture finishes resumes live mode once
// the rest completes; leaving again cancels the pending hover.
func TestPointerWhileRestingResumesLive(t *testing.T) {
	prev := liveLinkGrace
	liveLinkGrace = 0
	t.Cleanup(func() { liveLinkGrace = prev })
	for name, cancelAgain := range map[string]bool{"resumes": false, "rest cancels": true} {
		t.Run(name, func(t *testing.T) {
			resting := make(chan struct{})
			finishRest := make(chan struct{})
			tabs := liveTabs()
			tabs.capture = func(ctx context.Context, f *fakeTab) ([]byte, error) {
				if f.ends.Load() == 1 {
					close(resting)
					<-finishRest
				}
				return restingCapture(ctx, f)
			}
			c := liveClient(t, tabs)
			first := goLive(t, c, tabs, Input{Kind: Move, X: 0.2, Y: 0.2})
			c.Rest(1)
			receive(t, resting)
			rehover := Input{Kind: Move, X: 0.7, Y: 0.8}
			c.Pointer(1, rehover)
			if cancelAgain {
				c.Rest(1)
			}
			barrier(t, c)
			close(finishRest)
			if in := receive(t, tabs.inputs); in != (Input{Kind: Move}) {
				t.Fatalf("rest input = %+v", in)
			}
			untilStill(t, c)
			if cancelAgain {
				for _, ev := range barrier(t, c) {
					if ev.View == 1 && ev.State.Phase == Live {
						t.Fatalf("resumed after second Rest: %+v", ev)
					}
				}
				return
			}
			second := receive(t, tabs.streams)
			if second != first {
				t.Fatal("re-hover did not reuse the parked tab")
			}
			show(t, c, second, opaque(4))
			if in := receive(t, tabs.inputs); in != rehover {
				t.Fatalf("resumed input = %+v, want %+v", in, rehover)
			}
		})
	}
}

// SetLiveSize caps the screencast frame bounds passed to tab.stream, including
// across rest and re-hover.
func TestLiveSizeForwardedToStream(t *testing.T) {
	prev := liveLinkGrace
	liveLinkGrace = 0
	t.Cleanup(func() { liveLinkGrace = prev })
	tabs := liveTabs()
	c := liveClient(t, tabs)

	// Default (unset): 0x0 falls back to full 2x.
	tab := goLive(t, c, tabs, Input{Kind: Move, X: 0.2, Y: 0.2})
	if tab.maxWidth != 0 || tab.maxHeight != 0 {
		t.Fatalf("default stream bounds = %dx%d, want 0x0", tab.maxWidth, tab.maxHeight)
	}
	c.Rest(1)
	receive(t, tabs.inputs)
	untilStill(t, c)

	// Explicit bounds reach the next live session; viewport metadata sets
	// LayoutSize while Width and Height keep the encoded PNG dimensions.
	c.SetLiveSize(1, 1200, 540)
	tab = goLive(t, c, tabs, Input{Kind: Move, X: 0.4, Y: 0.5})
	if tab.maxWidth != 1200 || tab.maxHeight != 540 {
		t.Fatalf("capped stream bounds = %dx%d, want 1200x540", tab.maxWidth, tab.maxHeight)
	}
	tab.frames <- liveFrame{data: opaque(4), width: 2080, height: 646}
	for {
		ev := receive(t, c.Events())
		if ev.View == 1 && ev.Frame != nil {
			lw, lh := ev.Frame.LayoutSize()
			if ev.Frame.Width() != 4 || ev.Frame.Height() != 2 || lw != 2080 || lh != 646 {
				t.Fatalf("capped frame encoded=%dx%d layout=%dx%d, want 4x2 / 2080x646", ev.Frame.Width(), ev.Frame.Height(), lw, lh)
			}
			break
		}
	}
}

// Relay expiry during live, rest, or while parked preserves the displayed
// frame (no snapshot overwrite), sets LiveUnavailable for unsaved charts and
// LiveFailed for saved charts, and lets saved charts recover on hover.
func TestExpiredRelayLiveLifecycle(t *testing.T) {
	prev := liveLinkGrace
	liveLinkGrace = 0
	t.Cleanup(func() { liveLinkGrace = prev })
	hover := Input{Kind: Move, X: 0.5, Y: 0.5}

	t.Run("unsaved during live preserves frame and reloads snapshot on theme", func(t *testing.T) {
		var snapshots atomic.Int32
		api := &fakeAssistant{
			call: func(_, _ string) (json.RawMessage, error) { return nil, assistant.ErrGone },
			snapshot: func(assistant.SnapshotOptions) ([]byte, error) {
				snapshots.Add(1)
				return opaque(6), nil
			},
		}
		tabs := liveTabs()
		var connects atomic.Int32
		c := newTestClient(t, Browser, connectTo(Backend{API: api, FrameURL: testFrameURL}, &connects), tabs)
		c.Show(1, Request{App: chartApp(`{"type":"timeseries","title":"CPU"}`, 1, 2)})
		await(t, c, 1, Still)

		tab := goLive(t, c, tabs, hover)
		if _, err := tab.tools(t.Context(), "_dd_wfd", nil); !errors.Is(err, assistant.ErrGone) {
			t.Fatalf("tool call = %v, want ErrGone", err)
		}
		tab.frames <- liveFrame{data: opaque(4)}
		events := untilStill(t, c)
		still := events[len(events)-1]
		if still.State.Live != LiveUnavailable || still.Frame != nil || snapshots.Load() != 0 {
			t.Fatalf("after expiry = %+v, snapshots = %d; want LiveUnavailable with preserved frame", still, snapshots.Load())
		}

		// Re-hover is rejected once LiveUnavailable.
		c.Rest(1)
		c.Pointer(1, hover)
		for _, ev := range barrier(t, c) {
			if ev.View == 1 && ev.State.Phase == Live {
				t.Fatalf("re-hover went live on expired unsaved view: %+v", ev)
			}
		}

		// Theme change reloads as a Datadog snapshot.
		c.SetTheme(1, Theme{Dark: true})
		ev := await(t, c, 1, Still)
		if ev.Frame == nil || ev.Frame.Local() || ev.Frame.Width() != 6 || ev.State.Live != LiveUnavailable || snapshots.Load() != 1 {
			t.Fatalf("theme reload = %+v, snapshots = %d; want non-local 6px snapshot", ev, snapshots.Load())
		}
	})

	t.Run("saved during live reports LiveFailed and recovers on hover", func(t *testing.T) {
		var restores, snapshots atomic.Int32
		api := &fakeAssistant{
			restore: func(string, string) (assistant.AppPayload, error) {
				restores.Add(1)
				fresh := chartApp(`{"type":"timeseries","title":"CPU"}`, 1, 2)
				fresh.RelayHandle, fresh.Restorable = "fresh", true
				return fresh, nil
			},
			call: func(handle, _ string) (json.RawMessage, error) {
				if handle == "h" {
					return nil, assistant.ErrGone
				}
				return json.RawMessage(`{}`), nil
			},
			snapshot: func(assistant.SnapshotOptions) ([]byte, error) {
				snapshots.Add(1)
				return opaque(6), nil
			},
		}
		tabs := liveTabs()
		var connects atomic.Int32
		c := newTestClient(t, Browser, connectTo(Backend{API: api, FrameURL: testFrameURL}, &connects), tabs)
		app := chartApp(`{"type":"timeseries","title":"CPU"}`, 1, 2)
		app.Restorable = true
		c.Show(1, Request{App: app, ConversationID: "conv", MessageID: "msg"})
		await(t, c, 1, Still)

		tab := goLive(t, c, tabs, hover)
		if _, err := tab.tools(t.Context(), "_dd_wfd", nil); !errors.Is(err, assistant.ErrGone) {
			t.Fatalf("tool call = %v, want ErrGone", err)
		}
		tab.frames <- liveFrame{data: opaque(4)}
		events := untilStill(t, c)
		still := events[len(events)-1]
		if still.State.Live != LiveFailed || still.Frame != nil || snapshots.Load() != 0 {
			t.Fatalf("after expiry = %+v, snapshots = %d; want LiveFailed preserving frame", still, snapshots.Load())
		}

		// Leaving clears refusal; re-hovering restores and stays LiveFailed
		// until a clean rest parks the recovered tab as LiveReady.
		c.Rest(1)
		c.Pointer(1, hover)
		recovered := receive(t, tabs.streams)
		recovered.frames <- liveFrame{data: opaque(5)}
		for {
			ev := receive(t, c.Events())
			if ev.View == 1 && ev.State.Phase == Live && ev.Frame != nil {
				if ev.State.Live != LiveFailed {
					t.Fatalf("live frame during recovery had Live = %v, want LiveFailed", ev.State.Live)
				}
				break
			}
		}
		if got := receive(t, tabs.inputs); got != hover {
			t.Fatalf("recovered input = %+v, want %+v", got, hover)
		}
		c.Rest(1)
		receive(t, tabs.inputs)
		events = untilStill(t, c)
		if rest := events[len(events)-1]; rest.State.Live != LiveReady || restores.Load() != 1 || snapshots.Load() != 0 {
			t.Fatalf("after clean rest = %+v, restores = %d, snapshots = %d", rest, restores.Load(), snapshots.Load())
		}
	})

	t.Run("saved during rest reports LiveFailed and recovers on hover", func(t *testing.T) {
		var restores atomic.Int32
		api := &fakeAssistant{
			restore: func(string, string) (assistant.AppPayload, error) {
				restores.Add(1)
				fresh := chartApp(`{"type":"timeseries","title":"CPU"}`, 1, 2)
				fresh.RelayHandle, fresh.Restorable = "fresh", true
				return fresh, nil
			},
			call: func(handle, _ string) (json.RawMessage, error) {
				if handle == "h" {
					return nil, assistant.ErrGone
				}
				return json.RawMessage(`{}`), nil
			},
		}
		tabs := liveTabs()
		tabs.capture = func(ctx context.Context, f *fakeTab) ([]byte, error) {
			if f.ends.Load() != 0 {
				_, _ = f.tools(ctx, "_dd_wfd", nil)
			}
			return restingCapture(ctx, f)
		}
		var connects atomic.Int32
		c := newTestClient(t, Browser, connectTo(Backend{API: api, FrameURL: testFrameURL}, &connects), tabs)
		app := chartApp(`{"type":"timeseries","title":"CPU"}`, 1, 2)
		app.Restorable = true
		c.Show(1, Request{App: app, ConversationID: "conv", MessageID: "msg"})
		await(t, c, 1, Still)

		first := goLive(t, c, tabs, hover)
		c.Rest(1)
		receive(t, tabs.inputs)
		events := untilStill(t, c)
		still := events[len(events)-1]
		if still.State.Live != LiveFailed || still.Frame != nil || first.closes.Load() != 1 {
			t.Fatalf("after rest expiry = %+v, closes = %d; want LiveFailed preserving frame", still, first.closes.Load())
		}

		second := goLive(t, c, tabs, hover)
		if second == first || restores.Load() != 1 {
			t.Fatalf("reused = %v, restores = %d; want fresh restored tab", second == first, restores.Load())
		}
		c.Rest(1)
		receive(t, tabs.inputs)
		events = untilStill(t, c)
		if rest := events[len(events)-1]; rest.State.Live != LiveReady {
			t.Fatalf("recovered rest = %+v, want LiveReady", rest)
		}
	})

	t.Run("saved expired while parked restores on first hover", func(t *testing.T) {
		var restores atomic.Int32
		api := &fakeAssistant{
			restore: func(string, string) (assistant.AppPayload, error) {
				restores.Add(1)
				fresh := chartApp(`{"type":"timeseries","title":"CPU"}`, 1, 2)
				fresh.RelayHandle, fresh.Restorable = "fresh", true
				return fresh, nil
			},
			call: func(handle, _ string) (json.RawMessage, error) {
				if handle == "h" {
					return nil, assistant.ErrGone
				}
				return json.RawMessage(`{}`), nil
			},
		}
		tabs := liveTabs()
		var connects atomic.Int32
		c := newTestClient(t, Browser, connectTo(Backend{API: api, FrameURL: testFrameURL}, &connects), tabs)
		app := chartApp(`{"type":"timeseries","title":"CPU"}`, 1, 2)
		app.Restorable = true
		c.Show(1, Request{App: app, ConversationID: "conv", MessageID: "msg"})
		await(t, c, 1, Still)

		parked := tabs.tabs()[0]
		if _, err := parked.tools(t.Context(), "_dd_wfd", nil); !errors.Is(err, assistant.ErrGone) {
			t.Fatalf("tool call = %v, want ErrGone", err)
		}
		restored := goLive(t, c, tabs, hover)
		if restored == parked || parked.closes.Load() != 1 || restores.Load() != 1 {
			t.Fatalf("parked closes = %d, restores = %d; want immediate restore on first hover", parked.closes.Load(), restores.Load())
		}
		c.Rest(1)
		receive(t, tabs.inputs)
		events := untilStill(t, c)
		if rest := events[len(events)-1]; rest.State.Live != LiveReady || restored.closes.Load() != 0 {
			t.Fatalf("after clean rest = %+v, closes = %d", rest, restored.closes.Load())
		}
	})

	t.Run("shared relay expiry notifies evicted and parked Still siblings", func(t *testing.T) {
		api := &fakeAssistant{
			call: func(_, _ string) (json.RawMessage, error) { return nil, assistant.ErrGone },
		}
		tabs := liveTabs()
		var connects atomic.Int32
		c := newTestClient(t, Browser, connectTo(Backend{API: api, FrameURL: testFrameURL}, &connects), tabs)
		shared := chartApp(`{"type":"timeseries","title":"CPU"}`, 1, 2)
		c.Show(1, Request{App: shared})
		await(t, c, 1, Still)
		// Open maxTabs more views so view 1's parked tab is evicted while
		// view maxTabs keeps a parked tab sharing the same relay handle.
		for id := ViewID(2); id <= maxTabs+1; id++ {
			app := chartApp(`{"type":"timeseries","title":"Other"}`, 1, 2)
			if id == maxTabs || id == maxTabs+1 {
				app = shared
			} else {
				app.RelayHandle = "other"
			}
			c.Show(id, Request{App: app})
			await(t, c, id, Still)
		}
		opened := tabs.tabs()
		opened[0].waitClosed(t)
		parkedSibling := opened[maxTabs-1]

		// Expire the shared relay on view maxTabs+1 while live.
		c.Pointer(maxTabs+1, hover)
		tab := receive(t, tabs.streams)
		tab.frames <- liveFrame{data: opaque(4)}
		for {
			ev := receive(t, c.Events())
			if ev.View == maxTabs+1 && ev.State.Phase == Live && ev.Frame != nil {
				break
			}
		}
		receive(t, tabs.inputs)
		if _, err := tab.tools(t.Context(), "_dd_wfd", nil); !errors.Is(err, assistant.ErrGone) {
			t.Fatalf("tool call = %v, want ErrGone", err)
		}
		tab.frames <- liveFrame{data: opaque(4)}

		var sawEvicted, sawParked, sawLast bool
		for !sawEvicted || !sawParked || !sawLast {
			ev := receive(t, c.Events())
			switch ev.View {
			case 1:
				if ev.State.Phase == Still && ev.State.Live == LiveUnavailable {
					sawEvicted = true
				}
			case maxTabs:
				if ev.State.Phase == Still && ev.State.Live == LiveUnavailable {
					sawParked = true
				}
			case maxTabs + 1:
				if ev.State.Phase == Still && ev.State.Live == LiveUnavailable {
					sawLast = true
				}
			}
		}
		parkedSibling.waitClosed(t)
	})

	t.Run("input failure while Rest is queued reports LiveFailed", func(t *testing.T) {
		inFlight := make(chan struct{})
		failDispatch := make(chan struct{})
		tabs := liveTabs()
		tabs.dispatch = func(in Input) error {
			if in.Kind == Press {
				close(inFlight)
				<-failDispatch
				return errors.New("cdp input failed")
			}
			return nil
		}
		c := liveClient(t, tabs)
		goLive(t, c, tabs, hover)
		c.Pointer(1, Input{Kind: Press, X: 0.5, Y: 0.5, Button: ButtonLeft})
		receive(t, inFlight)
		c.Rest(1)
		barrier(t, c)
		close(failDispatch)
		events := untilStill(t, c)
		if still := events[len(events)-1]; still.State.Live != LiveFailed {
			t.Fatalf("after input error during Rest = %+v, want LiveFailed", still)
		}
	})
}
