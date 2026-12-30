package viz

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"
)

const (
	// NOTE: maxTabs is a soft memory cap; evicted or dropped tabs close
	// asynchronously on their worker, so Chromium may briefly hold an extra
	// closing tab.
	maxTabs          = 8 // parked tabs make returning views instant
	maxBrowserLoads  = 2
	maxSnapshotLoads = 4
	commandBuffer    = 256
	maxQueuedInputs  = 64
)

// A view that needs a tab while maxTabs are open finds a parked one to evict:
// the other browser loads, and at most two live views, the one under the
// pointer and one resting, pin the rest.
const _ = uint(maxTabs - maxBrowserLoads - 2)

// maxLoads bounds the loads in flight on each route.
var maxLoads = [...]int{routeBrowser: maxBrowserLoads, routeSnapshot: maxSnapshotLoads}

// connectRetryDelay is the pause before a single Connect retry; tests zero it.
var connectRetryDelay = time.Second

// Client shows views. Its methods are safe from any goroutine, return at
// once, and never wait on rendering, the network or the browser. After Close
// they do nothing. Create it with New; the zero value is not usable.
type Client struct {
	mode      Mode          // chosen by New
	cmds      chan command  // to the actor
	events    chan Event    // closed once the actor tore down
	closing   chan struct{} // closed by Close
	done      chan struct{} // closed once the actor returned
	closeOnce sync.Once
}

type commandKind uint8

const (
	cmdShow commandKind = iota
	cmdDrop
	cmdTheme
	cmdLiveSize
	cmdPointer
	cmdRest
)

type command struct {
	kind      commandKind
	view      ViewID
	request   Request // cmdShow
	theme     Theme   // cmdTheme
	maxWidth  int     // cmdLiveSize
	maxHeight int     // cmdLiveSize
	input     Input   // cmdPointer
}

// New starts the client's actor. Nothing else runs until the first Show.
func New(config Config) *Client {
	return start(config, func(b browserConfig) browserTabs { return newChromium(b, launchOptions{}) })
}

// start runs a client whose views open tabs in the browser newTabs makes
// for the login's backend.
func start(config Config, newTabs func(browserConfig) browserTabs) *Client {
	c := &Client{
		mode:    config.Mode,
		cmds:    make(chan command, commandBuffer),
		events:  make(chan Event),
		closing: make(chan struct{}),
		done:    make(chan struct{}),
	}
	ctx, cancel := context.WithCancel(context.Background())
	a := &actor{
		c:         c,
		config:    config,
		newTabs:   newTabs,
		ctx:       ctx,
		cancel:    cancel,
		mode:      config.Mode,
		views:     make(map[ViewID]*view),
		expired:   make(map[string]bool),
		reports:   make(chan report),
		connected: make(chan connection),
	}
	go a.run()
	return c
}

// Mode is the mode New chose; changes arrive in Events.
func (c *Client) Mode() Mode { return c.mode }

// Show starts showing r as id. It ignores 0 and an id already shown.
func (c *Client) Show(id ViewID, r Request) {
	if id != 0 {
		c.send(command{kind: cmdShow, view: id, request: r})
	}
}

// Drop cancels id's work and closes its tab; no event for id follows.
func (c *Client) Drop(id ViewID) { c.send(command{kind: cmdDrop, view: id}) }

// SetTheme redraws id in t; a view that is not shown keeps t for later.
func (c *Client) SetTheme(id ViewID, t Theme) { c.send(command{kind: cmdTheme, view: id, theme: t}) }

// SetLiveSize caps id's live screencast frames to at most width x height
// pixels; zero falls back to the full 2x viewport ceiling.
func (c *Client) SetLiveSize(id ViewID, width, height int) {
	c.send(command{kind: cmdLiveSize, view: id, maxWidth: width, maxHeight: height})
}

// Pointer starts id's live session, or feeds it in. Only a still the local
// browser drew goes live, and only one view at a time: another live view
// rests first.
func (c *Client) Pointer(id ViewID, in Input) {
	c.send(command{kind: cmdPointer, view: id, input: in})
}

