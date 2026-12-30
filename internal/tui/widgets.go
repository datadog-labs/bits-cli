package tui

import (
	"bytes"
	"cmp"
	"fmt"
	"image"
	"image/color"
	"log/slog"
	"math"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/agent/env"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/browser"
	"github.com/datadog-labs/bits-cli/internal/tui/chat"
	"github.com/datadog-labs/bits-cli/internal/tui/graphics"
	"github.com/datadog-labs/bits-cli/internal/tui/splash"
	"github.com/datadog-labs/bits-cli/internal/viz"
)

// Visualizer is the viz.Client surface the transcript drives; *viz.Client
// implements it, and tests fake it.
type Visualizer interface {
	Mode() viz.Mode
	Show(viz.ViewID, viz.Request)
	Drop(viz.ViewID)
	SetTheme(viz.ViewID, viz.Theme)
	SetLiveSize(viz.ViewID, int, int)
	Pointer(viz.ViewID, viz.Input)
	Rest(viz.ViewID)
	Events() <-chan viz.Event
	Close() error
}

const (
	// Images fill the transcript width between markdown's margins, up to a
	// wide interactive card, keeping a uniform width across aspect ratios.
	widgetMaxColumns = 132
	widgetMaxRows    = 296 // Kitty placeholder diacritics support rows 0..296
	widgetMarginCols = 4
	// Until the first frame arrives, the placeholder matches the mode's default
	// render aspect ratio so local cards do not jump when their still lands.
	widgetBrowserAspect  = 450.0 / 1040.0
	widgetSnapshotAspect = 450.0 / 820.0
)

// widgetsInline reports whether views draw in the transcript. A pending
// probe counts, so the box is reserved before the terminal answers.
func (m *Model) widgetsInline() bool {
	return m.widgets.client != nil && m.widgets.mode != viz.Links && m.terminal.graphics.Support != graphics.Unsupported
}

func (m *Model) turnCapabilities() env.Capabilities {
	if !m.widgetsInline() {
		return env.Capabilities{}
	}
	switch m.terminal.graphics.Support {
	case graphics.Supported:
		return env.Capabilities{Visualizations: true}
	case graphics.Unknown:
		return env.Capabilities{Visualizations: graphics.LikelySupported()}
	case graphics.Unsupported:
		return env.Capabilities{}
	}
	return env.Capabilities{}
}

func (m *Model) syncWidgets() tea.Cmd {
	if !m.chartsTakePointer() {
		m.widgets.leave()
	} else if p := m.widgets.pointer; p != nil {
		redrawing := !p.live && p.entry.state != nil && p.entry.state.Phase == viz.Loading &&
			m.widgets.mode == viz.Browser && p.entry.state.Live != viz.LiveUnavailable
		if !m.widgets.canGoLive(p.entry) && !redrawing {
			m.widgets.leave()
		} else if over, _ := m.frame.at(m.frame.transcript.Min.Add(p.at)); over != regionTranscript {
			m.widgets.leave()
		}
	}
	switch {
	case m.op.loggingOut() || m.loggedOut:
		// Until the program quits, nothing may start with revoked credentials.
		m.list.ClearWidgetViews()
		return m.terminal.images.Enqueue(graphics.Delete(m.widgets.release()...))
	case m.mode != ModeChat || m.frame.tooSmall:
		// Nobody sees the transcript: start nothing, keep what exists.
		return m.widgets.nextListen(m.terminal.images)
	}
	// Views draw on the card's surface, so a painted one needs no band around it.
	theme := viz.Theme{Dark: m.terminal.styles.IsDark, Background: colorHex(m.terminal.styles.Chat.WidgetBox.GetBackground())}
	cmd := m.widgets.sync(m.terminal.images, m.list, m.widgetsInline(), theme, m.conversationEpoch, m.state.ConversationID, &m.terminal.graphics)
	return tea.Batch(cmd, m.widgets.nextListen(m.terminal.images))
}

