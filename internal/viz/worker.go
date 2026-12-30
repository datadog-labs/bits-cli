package viz

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync/atomic"
	"time"

	"github.com/datadog-labs/bits-cli/internal/assistant"
)

const (
	// browserLoadTimeout bounds a local still: restore, tab, app and capture.
	browserLoadTimeout = 90 * time.Second
	// snapshotTimeout bounds a Datadog snapshot. It counts from the load's
	// slot, so a queued snapshot does not time out.
	snapshotTimeout = 2 * time.Minute
	// browserRetryMaxElapsed caps when a transient loadBrowser error is still
	// fresh enough for one inline retry inside browserLoadTimeout.
	browserRetryMaxElapsed = 15 * time.Second
)

// browserRetryDelay is the pause before a single inline loadBrowser retry;
// tests zero it.
var browserRetryDelay = time.Second

// Reasons a view shows when it fails.
const (
	cannotShow    = "This view can't be shown here."
	expiredReason = "The visualization session expired."
)

// tab is one browser tab hosting a view's app; *cdpTab implements it.
type tab interface {
	present(ctx context.Context, app assistant.AppPayload, theme Theme) error
	syncTheme(ctx context.Context, theme Theme) error
	snapshot(ctx context.Context, settle time.Duration) ([]byte, error)
	// stream screencasts the tab, once its frame was quiet for settle, until
	// endStream, capping frames to maxWidth x maxHeight pixels (0 = full 2x).
	stream(ctx context.Context, settle time.Duration, maxWidth, maxHeight int) (liveFeed, error)
	dispatch(ctx context.Context, in Input) error
	endStream(ctx context.Context) error
	close()
}

// browserTabs opens views' tabs in one browser, until close; *chromium
// implements it.
type browserTabs interface {
	open(lifetime, startup context.Context, theme Theme, tools toolCaller) (tab, error)
	close()
}

// outcome is how a worker's task ended; the actor turns it into a Phase or a
// fallback.
type outcome uint8

const (
	shown       outcome = iota // the report's frame is the view's new still
	canceled                   // Drop, Close, or Rest while starting interrupted the task
	failed                     // reason says why; retrying will not help
	retryable                  // reason says why; it may pass later
	noBrowser                  // Chromium cannot run here
	noSnapshots                // Datadog refused to create snapshots
	unshown                    // this route cannot show the view
)

// outcomeError ends a task with a known outcome.
type outcomeError struct {
	outcome outcome
	reason  string
}

func (e *outcomeError) Error() string { return cmp.Or(e.reason, "visualization not shown") }

var errUnshown = &outcomeError{outcome: unshown}

// classify turns a task's error into its outcome.
func classify(err error) (outcome, string) {
	var known *outcomeError
	var start *startError
	switch {
	case errors.As(err, &known):
		return known.outcome, known.reason
	case errors.Is(err, context.Canceled):
		return canceled, ""
	case errors.Is(err, context.DeadlineExceeded):
		return retryable, "Visualization timed out."
	case browserCannotRun(err):
		return noBrowser, ""
	case errors.As(err, &start):
		return retryable, "The browser could not start."
	}
	return retryable, "Visualization could not be loaded."
}

// route is what draws a view's still.
type route uint8

const (
	routeBrowser  route = iota // the app in a local Chromium tab
	routeSnapshot              // a Datadog snapshot of its chart
)

type taskKind uint8

const (
	taskLoad  taskKind = iota // draw a still on route, from a new tab
	taskTheme                 // redraw the tab's still in request.Theme, or switch a live tab to it
	taskEvict                 // close the tab
	taskLive                  // stream the tab, until taskRest
	taskInput                 // dispatch input to the live tab
	taskShown                 // the reader took a live frame: input reaches what the user sees
	taskRest                  // end the live session and park the tab
)