// Rest ends id's live session; the still it rests at follows.
func (c *Client) Rest(id ViewID) { c.send(command{kind: cmdRest, view: id}) }

// Events returns the same channel on every call, for one reader. It closes
// once Close tore everything down.
func (c *Client) Events() <-chan Event { return c.events }

// Close cancels every view's work, closes the browser, and waits for it.
func (c *Client) Close() error {
	c.closeOnce.Do(func() { close(c.closing) })
	<-c.done
	return nil
}

func (c *Client) send(cmd command) {
	select {
	case c.cmds <- cmd:
	case <-c.closing:
	}
}

// actor owns every view on one goroutine. It never blocks outside its
// select: workers get a task only when idle, so sending one never waits.
type actor struct {
	c          *Client
	config     Config
	newTabs    func(browserConfig) browserTabs
	ctx        context.Context // canceled by Close: ends every task and tab
	cancel     context.CancelFunc
	mode       Mode
	backend    *Backend    // nil until Connect succeeded
	connecting bool        // Connect runs
	tabs       browserTabs // nil until connected in Browser mode
	views      map[ViewID]*view
	waiting    []ViewID           // views to load, first come first served
	parked     []ViewID           // views holding an idle tab, least recently used first
	tabCount   int                // tabs granted, parked or not
	loads      [len(maxLoads)]int // loads in flight per route
	outbox     []Event            // undelivered events, at most one per view
	expired    map[string]bool    // relay handles the server reported gone
	reports    chan report
	connected  chan connection
	workers    sync.WaitGroup // workers and the connector
}

type connection struct {
	backend Backend
	err     error
}

// work is what a view's worker does.
type work uint8

const (
	workIdle     work = iota
	workLoad          // a still on view.route
	workTheme         // the parked tab's still, redrawn in place
	workStarting      // the live session starts
	workLive          // the tab streams under the pointer
	workResting       // the live session ends, and its still follows
	workRefused       // the live session failed: Pointer waits for Rest
)

type view struct {
	id ViewID
	// request is the payload as shown: restores and relay expiry replace App.
	// Its Theme is the latest SetTheme.
	request Request
	state   State // Summary is filled in on emit
	drawn   Theme // the theme of the last still, or of the live tab
	tab     bool  // holds one of the tabs; parked while work is idle
	work    work
	// route draws the load in flight, or drew the last frame.
	route      route
	cancel     context.CancelFunc // of the load or live session in flight
	inflight   bool               // a task was sent and its worker has not reported it done
	queue      []task             // tasks waiting for the one in flight
	shown      bool               // live: the reader took a live frame
	pending    *Input             // live: hover waiting for workResting to finish
	liveFailed bool               // last live attempt or rest failed; cleared on clean park or browser still
	maxWidth   int                // live: screencast pixel cap, 0 = full 2x
	maxHeight  int
	fallback   *outcomeError // the browser's outcome, which a snapshot may replace
	worker     *worker
}

func (a *actor) run() {
	defer close(a.c.done)
	for {
		var out chan<- Event
		var head Event
		if len(a.outbox) > 0 {
			out, head = a.c.events, a.outbox[0]
		}
		select {
		case cmd := <-a.c.cmds:
			a.command(cmd)
		case r := <-a.reports:
			a.report(r)
		case conn := <-a.connected:
			a.connect(conn)
		case out <- head:
			a.outbox[0] = Event{}
			a.outbox = a.outbox[1:]
			a.delivered(head)
		case <-a.c.closing:
			a.teardown()
			return
		}
		a.schedule()
	}
}

func (a *actor) command(cmd command) {
	v := a.views[cmd.view]
	switch cmd.kind {
	case cmdShow:
		if v == nil {
			a.show(cmd.view, cmd.request)
		}
	case cmdDrop:
		if v != nil {
			a.drop(v)
		}
	case cmdTheme:
		if v != nil {
			a.setTheme(v, cmd.theme)
		}
	case cmdLiveSize:
		if v != nil {
			v.maxWidth, v.maxHeight = cmd.maxWidth, cmd.maxHeight
		}
	case cmdPointer:
		if v != nil {
			a.pointer(v, cmd.input)
		}
	case cmdRest:
		if v != nil {
			a.rest(v)
		}
	}
}