// applyWidgetEvent records the client's event and marks whether the next
// listen must wait for the terminal to finish writing its frame, which a live
// chart draws here and syncWidgets otherwise enqueues. It opens a page the
// user clicked in a chart: the browser vetted the page against the chart's
// trusted hosts; Bits opens only Datadog's.
func (m *Model) applyWidgetEvent(msg widgetEventMsg) tea.Cmd {
	if msg.event == nil || m.widgets.closed {
		return nil // closed, or quitting: never listen again
	}
	draw, link := m.widgets.event(*msg.event, &m.terminal.graphics)
	m.widgets.listening = false
	m.widgets.pace = msg.event.Frame != nil
	cmd := m.terminal.images.Enqueue(draw)
	if link != "" && m.widgets.epoch == m.conversationEpoch && !m.op.loggingOut() && !m.loggedOut && datadogURL(link, m.engine.WebOrigin()) {
		cmd = tea.Batch(cmd, m.openBrowser(link, ""))
	}
	return cmd
}

// chartsTakePointer reports whether the chart under the pointer may go live:
// the terminal paints it, the transcript is on screen and uncovered, and no
// text selection holds the pointer.
func (m *Model) chartsTakePointer() bool {
	return m.mode == ModeChat && m.terminal.focused && m.terminal.graphics.Support == graphics.Supported &&
		!m.frame.tooSmall && !m.exitCard.open && !m.frame.replaced && !m.editor.MenuOpen() && !m.selection.selecting()
}

// chartMouse routes the pointer to the chart under it; see widgets.mouse.
func (m *Model) chartMouse(msg tea.MouseMsg, over region, at image.Point) (tea.Cmd, bool) {
	var hit *chat.WidgetImageHit
	if over == regionTranscript && m.chartsTakePointer() {
		if h, ok := m.list.WidgetImageAt(at.X, at.Y); ok {
			hit = &h
		}
	}
	return m.widgets.mouse(msg, hit, at, &m.terminal.graphics)
}

// quitWith frees the images this session stored in the terminal and resets the
// pointer shape, then runs quit. They go first: once the program stops, nothing
// reaches the terminal, and it would keep them across runs. Windows consoles
// even print later escape sequences as text.
func (m *Model) quitWith(quit tea.Cmd) tea.Cmd {
	m.widgets.closed = true // the rest of this Update must not start work again
	if m.list != nil {
		m.list.ClearWidgetViews()
	}
	images := m.widgets.release()
	if m.terminal.graphics.Support == graphics.Supported {
		images = append(images, graphics.Image{ID: splash.ImageID})
	}
	queue := m.terminal.images
	return tea.Batch(queue.Enqueue(m.reconcilePointerShape()), queue.Enqueue(graphics.Delete(images...)), queue.DrainThen(quit))
}

// widgets owns the transcript's views and the images stored for them.
type widgets struct {
	client    Visualizer // nil: links only
	mode      viz.Mode   // as the client's events last reported
	origin    string     // web app origin for sandbox links, "" if unknown
	closed    bool       // quitting: nothing starts again
	listening bool       // a command waits on the client's events, or they closed
	pace      bool       // wait for the image queue to drain before listening again
	entries   map[agent.BlockID]*widgetEntry
	epoch     uint64
	nextID    viz.ViewID
	// pointer is the chart under the pointer while charts may take it.
	pointer *chartPointer
}

// widgetEntry is one app revision shown as one view.
type widgetEntry struct {
	view        viz.ViewID
	rev         int
	request     viz.Request           // the block's payload, and the theme the terminal wants
	baseSummary assistant.ViewSummary // request.Summary(), cached across transcript updates
	showsMode   viz.Mode              // mode that showsCached was computed for
	showsValid  bool
	showsCached bool
	theme       viz.Theme      // the theme the client last got
	shown       bool           // Show was sent
	state       *viz.State     // the latest the client reported; nil until then
	frame       *viz.Snapshot  // the latest pixels the client sent; nil until then
	image       graphics.Image // the box; ID stays the view's for its life
	stored      *viz.Snapshot  // the frame the terminal holds under image.ID
}

// summary is the title and chart of what the view shows, restored or not.
func (e *widgetEntry) summary() assistant.ViewSummary {
	if e.state != nil {
		return e.state.Summary
	}
	return e.baseSummary
}

func (e *widgetEntry) shows(mode viz.Mode) bool {
	if !e.showsValid || e.showsMode != mode {
		e.showsCached = mode.Shows(e.request)
		e.showsMode = mode
		e.showsValid = true
	}
	return e.showsCached
}

