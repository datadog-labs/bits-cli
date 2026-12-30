package viz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/datadog-labs/bits-cli/internal/assistant"
)

// fakeAssistant restores apps, relays tool calls and renders snapshots with
// the test's funcs. They may run on several workers at once.
type fakeAssistant struct {
	restore  func(conversationID, messageID string) (assistant.AppPayload, error)
	call     func(handle, name string) (json.RawMessage, error)
	snapshot func(assistant.SnapshotOptions) ([]byte, error)
}

func (f *fakeAssistant) RestoreApp(_ context.Context, conversationID, messageID string) (assistant.AppPayload, error) {
	if f.restore == nil {
		return assistant.AppPayload{}, errors.New("unexpected restore")
	}
	return f.restore(conversationID, messageID)
}

func (f *fakeAssistant) CallAppTool(_ context.Context, handle, name string, _ json.RawMessage) (json.RawMessage, error) {
	if f.call == nil {
		return json.RawMessage(`{}`), nil
	}
	return f.call(handle, name)
}

func (f *fakeAssistant) RenderSnapshot(_ context.Context, o assistant.SnapshotOptions) ([]byte, error) {
	if f.snapshot == nil {
		return imageBytes(), nil
	}
	return f.snapshot(o)
}

// fakeTab presents apps, captures with its tabs' capture func, and streams
// what the test feeds it.
type fakeTab struct {
	from      *fakeTabs
	theme     Theme
	tools     toolCaller
	capture   func(context.Context, *fakeTab) ([]byte, error)
	presented assistant.AppPayload
	synced    atomic.Int32 // in-place theme changes
	closes    atomic.Int32
	closed    chan struct{}  // closed by the first close
	frames    chan liveFrame // the screencast the test feeds
	links     chan string    // links the app opened
	settled   time.Duration  // before the last stream
	maxWidth  int            // last stream's frame cap
	maxHeight int
	ends      atomic.Int32 // streams ended
}

func (f *fakeTab) present(_ context.Context, app assistant.AppPayload, theme Theme) error {
	f.presented, f.theme = app, theme
	return nil
}

func (f *fakeTab) syncTheme(_ context.Context, theme Theme) error {
	f.theme = theme
	f.synced.Add(1)
	if f.from.themes != nil {
		f.from.themes <- theme
	}
	return nil
}

func (f *fakeTab) snapshot(ctx context.Context, _ time.Duration) ([]byte, error) {
	if f.capture == nil {
		return imageBytes(), nil
	}
	return f.capture(ctx, f)
}

func (f *fakeTab) stream(ctx context.Context, settle time.Duration, maxWidth, maxHeight int) (liveFeed, error) {
	f.settled = settle
	f.maxWidth, f.maxHeight = maxWidth, maxHeight
	if f.from.streams != nil {
		f.from.streams <- f
	}
	if f.from.stream != nil {
		if err := f.from.stream(ctx, f); err != nil {
			return liveFeed{}, err
		}
	}
	return liveFeed{frames: f.frames, links: f.links, done: f.closed}, nil
}

func (f *fakeTab) dispatch(_ context.Context, in Input) error {
	if f.from.inputs != nil {
		f.from.inputs <- in
	}
	if f.from.dispatch != nil {
		return f.from.dispatch(in)
	}
	return nil
}

func (f *fakeTab) endStream(context.Context) error {
	f.ends.Add(1)
	return f.from.endErr
}

func (f *fakeTab) close() {
	if f.closes.Add(1) == 1 {
		close(f.closed)
	}
}

// waitClosed fails unless the tab closes before a guard.
func (f *fakeTab) waitClosed(t *testing.T) {
	t.Helper()
	select {
	case <-f.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("tab not closed")
	}
}

// fakeTabs opens fake tabs, or fails with err. Its tabs stream with stream
// and dispatch with dispatch, when set, and announce each stream on streams
// and each input on inputs.
type fakeTabs struct {
	mu       sync.Mutex
	err      error
	capture  func(context.Context, *fakeTab) ([]byte, error)
	stream   func(context.Context, *fakeTab) error
	dispatch func(Input) error
	endErr   error
	streams  chan *fakeTab
	inputs   chan Input
	themes   chan Theme
	opened   []*fakeTab
	closed   bool // the browser
	early    int  // tabs still open when the browser closed
}