func (a *actor) show(id ViewID, r Request) {
	v := &view{id: id, request: r, worker: newWorker(id, a.ctx, a.reports)}
	a.views[id] = v
	a.workers.Go(v.worker.run)
	a.load(v)
}

// load shows v as Loading, keeping its frame, and queues a still. The still
// may go live again.
func (a *actor) load(v *view) {
	v.pending = nil
	if v.work == workRefused {
		v.work = workIdle
	}
	v.state = State{Phase: Loading}
	a.emit(v, nil, "")
	if !slices.Contains(a.waiting, v.id) {
		a.waiting = append(a.waiting, v.id)
	}
}

func (a *actor) drop(v *view) {
	if v.cancel != nil {
		v.cancel()
	}
	close(v.worker.in) // the worker closes the tab
	if v.work == workLoad || v.work == workTheme {
		a.loads[v.route]--
	}
	if v.tab {
		a.untab(v)
	}
	delete(a.views, v.id)
	a.waiting = slices.DeleteFunc(a.waiting, func(id ViewID) bool { return id == v.id })
	a.outbox = slices.DeleteFunc(a.outbox, func(ev Event) bool { return ev.View == v.id })
}

func (a *actor) setTheme(v *view, t Theme) {
	if v.request.Theme == t {
		return
	}
	v.request.Theme = t
	// A load in flight redraws once it is done, and a live session once it
	// started or rested.
	switch {
	case v.work == workLive:
		a.give(v, task{kind: taskTheme, ctx: a.ctx, request: v.request})
	case v.state.Phase == Still:
		a.load(v)
	}
}

// schedule grants waiting loads their slots and tabs, connecting first.
func (a *actor) schedule() {
	if len(a.waiting) == 0 {
		return
	}
	if a.backend == nil && a.mode != Links {
		a.startConnect()
		return
	}
	kept := a.waiting[:0]
	for _, id := range a.waiting {
		if !a.grant(a.views[id]) {
			kept = append(kept, id)
		}
	}
	a.waiting = kept
}

// grant sends v's load, deciding its route now, or reports false to keep
// it waiting. A view with a parked tab redraws it in place.
func (a *actor) grant(v *view) bool {
	if v.inflight {
		return false // its tab is still closing
	}
	if v.tab && a.mode == Browser {
		if a.loads[routeBrowser] == maxLoads[routeBrowser] {
			return false
		}
		a.unpark(v)
		a.send(v, workTheme, routeBrowser, taskTheme)
		return true
	}
	r, ok := a.route(v)
	if !ok {
		a.end(v, unshown, "")
		return true
	}
	if a.loads[r] == maxLoads[r] {
		return false
	}
	// A load replaces the view's tab, if any: a browser keeps its count, and
	// a snapshot gives it up.
	if v.tab {
		a.untab(v)
	}
	if r == routeBrowser {
		a.newTab(v)
	}
	a.send(v, workLoad, r, taskLoad)
	return true
}

// newTab counts v's new tab, evicting the least recently used parked one
// when maxTabs are open.
func (a *actor) newTab(v *view) {
	if a.tabCount == maxTabs {
		a.evict(a.views[a.parked[0]])
	}
	a.tabCount++
	v.tab = true
}

// send gives v's worker a task that takes one of r's load slots.
func (a *actor) send(v *view, w work, r route, kind taskKind) {
	a.loads[r]++
	v.work, v.route = w, r
	a.give(v, a.task(v, kind))
}

// task is a job of kind on v's payload and theme, which ends with the
// view's cancel.
func (a *actor) task(v *view, kind taskKind) task {
	ctx, cancel := context.WithCancel(a.ctx)
	v.drawn, v.cancel = v.request.Theme, cancel
	return task{
		kind:    kind,
		ctx:     ctx,
		route:   v.route,
		request: v.request,
		expired: a.expired[v.request.App.RelayHandle],
		backend: *a.backend,
		tabs:    a.tabs,
	}
}