// widgetEventMsg is the client's next event, or nil once Events closed.
type widgetEventMsg struct{ event *viz.Event }

// listen waits for the client's next event.
func (w *widgets) listen() tea.Cmd {
	w.listening = true
	events := w.client.Events()
	return func() tea.Msg {
		if ev, ok := <-events; ok {
			return widgetEventMsg{&ev}
		}
		return widgetEventMsg{}
	}
}

// event records a view's state and pixels, and returns the page its user
// clicked to open, unless the view was dropped. sync draws stills and live
// frames whose box rows changed (when no button is held); steady-size live
// frames are drawn here, remapping a stationary hover when dimensions change.
func (w *widgets) event(ev viz.Event, g *graphics.Detection) (tea.Cmd, string) {
	w.mode = ev.Mode
	for _, e := range w.entries {
		if e.view != ev.View {
			continue
		}
		e.state = &ev.State
		if ev.Frame == nil {
			return nil, ev.Link
		}
		e.frame = ev.Frame
		p := w.pointer
		if p == nil || p.entry != e || !p.live || ev.State.Phase != viz.Live {
			return nil, ev.Link
		}
		var layoutChanged bool
		if e.stored != nil {
			lw1, lh1 := e.stored.LayoutSize()
			lw2, lh2 := ev.Frame.LayoutSize()
			layoutChanged = lw1 != lw2 || lh1 != lh2
			if layoutChanged && p.held == tea.MouseNone && boxRows(e.image.Columns, float64(lh2)/float64(lw2), g.CellAspect()) != e.image.Rows {
				// Let sync refit the box and transmit the frame while staying live.
				return nil, ev.Link
			}
		}
		draw := e.image.Transmit
		if g.FileTransport() {
			draw = e.image.TransmitFile
		}
		resized := e.stored == nil || e.stored.Width() != ev.Frame.Width() || e.stored.Height() != ev.Frame.Height() || layoutChanged
		e.stored = ev.Frame
		if resized {
			w.send(viz.Move, tea.MouseNone, g.CellAspect())
		}
		return draw(ev.Frame.PNG()), ev.Link
	}
	return nil, ""
}

// nextListen arms a command waiting on the client's next event. After a
// frame event, it waits until the image queue drains the write sync enqueued.
func (w *widgets) nextListen(images *graphics.Queue) tea.Cmd {
	if w.client == nil || w.closed || w.listening {
		return nil
	}
	next := w.listen()
	if w.pace {
		w.pace = false
		return images.DrainThen(next)
	}
	return next
}

// sync reconciles every app block with its view, so heights never change on
// scroll and finished work stops its spinner. Only visible blocks start
// loading and send pixels.
func (w *widgets) sync(images *graphics.Queue, list *chat.List, inline bool, theme viz.Theme, epoch uint64, conversationID string, g *graphics.Detection) tea.Cmd {
	if w.closed {
		return nil
	}
	var cmds []tea.Cmd
	if w.epoch != epoch {
		cmds = append(cmds, images.Enqueue(graphics.Delete(w.release()...)))
		w.epoch = epoch
	}
	// NOTE: any scroll or relayout that shifts the chart cell ends the live
	// session, so the transcript scrolls without mid-scroll frames.
	w.reconcilePointer(list, g.CellAspect())
	live := make(map[agent.BlockID]bool)
	// A second pass catches a widget that a resized box moved into view.
	for range 2 {
		blocks, visible := list.Widgets()
		views := make(map[agent.BlockID]chat.WidgetView, len(blocks))
		for _, block := range blocks {
			if !block.Complete || (block.App == nil && block.Widget == nil) {
				continue
			}
			live[block.ID] = true
			e, cmd := w.entry(images, block, conversationID, theme)
			cmds = append(cmds, cmd)
			view, cmd := w.view(images, e, inline, visible[block.ID], list.Width(), g)
			cmds = append(cmds, cmd)
			views[block.ID] = view
		}
		changed := list.SetWidgetViews(views)
		if w.reconcilePointer(list, g.CellAspect()) {
			changed = true
		}
		if !changed {
			break
		}
	}
	for id := range w.entries {
		if !live[id] {
			cmds = append(cmds, w.remove(images, id))
		}
	}
	if p := w.pointer; p != nil && p.deferred && !p.live && w.canGoLive(p.entry) {
		p.deferred = false
		w.goLive(g)
	}
	return tea.Batch(cmds...)
}

