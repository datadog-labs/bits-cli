package viz

import (
	"bytes"
	"cmp"
	"context"
	"image/png"
	"log/slog"
	"time"

	"github.com/datadog-labs/bits-cli/internal/assistant"
)

// Input is a pointer event at a fraction of the painted frame's width and
// height. Button is the one pressed or released: the session knows which one
// a move drags.
type Input struct {
	Kind   InputKind
	X, Y   float64 // fractions of the painted frame, clamped to [0,1] by the caller
	Button MouseButton
}

type InputKind uint8

const (
	Move InputKind = iota
	Press
	Release
)

type MouseButton uint8

const (
	ButtonNone MouseButton = iota
	ButtonLeft
	ButtonMiddle
	ButtonRight
)

const (
	// liveStartTimeout bounds starting a session: restore, tab, app and
	// stream.
	liveStartTimeout = 45 * time.Second
	// liveSettle is how long a new tab's frame stays quiet before it streams,
	// so its loading state never replaces the still, and a resting tab's
	// before its still, since a click may still be loading data.
	liveSettle      = 250 * time.Millisecond
	liveCallTimeout = 2 * time.Second
)

// liveLinkGrace keeps a resting session's tab for the link its last click
// opens: the app asks for it asynchronously.
var liveLinkGrace = 300 * time.Millisecond

// liveFrame is one screencast PNG and the 2x viewport dimensions it came from,
// or zero when the frame carries only its encoded pixel size.
type liveFrame struct {
	data          []byte
	width, height int
}

// liveFeed is what a streaming tab sends its worker.
type liveFeed struct {
	frames <-chan liveFrame // the latest screencast frame
	links  <-chan string    // a trusted link the user clicked
	done   <-chan struct{}  // closed once the tab exited
}

// session is one live stream, which its worker owns.
type session struct {
	ctx     context.Context // ends with Drop or Close
	tab     tab
	feed    liveFeed
	move    *Input      // the latest move, not dispatched yet
	held    MouseButton // pressed in the chart and not released yet
	shown   bool        // the reader took a frame, so input reaches what the user sees
	theme   *Theme      // the last theme syncTheme applied during this live session
	clicked time.Time   // when the last click whose link has yet to come ended
}

// live streams the view's tab until taskRest, Drop or Close, or until the
// tab can no longer stream. Its first report ends taskLive.
func (w *worker) live(t task) {
	feed, r := w.startLive(t)
	if w.done(t, r).outcome != shown {
		return
	}
	s := &session{ctx: t.ctx, tab: w.tab, feed: feed}
	// Before the user sees the live chart, only a move is kept.
	if err := s.handle(t.input); err != nil {
		w.end(failed)
		return
	}
	w.stream(s)
}

// startLive streams the view's parked tab, or presents its app in a new one,
// which settles first. An expired saved relay restores once immediately before
// reporting failure.
func (w *worker) startLive(t task) (liveFeed, report) {
	ctx, cancel := context.WithTimeout(t.ctx, liveStartTimeout)
	defer cancel()
	var (
		restored *assistant.AppPayload
		expired  string
	)
	for {
		app := t.request.App
		var settle time.Duration
		var err error
		if w.tab == nil {
			var r *assistant.AppPayload
			app, r, err = w.present(ctx, t)
			if r != nil {
				restored = r
			}
			settle = liveSettle
		}
		var feed liveFeed
		if err == nil && !w.gone.Load() {
			feed, err = w.tab.stream(ctx, settle, t.maxWidth, t.maxHeight)
		}
		if w.gone.Load() {
			if restored == nil && !t.expired && t.request.CanRestore() && ctx.Err() == nil {
				expired = w.relay
				w.closeTab()
				t.expired = true
				continue
			}
			rep := w.expired(t.request, app, restored)
			rep.gone = cmp.Or(rep.gone, expired)
			return liveFeed{}, rep
		}
		if err != nil {
			w.closeTab()
			rep := reportError(err, restored)
			rep.gone = expired
			return liveFeed{}, rep
		}
		return feed, report{outcome: shown, app: restored, gone: expired}
	}
}