// give sends t to v's worker once the task in flight, if any, is done: the
// worker takes one task at a time, so a send never blocks.
func (a *actor) give(v *view, t task) {
	v.queue = append(v.queue, t)
	a.flush(v)
}

func (a *actor) flush(v *view) {
	if v.inflight || len(v.queue) == 0 {
		return
	}
	v.inflight = true
	v.worker.in <- v.queue[0]
	v.queue[0] = task{}
	v.queue = v.queue[1:]
}

// finish cancels what v's last load or live session left running.
func (a *actor) finish(v *view) {
	if v.cancel != nil {
		v.cancel()
		v.cancel = nil
	}
}

// route is what can draw v now, if anything.
func (a *actor) route(v *view) (route, bool) {
	if a.mode == Links {
		return 0, false
	}
	r := v.request
	chart := r.Summary().Chart != nil
	browser := a.mode == Browser && v.fallback == nil
	if r.LegacyWidget != nil {
		switch {
		case !chart:
			return 0, false
		case browser && a.backend.CallLegacyTool != nil:
			return routeBrowser, true
		}
		return routeSnapshot, true
	}
	app := r.App
	if app.ResourceURI != DatavizURI {
		return 0, false
	}
	relayed := len(app.Result) > 0 && app.RelayHandle != "" && !a.expired[app.RelayHandle]
	switch {
	case browser && (relayed || r.CanRestore()):
		return routeBrowser, true
	case chart, a.mode == Snapshots && len(app.Result) == 0 && r.CanRestore():
		return routeSnapshot, true
	}
	return 0, false
}

// canLive reports whether v can open or resume a live browser session.
func (a *actor) canLive(v *view) bool {
	if a.mode != Browser || v.route != routeBrowser || a.backend == nil {
		return false
	}
	if v.tab {
		return true
	}
	r, ok := a.route(v)
	return ok && r == routeBrowser
}

// untab gives up v's tab, if any, which its worker closes.
func (a *actor) untab(v *view) {
	if !v.tab {
		return
	}
	v.tab = false
	a.tabCount--
	a.unpark(v)
}

func (a *actor) unpark(v *view) {
	a.parked = slices.DeleteFunc(a.parked, func(id ViewID) bool { return id == v.id })
}

// evict closes a parked tab to make room for another.
func (a *actor) evict(v *view) {
	a.untab(v)
	a.give(v, task{kind: taskEvict, ctx: a.ctx})
}

func (a *actor) report(r report) {
	v := a.views[r.from.id]
	if v == nil || v.worker != r.from {
		return // dropped
	}
	if r.gone != "" && !a.expired[r.gone] {
		var affected []*view
		for _, other := range a.views {
			if other != v && other.state.Phase == Still && other.request.App.RelayHandle == r.gone && a.canLive(other) {
				affected = append(affected, other)
			}
		}
		a.expired[r.gone] = true
		for _, other := range affected {
			if other.tab && slices.Contains(a.parked, other.id) {
				a.evict(other)
			}
			if !a.canLive(other) {
				a.emit(other, nil, "")
			}
		}
	}
	if r.app != nil {
		v.request.App = *r.app
	}
	switch r.kind {
	case reportDone:
		v.inflight = false
		a.done(v, r)
		a.flush(v)
	case reportFrame:
		// Frames that trail a Rest would show what the pointer hovered.
		if v.work == workLive {
			if r.theme != nil {
				v.drawn = *r.theme
			}
			a.emit(v, r.frame, "")
		}
	case reportLink:
		a.emit(v, nil, r.link)
	case reportEnded:
		// A session that cannot go on waits for the pointer to leave
		// before it starts again.
		refused := v.work != workResting
		if r.outcome != canceled || r.gone != "" {
			v.liveFailed = true
		}
		v.work = workIdle
		a.untab(v)
		a.unlive(v, nil, refused)
	}
}

