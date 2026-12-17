package tui

import (
	"bytes"
	"cmp"
	"log/slog"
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
	Retry(viz.ViewID)
	SetTheme(viz.ViewID, viz.Theme)
	Events() <-chan viz.Event
	Close() error
}

const (
	// Images take four fifths of the transcript width, centered in a
	// full-width band, up to a compact chart.
	widgetMaxColumns = 80
	widgetMaxRows    = 16
	// Until a snapshot arrives, the box assumes a Datadog snapshot's aspect
	// ratio.
	widgetDefaultAspect = 450.0 / 820.0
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
	switch {
	case m.op.loggingOut() || m.loggedOut:
		// Until the program quits, nothing may start with revoked credentials.
		m.list.ClearWidgetViews()
		return m.terminal.images.Enqueue(graphics.Delete(m.widgets.release()...))
	case m.mode != ModeChat || m.frame.tooSmall:
		// Nobody sees the transcript: start nothing, keep what exists.
		return m.widgets.nextListen(m.terminal.images)
	}
	theme := viz.Theme{Dark: m.terminal.styles.IsDark}
	cmd := m.widgets.sync(m.terminal.images, m.list, m.widgetsInline(), theme, m.conversationEpoch, m.state.ConversationID)
	return tea.Batch(cmd, m.widgets.nextListen(m.terminal.images))
}

// applyWidgetEvent records the client's event and marks whether the next
// listen must wait for the terminal to finish writing the frame that
// syncWidgets enqueues.
func (m *Model) applyWidgetEvent(msg widgetEventMsg) tea.Cmd {
	if msg.event == nil || m.widgets.closed {
		return nil // closed, or quitting: never listen again
	}
	m.widgets.event(*msg.event)
	m.widgets.listening = false
	m.widgets.pace = msg.event.Frame != nil
	return nil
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

// event records a view's state and pixels; sync draws them.
func (w *widgets) event(ev viz.Event) {
	w.mode = ev.Mode
	for _, e := range w.entries {
		if e.view != ev.View {
			continue
		}
		e.state = &ev.State
		if ev.Frame != nil {
			e.frame = ev.Frame
		}
		return
	}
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
func (w *widgets) sync(images *graphics.Queue, list *chat.List, inline bool, theme viz.Theme, epoch uint64, conversationID string) tea.Cmd {
	if w.closed {
		return nil
	}
	var cmds []tea.Cmd
	if w.epoch != epoch {
		cmds = append(cmds, images.Enqueue(graphics.Delete(w.release()...)))
		w.epoch = epoch
	}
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
			view, cmd := w.view(images, e, inline, visible[block.ID], list.Width())
			cmds = append(cmds, cmd)
			views[block.ID] = view
		}
		if !list.SetWidgetViews(views) {
			break
		}
	}
	for id := range w.entries {
		if !live[id] {
			cmds = append(cmds, w.remove(images, id))
		}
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

func (w *widgets) view(images *graphics.Queue, e *widgetEntry, inline, visible bool, width int) (chat.WidgetView, tea.Cmd) {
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
		case viz.Retryable:
			view.Action, view.Link, view.Note = chat.WidgetRetry, fallback, e.state.Reason
		case viz.Failed:
			view.Note = e.state.Reason
		case viz.Loading, viz.Still, viz.Live:
		}
	}
	var cmd tea.Cmd
	if inline && (shows || e.frame != nil) {
		if e.frame != nil || phase == viz.Loading {
			var draw tea.Cmd
			view.Image, draw = e.place(e.frame, width, visible)
			cmd = images.Enqueue(draw)
		}
		if e.shown && phase == viz.Loading && e.frame == nil {
			view.Loading = "Rendering"
		}
	}
	if !inline && w.client != nil && w.mode == viz.Browser && e.request.LegacyWidget == nil && e.request.App.ResourceURI == viz.DatavizURI &&
		len(e.request.App.Result) > 0 && e.request.App.RelayHandle != "" && fallback == chat.WidgetNone {
		view.Note = "Requires a terminal with inline graphics."
	}
	view.Hidden = e.request.LegacyWidget == nil && view.Action == chat.WidgetNone && view.Link == chat.WidgetNone && view.Image.Rows == 0 && view.Loading == "" && view.Note == ""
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
	case chat.WidgetNone, chat.WidgetRetry:
		return ""
	}
	if err != nil {
		return ""
	}
	return target
}

// click retries the view or constructs the selected web destination.
func (w *widgets) click(hit chat.LinkHit) string {
	e := w.entries[hit.BlockID]
	if e == nil {
		return ""
	}
	switch hit.Action {
	case chat.WidgetWeb, chat.WidgetConversation:
		return w.webURL(e, hit.Action)
	case chat.WidgetRetry:
		w.client.Retry(e.view)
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
	if e.shown {
		w.client.Drop(e.view)
	}
	return e.image, e.stored != nil
}

// place sizes the box to the transcript width. When visible, it stores a new
// frame under the view's image ID, which replaces the pixels in place, or
// only re-places a stored one whose size changed. Without pixels the box is
// reserved at its final size.
func (e *widgetEntry) place(frame *viz.Snapshot, width int, visible bool) (graphics.Image, tea.Cmd) {
	aspect := widgetDefaultAspect
	if frame != nil {
		aspect = float64(frame.Height()) / float64(frame.Width())
	}
	// Cells are about twice as tall as wide.
	columns := max(1, min(widgetMaxColumns, width*4/5))
	box := graphics.Image{ID: e.image.ID, Columns: columns, Rows: max(4, min(widgetMaxRows, int(float64(columns)*aspect/2)))}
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
	return box, box.Transmit(frame.PNG())
}