// task is one job for a view's worker.
type task struct {
	kind      taskKind
	ctx       context.Context // Drop and Close cancel it; Rest too while taskLive starts
	route     route
	request   Request // the payload to show, and the theme to draw it in
	expired   bool    // the app's relay answered gone
	backend   Backend
	tabs      browserTabs // routeBrowser and taskLive
	input     Input       // taskInput, and the pointer that started taskLive
	maxWidth  int         // taskLive: screencast pixel cap, 0 = full 2x
	maxHeight int
}

type reportKind uint8

const (
	reportDone  reportKind = iota // a task ended: the worker takes the next
	reportFrame                   // a live frame
	reportLink                    // a link the user clicked in the live tab
	reportEnded                   // the live session ended on its own and closed its tab
)

// report ends a task, or tells of the live session between tasks.
type report struct {
	from    *worker
	kind    reportKind
	task    taskKind // reportDone: the task that ended
	outcome outcome
	reason  string
	frame   *Snapshot             // shown: the view's new still; reportFrame: the live frame
	theme   *Theme                // live frame or rest still: the theme syncTheme applied, if any
	link    string                // reportLink
	parked  bool                  // taskRest: the tab stays, rather than closed
	app     *assistant.AppPayload // a payload a restore or relay expiry changed
	gone    string                // a relay handle the server reported gone
}

// worker runs one view's tasks off the actor, one at a time, and owns its
// tab. Closing in ends it, and it closes the tab.
type worker struct {
	id       ViewID
	in       chan task       // one task per report: sends never block
	reports  chan<- report   // the actor's
	lifetime context.Context // tabs live until the client closes
	tab      tab             // nil without a tab
	relay    string          // the relay handle the tab's tools use; "" for direct MCP
	gone     atomic.Bool     // the relay answered gone, as the tab's tool calls set
}

func newWorker(id ViewID, lifetime context.Context, reports chan<- report) *worker {
	return &worker{id: id, in: make(chan task, 1), reports: reports, lifetime: lifetime}
}

func (w *worker) run() {
	defer w.closeTab()
	for t := range w.in {
		if t.kind == taskLive {
			w.live(t)
			continue
		}
		w.done(t, w.do(t))
	}
}

// done reports t ended with r, or canceled, and returns what it reported.
func (w *worker) done(t task, r report) report {
	if t.ctx.Err() != nil {
		w.closeTab()
		r = report{outcome: canceled}
	}
	r.from, r.kind, r.task = w, reportDone, t.kind
	w.reports <- r
	return r
}

func (w *worker) do(t task) report {
	switch t.kind {
	case taskLoad:
		w.closeTab()
		if t.route == routeSnapshot {
			return w.loadSnapshot(t)
		}
		return w.loadBrowser(t)
	case taskTheme:
		if w.tab == nil {
			// A live session that ended on its own closed the tab before
			// the theme reached it.
			return report{outcome: canceled}
		}
		return w.theme(t)
	case taskEvict:
		w.closeTab()
	case taskLive, taskInput, taskShown, taskRest:
		// run streams on taskLive; the others reach a session that ended on
		// its own.
	}
	return report{}
}

// theme switches the app's theme in place, which keeps its state, and
// captures it. A tab that fails is closed.
func (w *worker) theme(t task) report {
	ctx, cancel := context.WithTimeout(t.ctx, browserLoadTimeout)
	defer cancel()
	err := w.tab.syncTheme(ctx, t.request.Theme)
	var data []byte
	if err == nil {
		data, err = w.tab.snapshot(ctx, themeSettle)
	}
	if w.gone.Load() {
		return w.expired(t.request, t.request.App, nil)
	}
	var frame *Snapshot
	if err == nil {
		frame, err = sizedPNG(data, true)
	}
	if err != nil {
		w.closeTab()
		return reportError(err, nil)
	}
	return report{outcome: shown, frame: frame}
}

func (w *worker) closeTab() {
	if w.tab == nil {
		return
	}
	w.tab.close() // waits for the tab's tool calls
	w.tab, w.relay = nil, ""
	w.gone.Store(false)
}