// done handles the end of v's task in flight.
func (a *actor) done(v *view, r report) {
	switch r.task {
	case taskLoad:
		a.finish(v)
		v.work = workIdle
		a.loaded(v, r)
	case taskTheme:
		// A live tab's theme needs no still.
		if v.work == workTheme {
			a.finish(v)
			v.work = workIdle
			a.redrawn(v, r)
		}
	case taskLive:
		a.started(v, r)
	case taskRest:
		// A session that ended on its own already rested.
		if v.work == workResting {
			v.work = workIdle
			if !r.parked {
				a.untab(v)
			}
			if r.outcome != shown {
				v.liveFailed = true
			} else if r.parked {
				v.liveFailed = false
			}
			if r.frame != nil && r.theme != nil {
				v.drawn = *r.theme
			}
			a.unlive(v, r.frame, false)
		}
	case taskEvict, taskInput, taskShown:
	}
}

// redrawn shows a still redrawn in place. A tab that could not redraw is
// closed: the view loads anew.
func (a *actor) redrawn(v *view, r report) {
	a.loads[routeBrowser]--
	switch r.outcome {
	case shown:
		a.still(v, r.frame)
	case canceled:
		a.untab(v)
	case failed, retryable, noBrowser, noSnapshots, unshown:
		a.untab(v)
		a.load(v)
	}
}

// loaded shows a load's still, or falls back.
func (a *actor) loaded(v *view, r report) {
	a.loads[v.route]--
	if v.route == routeBrowser && r.outcome != shown {
		a.untab(v) // the worker closed it
	}
	switch r.outcome {
	case shown:
		a.still(v, r.frame)
	case canceled:
	case noBrowser:
		a.degrade(Snapshots)
		a.load(v) // on another route
	case failed, retryable, unshown, noSnapshots:
		a.fail(v, r)
	}
}

// still shows v's new frame, parking the tab that drew it, and redraws it
// when the theme changed meanwhile.
func (a *actor) still(v *view, frame *Snapshot) {
	if v.route == routeBrowser {
		v.fallback = nil
		v.liveFailed = false
	}
	v.state = State{Phase: Still}
	if v.route == routeBrowser {
		a.parked = append(a.parked, v.id)
	}
	a.emit(v, frame, "")
	if v.drawn != v.request.Theme {
		a.load(v)
	}
}

// pointer starts v's live session, or queues input for it. Moves that pile up
// reach the tab as their latest, and once maxQueuedInputs wait, input is
// dropped: a release that would be lost ends the session instead, whose tab
// would otherwise keep the button held.
func (a *actor) pointer(v *view, in Input) {
	switch v.work {
	case workIdle:
		a.goLive(v, in)
	case workStarting, workLive:
		n := len(v.queue)
		if in.Kind == Move && n > 0 && v.queue[n-1].kind == taskInput && v.queue[n-1].input.Kind == Move {
			v.queue[n-1].input = in
			return
		}
		if n >= maxQueuedInputs {
			if in.Kind == Release {
				a.rest(v)
			}
			return
		}
		a.give(v, task{kind: taskInput, ctx: a.ctx, input: in})
	case workResting:
		// Remember the latest hover so re-entering a chart before its rest
		// capture finishes resumes live mode instead of going inert.
		hover := Input{Kind: Move, X: in.X, Y: in.Y}
		v.pending = &hover
	case workLoad, workTheme, workRefused:
	}
}

// goLive starts streaming a still the local browser drew, in its parked tab
// or a new one, after resting any other live view. At most one other view
// may hold a live tab, resting, and a view whose tab is still closing waits:
// either view starts on the pointer's next input.
func (a *actor) goLive(v *view, in Input) {
	if !a.canLive(v) || v.state.Phase != Still || v.inflight {
		return
	}
	live := 0
	for _, other := range a.views {
		if other != v {
			a.rest(other)
		}
		switch other.work {
		case workStarting, workLive, workResting:
			live++
		case workIdle, workLoad, workTheme, workRefused:
		}
	}
	if live > 1 {
		return
	}
	if v.tab {
		a.unpark(v)
	} else {
		a.newTab(v)
	}
	v.work, v.shown = workStarting, false
	v.state = State{Phase: Live}
	a.emit(v, nil, "")
	t := a.task(v, taskLive)
	t.input = in
	t.maxWidth, t.maxHeight = v.maxWidth, v.maxHeight
	a.give(v, t)
}