// webAction uses the single-chart contract or the saved app's conversation
// identity. The app does not need to be restored to open its conversation.
func (w *widgets) webAction(e *widgetEntry, summary assistant.ViewSummary) chat.WidgetAction {
	if w.origin == "" {
		return chat.WidgetNone
	}
	if summary.Chart != nil && (e.request.LegacyWidget != nil || e.request.App.ResourceURI == viz.DatavizURI) {
		return chat.WidgetWeb
	}
	if e.request.CanRestore() {
		return chat.WidgetConversation
	}
	return chat.WidgetNone
}

func (w *widgets) view(images *graphics.Queue, e *widgetEntry, inline, visible bool, width int, g *graphics.Detection) (chat.WidgetView, tea.Cmd) {
	summary := e.summary()
	view := chat.WidgetView{Title: summary.Title}
	if e.request.LegacyWidget != nil {
		view.Title = cmp.Or(view.Title, "Widget")
	}
	fallback := w.webAction(e, summary)
	shows := inline && e.shows(w.mode)
	if shows && visible {
		if !e.shown {
			w.client.Show(e.view, e.request)
			e.shown, e.theme = true, e.request.Theme
		} else if e.theme != e.request.Theme {
			w.client.SetTheme(e.view, e.request.Theme)
			e.theme = e.request.Theme
		}
	}
	phase := viz.Loading
	if e.state != nil {
		phase = e.state.Phase
	}
	view.Action = fallback
	// Without inline views, a failure is not the user's concern: links stand in.
	if inline && e.state != nil {
		switch phase {
		case viz.Failed:
			view.Note = e.state.Reason
		case viz.Loading, viz.Still, viz.Live:
		}
	}
	var cmd tea.Cmd
	if inline && (shows || e.frame != nil) {
		if e.shown && phase == viz.Loading && e.frame == nil {
			view.Loading = "Rendering"
		}
		if e.frame != nil && e.frame.Local() && w.mode == viz.Browser && summary.Chart != nil &&
			phase != viz.Failed && view.Note == "" && view.Loading == "" &&
			(e.state == nil || e.state.Live == viz.LiveReady) {
			// A live-capable local chart's own chrome carries its title and
			// Open-in-Datadog link, also while it redraws, so Bits omits its
			// header. Non-chart apps, failed or unavailable live views, and
			// degraded frames keep the header.
			view.Title, view.Action = "", chat.WidgetNone
		}
		if p := w.pointer; p != nil && p.live && p.entry == e && p.held != tea.MouseNone {
			view.Image = e.image // keep the box steady while a button is held
		} else if e.frame != nil || phase == viz.Loading {
			var draw tea.Cmd
			defaultAspect := widgetSnapshotAspect
			if w.mode == viz.Browser {
				defaultAspect = widgetBrowserAspect
			}
			view.Image, draw = e.place(width, defaultAspect, visible, g)
			cmd = images.Enqueue(draw)
		}
	}
	if !inline && w.client != nil && w.mode == viz.Browser && e.request.LegacyWidget == nil && e.request.App.ResourceURI == viz.DatavizURI &&
		len(e.request.App.Result) > 0 && e.request.App.RelayHandle != "" && fallback == chat.WidgetNone {
		view.Note = "Requires a terminal with inline graphics."
	}
	view.Hidden = e.request.LegacyWidget == nil && view.Action == chat.WidgetNone && view.Image.Rows == 0 && view.Loading == "" && view.Note == ""
	return view, cmd
}