// stream forwards the actor's tasks to the tab and the tab's frames and links
// to the actor.
func (w *worker) stream(s *session) {
	for {
		var t task
		var ok bool
		// Input goes first: no frame overtakes the input sent before it.
		select {
		case t, ok = <-w.in:
		default:
			select {
			case t, ok = <-w.in:
			case lf := <-s.feed.frames:
				if w.gone.Load() {
					w.end(failed)
					return
				}
				w.frame(s, lf)
				continue
			case link := <-s.feed.links:
				w.link(s, link)
				continue
			case <-s.feed.done:
				slog.Debug("live view tab exited")
				w.end(failed)
				return
			case <-s.ctx.Done():
				w.end(canceled)
				return
			}
		}
		if !ok {
			return // dropped: run closes the tab
		}
		if t.kind == taskRest {
			w.rest(s)
			return
		}
		err := s.do(t)
		w.reports <- report{from: w, kind: reportDone, task: t.kind}
		if err != nil {
			slog.Debug("live view input failed", "error", err)
			w.end(failed)
			return
		}
	}
}

// link forwards the link a click opened. One click opens at most one.
func (w *worker) link(s *session, link string) {
	s.clicked = time.Time{}
	w.reports <- report{from: w, kind: reportLink, link: link}
}

// end closes the tab of a session that cannot go on, and tells the actor.
func (w *worker) end(o outcome) {
	var gone string
	if w.gone.Load() {
		gone = w.relay
	}
	w.closeTab()
	w.reports <- report{from: w, kind: reportEnded, outcome: o, gone: gone}
}

// frame forwards a screencast PNG. A new tab paints nothing until its chart
// mounts: until the user sees a frame, blank ones keep the still.
func (w *worker) frame(s *session, lf liveFrame) {
	f, err := sizedPNG(lf.data, true)
	if err != nil {
		slog.Debug("live view frame", "error", err)
		return
	}
	if lf.width > 0 && lf.height > 0 {
		f = f.WithLayoutSize(lf.width, lf.height)
	}
	if !s.shown {
		blank, err := transparentPNG(lf.data)
		if err != nil {
			slog.Debug("live view frame", "error", err)
			return
		}
		if blank {
			return
		}
	}
	w.reports <- report{from: w, kind: reportFrame, frame: f, theme: s.theme}
}

// rest parks a tab that streamed cleanly, and closes any other: a button
// still held would drag in the next session, and releasing it here would
// click where the user dragged away to cancel. Its report's frame, if any,
// is the chart at rest.
//
// NOTE: when a live session ends without a replacement still (held button,
// unseen rest race, or capture failure), the last live frame remains on screen
// until the next hover or redraw rather than reverting to a stale pre-session
// still.
func (w *worker) rest(s *session) {
	r := report{from: w, kind: reportDone, task: taskRest, outcome: shown}
	if s.held == ButtonNone {
		r.frame, r.parked = w.still(s)
		if r.frame != nil {
			r.theme = s.theme
		}
		if !r.parked {
			r.outcome = failed
		}
	}
	if w.gone.Load() {
		r.outcome, r.gone, r.frame, r.theme, r.parked = failed, w.relay, nil, nil, false
	}
	if !r.parked {
		w.closeTab()
	}
	w.reports <- r
}

// awaitLink forwards the link the last click opens, waiting up to
// liveLinkGrace after the click. It reports false once the tab or session
// ended.
func (w *worker) awaitLink(s *session) bool {
	select {
	case link := <-s.feed.links:
		w.link(s, link)
		return true
	default:
	}
	if s.clicked.IsZero() {
		return true
	}
	timer := time.NewTimer(max(liveLinkGrace-time.Since(s.clicked), 0))
	defer timer.Stop()
	select {
	case link := <-s.feed.links:
		w.link(s, link)
	case <-timer.C:
	case <-s.feed.done:
		return false
	case <-s.ctx.Done():
		return false
	}
	return true
}

