package viz

import (
	"context"
	"log/slog"
	"slices"
	"sync"
)

const (
	// NOTE: maxTabs is a soft memory cap; evicted or dropped tabs close
	// asynchronously on their worker, so Chromium may briefly hold an extra
	// closing tab.
	maxTabs          = 8 // parked tabs make returning views instant
	maxBrowserLoads  = 2
	maxSnapshotLoads = 4
	commandBuffer    = 256
)

// A browser load that needs a tab while maxTabs are open finds a parked one
// to evict: the other loads pin the rest.
const _ = uint(maxTabs - maxBrowserLoads)

// maxLoads bounds the loads in flight on each route.
var maxLoads = [...]int{routeBrowser: maxBrowserLoads, routeSnapshot: maxSnapshotLoads}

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
	cmdRetry
	cmdTheme
)

type command struct {
	kind    commandKind
	view    ViewID
	request Request // cmdShow
	theme   Theme   // cmdTheme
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

// Retry loads id again, only when it is Retryable.
func (c *Client) Retry(id ViewID) { c.send(command{kind: cmdRetry, view: id}) }

// SetTheme redraws id in t; a view that is not shown keeps t for later.
func (c *Client) SetTheme(id ViewID, t Theme) { c.send(command{kind: cmdTheme, view: id, theme: t}) }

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
	workIdle  work = iota
	workLoad       // a still on view.route
	workTheme      // the parked tab's still, redrawn in place
	workEvict      // closing the view's parked tab
)

type view struct {
	id ViewID
	// request is the payload as shown: restores and relay expiry replace App.
	// Its Theme is the latest SetTheme.
	request  Request
	state    State // Summary is filled in on emit
	drawn    Theme // the theme of the last load or redraw
	tab      bool  // holds one of the tabs; parked while work is idle
	work     work
	route    route              // of the load in flight
	cancel   context.CancelFunc // of the task in flight
	fallback *outcomeError      // the browser's outcome, which a snapshot may replace
	worker   *worker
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
	case cmdRetry:
		if v != nil && v.state.Phase == Retryable {
			v.fallback = nil
			a.load(v)
		}
	case cmdTheme:
		if v != nil {
			a.setTheme(v, cmd.theme)
		}
	}
}

func (a *actor) show(id ViewID, r Request) {
	v := &view{id: id, request: r, worker: newWorker(id, a.ctx, a.reports)}
	a.views[id] = v
	a.workers.Go(v.worker.run)
	a.load(v)
}

// load shows v as Loading, keeping its frame, and queues a still.
func (a *actor) load(v *view) {
	v.state = State{Phase: Loading}
	a.emit(v, nil)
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
	// A load in flight redraws once it is done; failures keep t for Retry.
	if v.state.Phase == Still {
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
	if v.work != workIdle {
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
		if a.tabCount == maxTabs {
			a.evict(a.views[a.parked[0]])
		}
		a.tabCount++
		v.tab = true
	}
	a.send(v, workLoad, r, taskLoad)
	return true
}

// send gives v's worker a task that takes one of r's load slots.
func (a *actor) send(v *view, w work, r route, kind taskKind) {
	a.loads[r]++
	ctx, cancel := context.WithCancel(a.ctx)
	v.work, v.route, v.drawn, v.cancel = w, r, v.request.Theme, cancel
	v.worker.in <- task{
		kind:    kind,
		ctx:     ctx,
		route:   r,
		request: v.request,
		expired: a.expired[v.request.App.RelayHandle],
		backend: *a.backend,
		tabs:    a.tabs,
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

// untab gives up v's tab, which its worker closes.
func (a *actor) untab(v *view) {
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
	v.work = workEvict
	v.worker.in <- task{kind: taskEvict, ctx: a.ctx}
}

func (a *actor) report(r report) {
	v := a.views[r.from.id]
	if v == nil || v.worker != r.from {
		return // dropped
	}
	if r.gone != "" {
		a.expired[r.gone] = true
	}
	if r.app != nil {
		v.request.App = *r.app
	}
	if v.cancel != nil {
		v.cancel()
		v.cancel = nil
	}
	done := v.work
	v.work = workIdle
	switch done {
	case workLoad:
		a.loaded(v, r)
	case workTheme:
		a.redrawn(v, r)
	case workIdle, workEvict:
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
	}
	v.state = State{Phase: Still}
	if v.route == routeBrowser {
		a.parked = append(a.parked, v.id)
	}
	a.emit(v, frame)
	if v.drawn != v.request.Theme {
		a.load(v)
	}
}

// fail falls back from the browser to a snapshot of the view's chart, once,
// and otherwise shows why the view cannot load. A saved app whose relay
// expired restores a new session on Retry instead.
func (a *actor) fail(v *view, r report) {
	o, reason := r.outcome, r.reason
	if v.route == routeBrowser {
		if v.request.Summary().Chart != nil && (r.gone == "" || !v.request.CanRestore()) {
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
	case retryable:
		v.state = State{Phase: Retryable, Reason: reason}
	case failed:
		v.state = State{Phase: Failed, Reason: reason}
	case shown, canceled, noBrowser, noSnapshots, unshown:
		v.state = State{Phase: Failed, Reason: cannotShow}
	}
	a.emit(v, nil)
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
			a.emit(v, nil)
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

// emit queues v's state, merged into its undelivered event, if any, so a
// slow reader gets the latest state and frame.
func (a *actor) emit(v *view, frame *Snapshot) {
	state := v.state
	state.Summary = v.request.Summary()
	ev := Event{View: v.id, Mode: a.mode, State: state, Frame: frame}
	for i, queued := range a.outbox {
		if queued.View == v.id {
			if ev.Frame == nil {
				ev.Frame = queued.Frame
			}
			a.outbox[i] = ev
			return
		}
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