// entry returns the block's current entry, replacing one whose view changed.
// A theme change keeps the entry, its view and its image.
func (w *widgets) entry(images *graphics.Queue, block agent.Block, conversationID string, theme viz.Theme) (*widgetEntry, tea.Cmd) {
	e := w.entries[block.ID]
	request := viz.Request{LegacyWidget: block.Widget, ConversationID: conversationID, MessageID: block.MessageID, Theme: theme}
	if block.App != nil {
		request.App = *block.App // revisions replace payloads without mutating them
	}
	// A newly assigned conversation ID lets an existing app be restored.
	if e != nil && e.request.ConversationID == conversationID && (e.rev == block.Rev || sameView(e.request, request)) {
		e.rev = block.Rev
		e.request.Theme = theme
		return e, nil
	}
	cmd := w.remove(images, block.ID)
	if w.entries == nil {
		w.entries = make(map[agent.BlockID]*widgetEntry)
	}
	w.nextID++
	e = &widgetEntry{
		view:        w.nextID,
		rev:         block.Rev,
		request:     request,
		baseSummary: request.Summary(),
		image:       graphics.Image{ID: 0xB10000 + int(w.nextID)},
	}
	w.entries[block.ID] = e
	return e, cmd
}

func sameView(left, right viz.Request) bool {
	if a, b := left.LegacyWidget, right.LegacyWidget; a != nil || b != nil {
		return a != nil && b != nil && a.Title == b.Title && bytes.Equal(a.Definition, b.Definition)
	}
	a, b := left.App, right.App
	return a.ToolCallID == b.ToolCallID && a.ToolName == b.ToolName && a.ResourceURI == b.ResourceURI &&
		a.RelayHandle == b.RelayHandle && a.Restorable == b.Restorable &&
		bytes.Equal(a.ToolInput, b.ToolInput) && bytes.Equal(a.Result, b.Result)
}

func (w *widgets) webURL(e *widgetEntry, action chat.WidgetAction) string {
	var target string
	var err error
	switch action {
	case chat.WidgetWeb:
		var chart *assistant.Chart
		if e.request.LegacyWidget != nil {
			chart = e.request.LegacyWidget.Chart(time.Now())
		} else {
			chart = e.summary().Chart
		}
		if chart == nil {
			return ""
		}
		target, err = viz.SandboxURL(w.origin, *chart)
	case chat.WidgetConversation:
		target, err = browser.ConversationURL(w.origin, e.request.ConversationID)
	case chat.WidgetNone:
		return ""
	}
	if err != nil {
		return ""
	}
	return target
}

// click constructs the selected web destination.
func (w *widgets) click(hit chat.LinkHit) string {
	e := w.entries[hit.BlockID]
	if e == nil {
		return ""
	}
	switch hit.Action {
	case chat.WidgetWeb, chat.WidgetConversation:
		return w.webURL(e, hit.Action)
	case chat.WidgetNone:
	}
	return ""
}

// release drops every entry, canceling its work, and returns the images the
// terminal still stores for them.
func (w *widgets) release() []graphics.Image {
	var stored []graphics.Image
	for id := range w.entries {
		if image, ok := w.drop(id); ok {
			stored = append(stored, image)
		}
	}
	return stored
}

// close releases the client once the program has stopped. Images must be
// freed before that, by quitWith.
func (w *widgets) close() {
	w.release()
	if w.client == nil {
		return
	}
	if err := w.client.Close(); err != nil {
		slog.Debug("visualizations did not close", "error", err)
	}
}

func (w *widgets) remove(images *graphics.Queue, id agent.BlockID) tea.Cmd {
	image, ok := w.drop(id)
	if !ok {
		return nil
	}
	return images.Enqueue(graphics.Delete(image))
}

// drop removes an entry without scheduling a terminal write. release collects
// those writes into one deletion command.
func (w *widgets) drop(id agent.BlockID) (graphics.Image, bool) {
	e := w.entries[id]
	if e == nil {
		return graphics.Image{}, false
	}
	delete(w.entries, id)
	if w.pointer != nil && w.pointer.entry == e {
		w.leave()
	}
	if e.shown {
		w.client.Drop(e.view)
	}
	return e.image, e.stored != nil
}