// loadBrowser shows the app in a new tab and captures it. An expired saved
// relay restores once immediately; a fast transient failure retries once
// inline within browserLoadTimeout. A tab that showed nothing is closed.
func (w *worker) loadBrowser(t task) report {
	ctx, cancel := context.WithTimeout(t.ctx, browserLoadTimeout)
	defer cancel()
	started := time.Now()
	var (
		restored *assistant.AppPayload
		expired  string
		retried  bool
	)
	for {
		app, r, err := w.present(ctx, t)
		if r != nil {
			restored = r
			t.request.App = *r
			t.expired = false
		}
		var data []byte
		if err == nil && !w.gone.Load() {
			data, err = w.tab.snapshot(ctx, snapshotSettleDelay)
		}
		if w.gone.Load() {
			// A frame can draw its own error once the relay expired.
			if restored == nil && !t.expired && t.request.CanRestore() && ctx.Err() == nil {
				expired = w.relay
				w.closeTab()
				t.expired = true
				continue
			}
			rep := w.expired(t.request, app, restored)
			rep.gone = cmp.Or(rep.gone, expired)
			return rep
		}
		var frame *Snapshot
		if err == nil {
			frame, err = sizedPNG(data, true)
		}
		if err == nil {
			return report{outcome: shown, frame: frame, app: restored, gone: expired}
		}
		w.closeTab()
		if !retried && canRetryBrowser(err, started) && sleepContext(ctx, browserRetryDelay) {
			retried = true
			continue
		}
		rep := reportError(err, restored)
		rep.gone = expired
		return rep
	}
}