// rest ends v's live session, canceling it while it starts; a Rest also lets
// a refused view start again.
func (a *actor) rest(v *view) {
	switch v.work {
	case workStarting:
		a.finish(v) // the start fails, closing its tab
		v.queue = nil
		v.pending = nil
		v.work = workResting
	case workLive:
		// Deliver any completed button release already queued before resting,
		// so a fast click followed by leaving the chart is not lost.
		lastRelease := -1
		for i, t := range v.queue {
			if t.kind == taskInput && t.input.Kind == Release {
				lastRelease = i
			}
		}
		clear(v.queue[lastRelease+1:])
		v.queue = v.queue[:lastRelease+1]
		v.pending = nil
		v.work = workResting
		a.give(v, task{kind: taskRest, ctx: a.ctx})
	case workResting:
		v.pending = nil
	case workRefused:
		v.work = workIdle
	case workIdle, workLoad, workTheme:
	}
}

// started streams v once its session started, in the theme it has now. A
// session that cannot start waits for Rest before it tries again.
func (a *actor) started(v *view, r report) {
	switch {
	case v.work == workResting && r.outcome == shown:
		// Rest canceled the session as it started: the stream ends and
		// reports so.
	case r.outcome != shown:
		slog.Debug("live view did not start", "outcome", r.outcome, "reason", r.reason)
		refused := v.work != workResting
		v.work = workIdle
		a.untab(v)
		a.unlive(v, nil, refused)
	case v.drawn != v.request.Theme:
		v.work = workLive
		a.give(v, task{kind: taskTheme, ctx: a.ctx, request: v.request})
	default:
		v.work = workLive
	}
}

// unlive shows v's still once its live session ended, the frame it rested
// at, if any, or the last one. Its tab, if v keeps it, is parked.
func (a *actor) unlive(v *view, frame *Snapshot, refused bool) {
	a.finish(v)
	v.queue = nil
	pending := v.pending
	v.pending = nil
	if v.tab {
		a.parked = append(a.parked, v.id)
	}
	if refused {
		v.work = workRefused
		v.liveFailed = true
	}
	if a.mode == Links {
		return // the view failed with the mode
	}
	v.state = State{Phase: Still}
	a.emit(v, frame, "")
	if v.drawn != v.request.Theme {
		a.load(v)
		return
	}
	if !refused && pending != nil {
		a.goLive(v, *pending)
	}
}

// delivered streams input once the reader took the view's first live frame.
//
// NOTE: marking a frame shown once Events hands it off leaves a brief window
// before the terminal draws it, in which input lands on the still the user
// sees at the same layout.
func (a *actor) delivered(ev Event) {
	v := a.views[ev.View]
	if v == nil || v.work != workLive || v.shown || ev.State.Phase != Live || ev.Frame == nil {
		return
	}
	v.shown = true
	a.give(v, task{kind: taskShown, ctx: a.ctx})
}

// fail falls back from the browser to a snapshot of the view's chart, once,
// and otherwise shows why the view cannot load. A saved app whose relay
// expired already attempted one inline restore instead of falling back.
func (a *actor) fail(v *view, r report) {
	o, reason := r.outcome, r.reason
	if v.route == routeBrowser {
		if v.request.Summary().Chart != nil && (r.gone == "" || r.gone != v.request.App.RelayHandle || !v.request.CanRestore()) {
			v.fallback = &outcomeError{outcome: o, reason: reason}
			a.load(v)
			return
		}
		a.end(v, o, reason)
		return
	}
	if o == noSnapshots && a.mode == Snapshots {
		a.degrade(Links)
		return
	}
	// The snapshot's failure wins only when it may pass and the browser's
	// would not.
	if f := v.fallback; f != nil && (o != retryable || f.outcome == retryable) {
		o, reason = f.outcome, f.reason
	}
	a.end(v, o, reason)
}