// place sizes the box to the transcript's constant width between its margins
// and derives rows from the frame's aspect with cells cellAspect times taller
// than wide. When visible, it stores a new frame under the view's image ID,
// replacing pixels in place, or only re-places a stored one whose size changed.
// Without pixels the box is reserved at its default aspect.
func (e *widgetEntry) place(width int, defaultAspect float64, visible bool, g *graphics.Detection) (graphics.Image, tea.Cmd) {
	cellAspect := g.CellAspect()
	frame := e.frame
	aspect := defaultAspect
	if frame != nil {
		w, h := frame.LayoutSize()
		aspect = float64(h) / float64(w)
	}
	columns := width
	if width > widgetMarginCols {
		columns = width - widgetMarginCols
	}
	columns = max(1, min(widgetMaxColumns, columns))
	rows := boxRows(columns, aspect, cellAspect)
	box := graphics.Image{ID: e.image.ID, Columns: columns, Rows: rows}
	if frame == nil {
		box.ID = 0
		return box, nil
	}
	if frame == e.stored && box == e.image {
		return box, nil
	}
	if !visible {
		box.ID = 0
		return box, nil
	}
	resized := frame == e.stored
	e.image, e.stored = box, frame
	if resized {
		return box, box.Place()
	}
	if g.FileTransport() {
		return box, box.TransmitFile(frame.PNG())
	}
	return box, box.Transmit(frame.PNG())
}

func boxRows(columns int, aspect, cellAspect float64) int {
	return max(1, min(widgetMaxRows, int(math.Ceil(float64(columns)*aspect/cellAspect))))
}

// widgetLiveDwell is how long the pointer rests on a chart before it goes
// live, so sweeping across charts does not start their sessions.
const widgetLiveDwell = 80 * time.Millisecond

// widgetDwellMsg comes once the pointer could have rested on that visit.
type widgetDwellMsg struct{ pointer *chartPointer }

// chartPointer is where the pointer rests on a chart's image, for one visit.
type chartPointer struct {
	entry    *widgetEntry
	at       image.Point         // the transcript cell
	hit      chat.WidgetImageHit // that cell in the image box
	live     bool                // Pointer started the entry's session; leave rests it
	deferred bool                // dwell fired while the view was redrawing; resume once Still paints
	held     tea.MouseButton     // button pressed inside the painted frame and not yet released
}

// liveButtons maps the terminal's mouse buttons to a chart's.
var liveButtons = map[tea.MouseButton]viz.MouseButton{
	tea.MouseLeft:   viz.ButtonLeft,
	tea.MouseMiddle: viz.ButtonMiddle,
	tea.MouseRight:  viz.ButtonRight,
}

// mouse tracks the chart under the pointer, at hit if any. Resting on a chart,
// or clicking it, makes it live. The chart takes its clicks, which then never
// start a text selection, and its pointer input once live; the wheel always
// scrolls the transcript.
func (w *widgets) mouse(msg tea.MouseMsg, hit *chat.WidgetImageHit, at image.Point, g *graphics.Detection) (tea.Cmd, bool) {
	if _, wheel := msg.(tea.MouseWheelMsg); wheel {
		return nil, false
	}
	var e *widgetEntry
	if hit != nil {
		e = w.entries[hit.BlockID]
	}
	if e == nil || !w.canGoLive(e) {
		w.leave()
		return nil, false
	}
	var cmd tea.Cmd
	if p := w.pointer; p == nil || p.entry != e {
		w.leave()
		p = &chartPointer{entry: e, at: at, hit: *hit}
		w.pointer = p
		cmd = tea.Tick(widgetLiveDwell, func(time.Time) tea.Msg { return widgetDwellMsg{p} })
	} else {
		p.at, p.hit = at, *hit
	}
	cellAspect := g.CellAspect()
	switch msg := msg.(type) {
	case tea.MouseMotionMsg:
		w.send(viz.Move, tea.MouseNone, cellAspect)
	case tea.MouseClickMsg:
		if !w.pointer.live {
			// The press would land on a chart the user has yet to see live.
			w.goLive(g)
			return cmd, true
		}
		w.send(viz.Press, msg.Button, cellAspect)
	case tea.MouseReleaseMsg:
		w.send(viz.Release, msg.Button, cellAspect)
	}
	return cmd, true
}

// canGoLive reports whether the client can stream e's chart in place of the
// still it shows: the local browser drew it, it can still go live, and it is
// not loading.
func (w *widgets) canGoLive(e *widgetEntry) bool {
	if w.mode != viz.Browser || e.stored == nil || e.frame == nil || !e.frame.Local() || e.state == nil || e.state.Live == viz.LiveUnavailable {
		return false
	}
	switch e.state.Phase {
	case viz.Still, viz.Live:
		return true
	case viz.Loading, viz.Failed:
	}
	return false
}