func canRetryBrowser(err error, started time.Time) bool {
	if o, _ := classify(err); o != retryable {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || time.Since(started) >= browserRetryMaxElapsed {
		return false
	}
	var api *assistant.APIError
	if errors.As(err, &api) && api.RetryAfter > browserRetryDelay {
		return false
	}
	return true
}

// sleepContext waits d unless ctx ends first, reporting whether it completed.
func sleepContext(ctx context.Context, d time.Duration) bool {
	if ctx.Err() != nil {
		return false
	}
	if d <= 0 {
		return true
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// present shows t's app in a new tab: the app it presents, and the payload a
// restore changed.
func (w *worker) present(ctx context.Context, t task) (assistant.AppPayload, *assistant.AppPayload, error) {
	var (
		app      assistant.AppPayload
		restored *assistant.AppPayload
		tools    toolCaller
		err      error
	)
	if t.request.LegacyWidget != nil {
		if t.backend.CallLegacyTool == nil {
			return app, nil, errUnshown
		}
		tools = t.backend.CallLegacyTool
	} else {
		app, restored, tools, err = w.prepare(ctx, t)
		if err != nil {
			return app, restored, err
		}
	}
	opened, err := t.tabs.open(w.lifetime, ctx, t.request.Theme, tools)
	if err != nil {
		return app, restored, err
	}
	w.tab, w.relay = opened, app.RelayHandle
	if t.request.LegacyWidget != nil {
		app, err = fetchLegacyWidget(ctx, t.backend.CallLegacyTool, t.request.LegacyWidget)
		if err != nil {
			return app, nil, err
		}
	}
	return app, restored, opened.present(ctx, app, t.request.Theme)
}

// prepare finds the app to present and the route of its tool calls through its
// relay session, restoring a saved app that has none.
func (w *worker) prepare(ctx context.Context, t task) (app assistant.AppPayload, restored *assistant.AppPayload, tools toolCaller, err error) {
	r := t.request
	app = r.App
	if len(app.Result) == 0 || app.RelayHandle == "" || t.expired {
		if !r.CanRestore() {
			return app, nil, nil, errUnshown
		}
		if app, err = restoreApp(ctx, t.backend.API, r); err != nil {
			return app, nil, nil, err
		}
		restored = &app
		if app.RelayHandle == "" {
			return app, restored, nil, errUnshown
		}
	}
	return app, restored, w.relayTools(t.backend.API, app.RelayHandle), nil
}

// relayTools sends the tab's tool calls through the app's relay session, and
// notes when the server reports it gone.
func (w *worker) relayTools(api API, handle string) toolCaller {
	return func(ctx context.Context, name string, arguments json.RawMessage) (json.RawMessage, error) {
		result, err := api.CallAppTool(ctx, handle, name, arguments)
		if errors.Is(err, assistant.ErrGone) {
			w.gone.Store(true)
		}
		return result, err
	}
}

// expired closes the tab of an app whose relay the server reported gone. A
// saved app may restore a new session; another loses only its relay, so a
// snapshot of its chart can stand in.
func (w *worker) expired(r Request, app assistant.AppPayload, restored *assistant.AppPayload) report {
	gone := w.relay
	w.closeTab()
	if r.CanRestore() {
		return report{outcome: retryable, reason: expiredReason, app: restored, gone: gone}
	}
	app.RelayHandle = ""
	return report{outcome: unshown, app: &app, gone: gone}
}

// loadSnapshot renders the view's chart as a Datadog snapshot, restoring a
// saved app first to find it.
//
// NOTE: snapshot creation (POST /api/v2/snapshot) is not auto-retried here
// because it has no idempotency key and creates 30-day resources;
// assistant.Client.do already retries idempotent GET polling on the view URL
// with Retry-After.
func (w *worker) loadSnapshot(t task) report {
	ctx, cancel := context.WithTimeout(t.ctx, snapshotTimeout)
	defer cancel()
	r := t.request
	var chart *assistant.Chart
	var restored *assistant.AppPayload
	if r.LegacyWidget != nil {
		chart = r.LegacyWidget.Chart(time.Now())
	} else {
		chart = r.App.Summary().Chart
		if len(r.App.Result) == 0 && r.CanRestore() {
			app, err := restoreApp(ctx, t.backend.API, r)
			if err != nil {
				return reportError(err, nil)
			}
			restored = &app
			chart = cmp.Or(app.Summary().Chart, chart)
		}
	}
	if chart == nil {
		return report{outcome: unshown, app: restored}
	}
	data, err := renderSnapshot(ctx, t.backend.API, *chart, t.request.Theme.Dark)
	if err != nil {
		return reportError(err, restored)
	}
	frame, err := NewSnapshot(data, false)
	if err != nil {
		return report{outcome: retryable, reason: "Datadog returned an unreadable image.", app: restored}
	}
	return report{outcome: shown, frame: frame, app: restored}
}

func reportError(err error, restored *assistant.AppPayload) report {
	o, reason := classify(err)
	return report{outcome: o, reason: reason, app: restored}
}

// restoreApp reopens a saved app with a new relay session.
func restoreApp(ctx context.Context, api API, r Request) (assistant.AppPayload, error) {
	app, err := api.RestoreApp(ctx, r.ConversationID, r.MessageID)
	if err != nil {
		return assistant.AppPayload{}, restoreError(err)
	}
	if app.ResourceURI != DatavizURI || len(app.Result) == 0 {
		return assistant.AppPayload{}, &outcomeError{outcome: failed, reason: "Datadog did not return a renderable view."}
	}
	return app, nil
}

// restoreError keeps the server's reason when it refuses: the view is gone,
// or this login may no longer see its data.
func restoreError(err error) error {
	refused := []error{assistant.ErrForbidden, assistant.ErrNotFound, assistant.ErrConflict, assistant.ErrGone, assistant.ErrBadRequest}
	var api *assistant.APIError
	if errors.As(err, &api) && slices.ContainsFunc(refused, func(e error) bool { return errors.Is(err, e) }) {
		return &outcomeError{outcome: failed, reason: cmp.Or(api.Detail, api.Title, "This view can no longer be opened.")}
	}
	return err
}