// end shows a view that cannot load.
func (a *actor) end(v *view, o outcome, reason string) {
	switch o {
	case retryable, failed:
		v.state = State{Phase: Failed, Reason: reason}
	case shown, canceled, noBrowser, noSnapshots, unshown:
		v.state = State{Phase: Failed, Reason: cannotShow}
	}
	a.emit(v, nil, "")
}

// degrade lowers the mode, which every view hears of. In Links mode no view
// shows: loads stop.
func (a *actor) degrade(m Mode) {
	if a.mode >= m {
		return
	}
	a.mode = m
	if m == Links {
		a.waiting = nil
	}
	for _, v := range a.views {
		if m != Links {
			a.emit(v, nil, "")
			continue
		}
		if v.cancel != nil {
			v.cancel()
		}
		a.end(v, unshown, "")
	}
}

func (a *actor) startConnect() {
	if a.connecting {
		return
	}
	a.connecting = true
	a.workers.Go(func() {
		b, err := a.config.Connect(a.ctx)
		if err != nil && !errors.Is(err, context.DeadlineExceeded) && a.ctx.Err() == nil && sleepContext(a.ctx, connectRetryDelay) {
			b, err = a.config.Connect(a.ctx)
		}
		select {
		case a.connected <- connection{backend: b, err: err}:
		case <-a.ctx.Done():
		}
	})
}

func (a *actor) connect(conn connection) {
	a.connecting = false
	if conn.err != nil {
		slog.Debug("visualization access failed", "error", conn.err)
		for _, id := range a.waiting {
			a.end(a.views[id], retryable, "Visualization access could not be initialized.")
		}
		a.waiting = nil
		return
	}
	a.backend = &conn.backend
	if a.mode != Browser {
		return
	}
	if conn.backend.FrameURL == "" {
		a.degrade(Snapshots)
		return
	}
	a.tabs = a.newTabs(browserConfig{
		FrameURL:     conn.backend.FrameURL,
		TrustedHosts: conn.backend.TrustedHosts,
		Version:      a.config.Version,
		BrowserPath:  a.config.BrowserPath,
	})
}

// emit queues v's state, merged into its last undelivered event, if any, so
// a slow reader gets the latest state and frame. Neither of two links merges
// away, nor a still the reader has yet to see into a live frame.
func (a *actor) emit(v *view, frame *Snapshot, link string) {
	state := v.state
	state.Summary = v.request.Summary()
	switch {
	case !a.canLive(v):
		state.Live = LiveUnavailable
	case v.liveFailed:
		state.Live = LiveFailed
	default:
		state.Live = LiveReady
	}
	ev := Event{View: v.id, Mode: a.mode, State: state, Frame: frame, Link: link}
	for i := len(a.outbox) - 1; i >= 0; i-- {
		queued := a.outbox[i]
		if queued.View != v.id {
			continue
		}
		unseen := queued.Frame != nil && queued.State.Phase != Live && state.Phase == Live
		if link != "" && queued.Link != "" || unseen {
			break
		}
		ev.Frame, ev.Link = cmp.Or(ev.Frame, queued.Frame), cmp.Or(ev.Link, queued.Link)
		a.outbox[i] = ev
		return
	}
	a.outbox = append(a.outbox, ev)
}

// teardown stops every task, waits for the workers to close their tabs and
// for the connector, then closes the browser and Events.
func (a *actor) teardown() {
	a.cancel()
	for _, v := range a.views {
		close(v.worker.in)
	}
	stopped := make(chan struct{})
	go func() {
		a.workers.Wait()
		close(stopped)
	}()
	for {
		select {
		case <-a.reports:
		case <-a.connected:
		case <-stopped:
			if a.tabs != nil {
				a.tabs.close()
			}
			close(a.c.events)
			return
		}
	}
}