func (f *fakeTabs) open(_, _ context.Context, theme Theme, tools toolCaller) (tab, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	t := &fakeTab{
		from: f, theme: theme, tools: tools, capture: f.capture,
		closed: make(chan struct{}), frames: make(chan liveFrame), links: make(chan string, 1),
	}
	f.opened = append(f.opened, t)
	return t, nil
}

func (f *fakeTabs) close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	for _, t := range f.opened {
		if t.closes.Load() == 0 {
			f.early++
		}
	}
}

func (f *fakeTabs) tabs() []*fakeTab {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.opened)
}

// startWorker runs a worker until the test ends. Each call of the returned
// func runs one task and returns its report.
func startWorker(t *testing.T) func(task) report {
	t.Helper()
	reports := make(chan report)
	w := newWorker(1, context.Background(), reports)
	done := make(chan struct{})
	go func() {
		w.run()
		close(done)
	}()
	t.Cleanup(func() {
		close(w.in)
		<-done
	})
	return func(tk task) report {
		if tk.ctx == nil {
			tk.ctx = context.Background()
		}
		w.in <- tk
		r := <-reports
		if r.from != w {
			t.Fatal("the report names another worker")
		}
		return r
	}
}

func legacyWidgetRequest(t *testing.T, definition string) Request {
	t.Helper()
	var content assistant.Content
	if err := json.Unmarshal([]byte(`{"type":"widget_def","widget_def":`+definition+`}`), &content); err != nil {
		t.Fatal(err)
	}
	return Request{LegacyWidget: content.Widget}
}

// A legacy chart's tab calls tools through direct MCP, and an app's through
// its relay session, whichever tab loaded before.
func TestLegacyAndRelayViewersKeepTheirCallbackRoutes(t *testing.T) {
	const def = `{"type":"timeseries","title":"CPU","time":{"type":"fixed","from":1700000000123,"to":1700000030456}}`
	legacy := legacyWidgetRequest(t, def)
	appCalls, legacyCalls := 0, 0
	api := &fakeAssistant{
		restore: func(string, string) (assistant.AppPayload, error) {
			return assistant.AppPayload{}, &assistant.APIError{StatusCode: 403, Detail: "MCP apps are not enabled"}
		},
		call: func(handle, name string) (json.RawMessage, error) {
			if handle != "h" || name != "_dd_wfd" {
				t.Fatalf("relayed %q via %q", name, handle)
			}
			appCalls++
			return json.RawMessage(`{}`), nil
		},
	}
	direct := func(_ context.Context, name string, input json.RawMessage) (json.RawMessage, error) {
		switch name {
		case "get_widget":
			want := `{"widget_definition":` + def + `,"from_ts":"1700000000","to_ts":"1700000031"}`
			if string(input) != want {
				t.Fatalf("get_widget input = %s, want %s", input, want)
			}
			return json.RawMessage(`{"structuredContent":{"widget_definition":` + def + `}}`), nil
		case "_dd_wfd":
			legacyCalls++
			return json.RawMessage(`{}`), nil
		}
		return nil, errors.New("unexpected legacy call " + name)
	}
	tabs := &fakeTabs{}
	run := startWorker(t)
	ctx := context.Background()
	app := Request{App: assistant.AppPayload{ResourceURI: DatavizURI, Result: json.RawMessage(`{}`), RelayHandle: "h"}}
	saved := Request{App: assistant.AppPayload{ResourceURI: DatavizURI, Restorable: true}, ConversationID: "conv", MessageID: "app"}
	for i, req := range []Request{legacy, legacy, app, saved, legacy} {
		r := run(task{kind: taskLoad, request: req, backend: Backend{API: api, CallLegacyTool: direct}, tabs: tabs})
		if req.CanRestore() {
			if r.outcome != failed || r.reason != "MCP apps are not enabled" {
				t.Fatalf("restore with the app gate off = %+v", r)
			}
			continue
		}
		if r.outcome != shown || r.frame == nil {
			t.Fatalf("load %d = %+v", i, r)
		}
		opened := tabs.tabs()
		if _, err := opened[len(opened)-1].tools(ctx, "_dd_wfd", nil); err != nil {
			t.Fatal(err)
		}
	}
	opened := tabs.tabs()
	if len(opened) != 4 || opened[0].closes.Load() != 1 || opened[1].closes.Load() != 1 || opened[2].closes.Load() != 1 ||
		opened[0].presented.ToolName != "get_widget" || appCalls != 1 || legacyCalls != 3 {
		t.Fatalf("tabs=%d, app callbacks=%d, legacy callbacks=%d", len(opened), appCalls, legacyCalls)
	}
}