// dwell makes the chart live once the pointer rested on that visit. If the
// chart is redrawing (e.g. a theme change), defer until the new still paints.
func (w *widgets) dwell(msg widgetDwellMsg, g *graphics.Detection) {
	p := w.pointer
	if p == nil || p != msg.pointer || p.live {
		return
	}
	if !w.canGoLive(p.entry) {
		p.deferred = true
		return
	}
	w.goLive(g)
}

// goLive starts the chart's session, capping screencast width to the box's
// physical pixels when known (leaving height uncapped so expanding cards stay
// crisp) and hovering where the pointer rests.
func (w *widgets) goLive(g *graphics.Detection) {
	w.pointer.live = true
	cellW, _ := g.CellSize()
	maxW := 0
	if cellW > 0 {
		maxW = w.pointer.entry.image.Columns * cellW
	}
	w.client.SetLiveSize(w.pointer.entry.view, maxW, 0)
	w.send(viz.Move, tea.MouseNone, g.CellAspect())
}

// send forwards the pointer to the live chart, at its place in the painted
// image. A press must land on the image; a move or release beside it lands on
// the image's edge.
func (w *widgets) send(kind viz.InputKind, button tea.MouseButton, cellAspect float64) {
	p := w.pointer
	if p == nil || !p.live {
		return
	}
	x, y := imageFraction(p.hit, p.entry.stored.Width(), p.entry.stored.Height(), cellAspect)
	if kind == viz.Press {
		if x < 0 || x > 1 || y < 0 || y > 1 {
			return
		}
		if p.held == tea.MouseNone && liveButtons[button] != viz.ButtonNone {
			p.held = button
		}
	}
	w.client.Pointer(p.entry.view, viz.Input{Kind: kind, X: min(max(x, 0), 1), Y: min(max(y, 0), 1), Button: liveButtons[button]})
	if kind == viz.Release && button != tea.MouseNone && button == p.held {
		p.held = tea.MouseNone
	}
}

// imageFraction maps a cell of an image box to its place in the width x
// height pixels the terminal fit in the box: centered, keeping their aspect.
// Cells are cellAspect times taller than wide.
func imageFraction(hit chat.WidgetImageHit, width, height int, cellAspect float64) (x, y float64) {
	boxWidth, boxHeight := float64(hit.Columns), float64(hit.Rows)*cellAspect
	scale := min(boxWidth/float64(width), boxHeight/float64(height))
	paintedWidth, paintedHeight := float64(width)*scale, float64(height)*scale
	x = (float64(hit.Col) + 0.5 - (boxWidth-paintedWidth)/2) / paintedWidth
	y = ((float64(hit.Row)+0.5)*cellAspect - (boxHeight-paintedHeight)/2) / paintedHeight
	return x, y
}

// leave ends the live session, if any, and forgets the pointer. The chart
// keeps its last live frame, which sync sizes its box to, until the still it
// rests at arrives.
func (w *widgets) leave() {
	if p := w.pointer; p != nil && p.live {
		w.client.Rest(p.entry.view)
	}
	w.pointer = nil
}

// reconcilePointer updates p.hit when p.entry itself refit its rows while live,
// or leaves if the pointer moved off or another relayout shifted the cell.
func (w *widgets) reconcilePointer(list *chat.List, cellAspect float64) bool {
	p := w.pointer
	if p == nil {
		return false
	}
	hit, ok := list.WidgetImageAt(p.at.X, p.at.Y)
	if ok && hit == p.hit {
		return false
	}
	if ok && p.live && hit.BlockID == p.hit.BlockID && hit.Columns == p.hit.Columns && p.entry.image.Rows != p.hit.Rows {
		p.hit = hit
		w.send(viz.Move, tea.MouseNone, cellAspect)
		return false
	}
	w.leave()
	return true
}

// colorHex is c as a CSS color, or "" when it is unset or transparent.
func colorHex(c color.Color) string {
	if c == nil {
		return ""
	}
	r, g, b, a := c.RGBA()
	if a == 0 {
		return ""
	}
	return fmt.Sprintf("#%02x%02x%02x", r>>8, g>>8, b>>8)
}