// still moves the pointer off the chart, forwards the link the last click
// opens, and stops streaming. Once the user saw the tab, it captures the
// chart at rest: what the user changed, without what the pointer hovered. It
// reports false if the tab could not stop.
//
// NOTE: Chromium drops a move outside the viewport, so the pointer rests in
// its top-left corner: an app that hovers something there shows it at rest. A
// capture that fails, as for data still loading after liveCallTimeout, leaves
// the last live frame in its place.
func (w *worker) still(s *session) (*Snapshot, bool) {
	if s.shown {
		if err := s.tab.dispatch(s.ctx, Input{Kind: Move}); err != nil {
			slog.Debug("live view did not rest", "error", err)
			return nil, false
		}
	}
	// endStream takes back what the last click authorizes.
	if !w.awaitLink(s) {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(s.ctx, liveCallTimeout)
	defer cancel()
	if err := s.tab.endStream(ctx); err != nil {
		slog.Debug("live view did not stop", "error", err)
		return nil, false
	}
	if !s.shown && s.theme == nil {
		// No input or theme change reached the tab: its live frames show it at rest.
		return nil, true
	}
	data, err := s.tab.snapshot(ctx, liveSettle)
	var rest *Snapshot
	if err == nil {
		rest, err = sizedPNG(data, true)
	}
	if err != nil {
		slog.Debug("live view did not rest", "error", err)
	}
	return rest, true
}

// do runs one of the actor's tasks on the streaming tab.
func (s *session) do(t task) error {
	switch t.kind {
	case taskInput:
		if err := s.handle(t.input); err != nil {
			return err
		}
		return s.dispatchMove()
	case taskShown:
		s.shown = true
		return s.dispatchMove()
	case taskTheme:
		ctx, cancel := context.WithTimeout(s.ctx, liveCallTimeout)
		defer cancel()
		if err := s.tab.syncTheme(ctx, t.request.Theme); err != nil {
			return err
		}
		theme := t.request.Theme
		s.theme = &theme
		return nil
	case taskLoad, taskEvict, taskLive, taskRest:
		// The actor sends no load or eviction while the view streams, and
		// stream ends on taskRest.
	}
	return nil
}

// handle dispatches a click as it comes, after the move before it, and keeps
// a move for dispatchMove.
func (s *session) handle(in Input) error {
	switch in.Kind {
	case Move:
		in.Button = s.held
		s.move = &in
		return nil
	case Press:
		// Before the user sees the live chart, a click would land blind.
		if !s.shown || in.Button == ButtonNone || s.held != ButtonNone {
			return nil
		}
		s.held = in.Button
	case Release:
		// Its press was outside the chart, or before the chart went live.
		if in.Button == ButtonNone || in.Button != s.held {
			return nil
		}
		s.held = ButtonNone
	}
	if err := s.dispatchMove(); err != nil {
		return err
	}
	if err := s.tab.dispatch(s.ctx, in); err != nil {
		return err
	}
	if in.Kind == Release && in.Button == ButtonLeft {
		s.clicked = time.Now()
	}
	return nil
}

// dispatchMove sends the latest move once the user sees the live chart.
func (s *session) dispatchMove() error {
	if s.move == nil || !s.shown {
		return nil
	}
	move := *s.move
	s.move = nil
	return s.tab.dispatch(s.ctx, move)
}

// transparentPNG reports whether every pixel of the image is fully
// transparent, as a tab is before its chart paints.
func transparentPNG(data []byte) (bool, error) {
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return false, err
	}
	b := img.Bounds()
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			if _, _, _, a := img.At(x, y).RGBA(); a != 0 {
				return false, nil
			}
		}
	}
	return true, nil
}