// Each way a load ends gives the actor what it needs to show the view or
// fall back: an outcome, the user's reason, and any payload it changed.
func TestLoadOutcomes(t *testing.T) {
	prevDelay := browserRetryDelay
	browserRetryDelay = 0
	t.Cleanup(func() { browserRetryDelay = prevDelay })

	relayed := chartApp(`{"type":"timeseries","title":"CPU"}`, 10, 20)
	saved := relayed
	saved.Restorable = true
	fresh := saved
	fresh.RelayHandle = "fresh"
	unrelayed := relayed
	unrelayed.RelayHandle = ""
	incident := assistant.AppPayload{ResourceURI: DatavizURI, Result: json.RawMessage(`{"_meta":{"datadog/show_ui":{"view_spec":{"view":{"name":"incident_detail"}}}}}`)}
	gone := func(ctx context.Context, f *fakeTab) ([]byte, error) {
		if _, err := f.tools(ctx, "_dd_wfd", nil); err != nil && !errors.Is(err, assistant.ErrGone) {
			t.Fatalf("relay call = %v", err)
		}
		// A frame captures its own error state once the relay expired.
		return imageBytes(), nil
	}
	request := func(app assistant.AppPayload) Request {
		return Request{App: app, ConversationID: "conv", MessageID: "msg"}
	}
	for _, tc := range []struct {
		name     string
		task     task
		openErr  error
		capture  func(context.Context, *fakeTab) ([]byte, error)
		restore  assistant.AppPayload
		snapshot error
		want     report
		tabs     int // tabs opened; each one that did not show is closed
		kept     bool
	}{
		{name: "shown", task: task{request: request(relayed)}, want: report{outcome: shown}, tabs: 1, kept: true},
		{
			name: "browser missing", task: task{request: request(relayed)},
			openErr: &startError{err: os.ErrNotExist}, want: report{outcome: noBrowser},
		},
		{
			name: "browser exited", task: task{request: request(relayed)},
			openErr: &startError{err: errors.New("exit status 1")}, want: report{outcome: retryable, reason: "The browser could not start."},
		},
		{
			name: "timed out", task: task{request: request(relayed)},
			capture: func(context.Context, *fakeTab) ([]byte, error) { return nil, context.DeadlineExceeded },
			want:    report{outcome: retryable, reason: "Visualization timed out."}, tabs: 1,
		},
		{
			name: "unreadable still", task: task{request: request(relayed)},
			capture: func(context.Context, *fakeTab) ([]byte, error) { return []byte("not a png"), nil },
			want:    report{outcome: retryable, reason: "Visualization could not be loaded."}, tabs: 2,
		},
		{name: "unsaved app without relay", task: task{request: request(unrelayed)}, want: report{outcome: unshown}},
		{
			name: "saved app restores", task: task{request: request(assistant.AppPayload{ResourceURI: DatavizURI, Restorable: true})},
			restore: fresh, want: report{outcome: shown, app: &fresh}, tabs: 1, kept: true,
		},
		{
			name: "expired relay restores", task: task{request: request(saved), expired: true},
			restore: fresh, want: report{outcome: shown, app: &fresh}, tabs: 1, kept: true,
		},
		{
			name: "restored without relay", task: task{request: request(assistant.AppPayload{ResourceURI: DatavizURI, Restorable: true})},
			restore: unrelayed, want: report{outcome: unshown, app: &unrelayed},
		},
		{
			name: "restored without result", task: task{request: request(assistant.AppPayload{ResourceURI: DatavizURI, Restorable: true})},
			restore: assistant.AppPayload{ResourceURI: DatavizURI}, want: report{outcome: failed, reason: "Datadog did not return a renderable view."},
		},
		{
			name: "relay gone, saved restores inline", task: task{request: request(saved)}, capture: gone,
			restore: fresh, want: report{outcome: shown, app: &fresh, gone: "h"}, tabs: 2, kept: true,
		},
		{
			name: "relay gone, saved stays gone", task: task{request: request(saved)}, capture: gone,
			restore: saved, want: report{outcome: retryable, reason: expiredReason, app: &saved, gone: "h"}, tabs: 2,
		},
		{
			name: "relay gone, unsaved", task: task{request: request(relayed)}, capture: gone,
			want: report{outcome: unshown, app: &unrelayed, gone: "h"}, tabs: 1,
		},
		{
			name: "legacy chart without direct MCP", task: task{request: legacyWidgetRequest(t, `{"type":"timeseries"}`)},
			want: report{outcome: unshown},
		},
		{
			name: "legacy chart without browser skips direct MCP",
			task: task{
				request: legacyWidgetRequest(t, `{"type":"timeseries"}`),
				backend: Backend{CallLegacyTool: func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
					t.Fatal("legacy MCP called without a browser")
					return nil, nil
				}},
			},
			openErr: &startError{err: os.ErrNotExist}, want: report{outcome: noBrowser},
		},
		{name: "canceled", task: task{ctx: canceledContext(), request: request(relayed)}, want: report{outcome: canceled}, tabs: 1},
		{name: "snapshot", task: task{route: routeSnapshot, request: request(relayed)}, want: report{outcome: shown}},
		{
			name: "snapshots refused", task: task{route: routeSnapshot, request: request(relayed)},
			snapshot: &assistant.APIError{StatusCode: 403}, want: report{outcome: noSnapshots},
		},
		{
			name: "snapshot of a bad widget", task: task{route: routeSnapshot, request: request(relayed)},
			snapshot: &assistant.APIError{StatusCode: 400, Detail: "Unknown widget type: x"}, want: report{outcome: failed, reason: "Unknown widget type: x"},
		},
		{
			name: "snapshot unavailable", task: task{route: routeSnapshot, request: request(relayed)},
			snapshot: &assistant.APIError{StatusCode: 503}, want: report{outcome: retryable, reason: "Visualization could not be loaded."},
		},
		{name: "snapshot without chart", task: task{route: routeSnapshot, request: request(incident)}, want: report{outcome: unshown}},
		{
			name: "snapshot of a saved app", task: task{route: routeSnapshot, request: request(assistant.AppPayload{ResourceURI: DatavizURI, Restorable: true})},
			restore: fresh, want: report{outcome: shown, app: &fresh},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			restores := 0
			snapshots := 0
			api := &fakeAssistant{
				restore: func(conversationID, messageID string) (assistant.AppPayload, error) {
					if conversationID != "conv" || messageID != "msg" {
						t.Fatalf("restored %s/%s", conversationID, messageID)
					}
					restores++
					return tc.restore, nil
				},
				call: func(handle, _ string) (json.RawMessage, error) {
					if handle == "h" {
						return nil, assistant.ErrGone
					}
					return json.RawMessage(`{}`), nil
				},
				snapshot: func(assistant.SnapshotOptions) ([]byte, error) {
					snapshots++
					if tc.snapshot != nil {
						return nil, tc.snapshot
					}
					return imageBytes(), nil
				},
			}
			tabs := &fakeTabs{err: tc.openErr, capture: tc.capture}
			tc.task.kind, tc.task.backend.API, tc.task.tabs = taskLoad, api, tabs
			got := startWorker(t)(tc.task)
			if got.outcome != tc.want.outcome || got.reason != tc.want.reason || got.gone != tc.want.gone || (got.frame != nil) != (tc.want.outcome == shown) {
				t.Errorf("report = %+v, want %+v", got, tc.want)
			}
			if (got.app == nil) != (tc.want.app == nil) || got.app != nil && fmt.Sprint(*got.app) != fmt.Sprint(*tc.want.app) {
				t.Errorf("app = %+v, want %+v", got.app, tc.want.app)
			}
			if want := tc.restore.ResourceURI != ""; (restores == 1) != want {
				t.Errorf("restores = %d", restores)
			}
			if tc.task.route == routeSnapshot && tc.want.outcome != unshown && snapshots != 1 {
				t.Errorf("snapshots = %d, want 1", snapshots)
			}
			opened := tabs.tabs()
			if len(opened) != tc.tabs {
				t.Fatalf("opened %d tabs, want %d", len(opened), tc.tabs)
			}
			for i, tab := range opened {
				wantClosed := !tc.kept || i < len(opened)-1
				if closed := tab.closes.Load() == 1; closed != wantClosed {
					t.Errorf("tab %d closed = %v (want %v) after %s", i, closed, wantClosed, tc.name)
				}
			}
		})
	}
}

func canceledContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// loadBrowser retries once inline on fast transient errors and skips retries on
// permanent errors, DeadlineExceeded, and Retry-After longer than the inline
// delay; sleepContext stops immediately on cancellation.
func TestLoadBrowserRetryPolicy(t *testing.T) {
	if sleepContext(canceledContext(), time.Hour) {
		t.Fatal("sleepContext returned true for a canceled context")
	}

	relayed := chartApp(`{"type":"timeseries","title":"CPU"}`, 10, 20)
	savedEmpty := Request{App: assistant.AppPayload{ResourceURI: DatavizURI, Restorable: true}, ConversationID: "conv", MessageID: "msg"}

	for _, tc := range []struct {
		name         string
		delay        time.Duration
		req          Request
		restoreErr   error
		captureErr   func(attempt int) error
		wantOutcome  outcome
		wantAttempts int
		wantRestores int
	}{
		{
			name: "transient error recovers on second try",
			req:  Request{App: relayed},
			captureErr: func(attempt int) error {
				if attempt == 1 {
					return errors.New("temporary glitch")
				}
				return nil
			},
			wantOutcome:  shown,
			wantAttempts: 2,
		},
		{
			name:         "permanent error does not retry",
			req:          Request{App: relayed},
			captureErr:   func(int) error { return &outcomeError{outcome: failed, reason: "Broken chart."} },
			wantOutcome:  failed,
			wantAttempts: 1,
		},
		{
			name:         "timeout does not retry",
			req:          Request{App: relayed},
			captureErr:   func(int) error { return context.DeadlineExceeded },
			wantOutcome:  retryable,
			wantAttempts: 1,
		},
		{
			name:         "long Retry-After does not retry",
			delay:        time.Second,
			req:          savedEmpty,
			restoreErr:   &assistant.APIError{StatusCode: 429, RetryAfter: 5 * time.Second},
			wantOutcome:  retryable,
			wantRestores: 1,
		},
		{
			name:         "short Retry-After retries once",
			delay:        0,
			req:          savedEmpty,
			restoreErr:   &assistant.APIError{StatusCode: 503},
			wantOutcome:  retryable,
			wantRestores: 2,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prev := browserRetryDelay
			browserRetryDelay = tc.delay
			t.Cleanup(func() { browserRetryDelay = prev })

			var attempts, restores int
			api := &fakeAssistant{
				restore: func(string, string) (assistant.AppPayload, error) {
					restores++
					return assistant.AppPayload{}, tc.restoreErr
				},
			}
			tabs := &fakeTabs{capture: func(context.Context, *fakeTab) ([]byte, error) {
				attempts++
				if tc.captureErr != nil {
					if err := tc.captureErr(attempts); err != nil {
						return nil, err
					}
				}
				return imageBytes(), nil
			}}
			got := startWorker(t)(task{kind: taskLoad, route: routeBrowser, request: tc.req, backend: Backend{API: api}, tabs: tabs})
			if got.outcome != tc.wantOutcome {
				t.Fatalf("outcome = %v, want %v (report = %+v)", got.outcome, tc.wantOutcome, got)
			}
			if attempts != tc.wantAttempts || restores != tc.wantRestores {
				t.Fatalf("attempts = %d (want %d), restores = %d (want %d)", attempts, tc.wantAttempts, restores, tc.wantRestores)
			}
		})
	}
}

// A refused restore keeps the server's reason, since retrying cannot help;
// other failures may pass later.
func TestRestoreFailureKeepsServerReason(t *testing.T) {
	for _, tc := range []struct {
		err     error
		outcome outcome
		reason  string
	}{
		{&assistant.APIError{StatusCode: 410, Detail: "Original application call is unavailable"}, failed, "Original application call is unavailable"},
		{&assistant.APIError{StatusCode: 403, Title: "Forbidden"}, failed, "Forbidden"},
		{&assistant.APIError{StatusCode: 404}, failed, "This view can no longer be opened."},
		{&assistant.APIError{StatusCode: 503, Detail: "Try later"}, retryable, "Visualization could not be loaded."},
		{errors.New("connection reset"), retryable, "Visualization could not be loaded."},
	} {
		o, reason := classify(restoreError(tc.err))
		if o != tc.outcome || reason != tc.reason {
			t.Errorf("%v: %v %q, want %v %q", tc.err, o, reason, tc.outcome, tc.reason)
		}
	}
}
