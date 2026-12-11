package tui

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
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

// widgetMode is how much of a widget this setup can show.
type widgetMode uint8

const (
	widgetLink   widgetMode = iota // no renderer, or nothing it can show: a link to the web sandbox
	widgetPane                     // a panel without terminal images: open the panel
	widgetInline                   // terminal images: an inline preview, and the panel if any
)

const (
	// Images take four fifths of the transcript width, centered in a
	// full-width band, up to a compact chart.
	widgetMaxColumns = 80
	widgetMaxRows    = 16
	// Cap per-collection server snapshots to avoid vertical sprawl and
	// saturating the snapshot pool on multi-chart execute_code runs.
	widgetMaxCollectionSnapshots = 4
	// Until a snapshot arrives, the box assumes ddviz's usual aspect ratio.
	widgetDefaultAspect = 450.0 / 820.0
)

// widgetMode is the only place capabilities combine. A pending probe counts as
// inline, so the box is reserved before the terminal answers.
func (m *Model) widgetMode() widgetMode {
	switch {
	case m.widgets.client == nil || m.widgets.unavailable:
		return widgetLink
	case m.graphics.Support == graphics.Unsupported && !m.widgets.client.Interactive():
		return widgetLink
	case m.graphics.Support == graphics.Unsupported:
		return widgetPane
	default:
		return widgetInline
	}
}

func (m *Model) turnCapabilities() env.Capabilities {
	if m.widgetMode() != widgetInline {
		return env.Capabilities{}
	}
	switch m.graphics.Support {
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
		return m.widgets.images.Enqueue(graphics.Delete(m.widgets.release()...))
	case m.mode != ModeChat || m.frame.tooSmall:
		// Nobody sees the transcript: start nothing, keep what exists.
		return nil
	}
	return m.widgets.sync(m.list, m.widgetMode(), m.styles.IsDark, m.conversationEpoch, m.state.ConversationID)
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
	if m.graphics.Support == graphics.Supported {
		images = append(images, graphics.Image{ID: splash.ImageID})
	}
	queue := &m.widgets.images
	return tea.Batch(queue.Enqueue(m.reconcilePointerShape()), queue.Enqueue(graphics.Delete(images...)), queue.DrainThen(quit))
}

// widgets owns app operations and stored images for the transcript.
type widgets struct {
	images      graphics.Queue
	client      viz.Client // nil: links only
	origin      string     // web app origin for sandbox links, "" if unknown
	unavailable bool       // the renderer turned out not to run; links for the session
	closed      bool       // quitting: nothing starts again
	entries     map[agent.BlockID]*widgetEntry
	epoch       uint64
	nextID      int
}

// widgetSlot owns one card's summary, controller, and stored terminal image.
type widgetSlot struct {
	summary    assistant.ViewSummary
	controller *viz.Controller
	image      graphics.Image
	snapshot   *viz.Snapshot
}

// widgetEntry is one app revision: its operations and stored images.
type widgetEntry struct {
	rev int
	// request captures the first payload and theme for this block revision.
	request viz.Request
	widgetSlot
	// items holds per-chart snapshot slots when a multi-view collection expands
	// in snapshot mode.
	items []widgetSlot
}

// sync reconciles every app block with its operations and view, so heights
// never change on scroll and finished work stops its spinner. Only visible
// blocks start renders and send pixels.
func (w *widgets) sync(list *chat.List, mode widgetMode, dark bool, epoch uint64, conversationID string) tea.Cmd {
	if w.closed {
		return nil
	}
	var cmds []tea.Cmd
	if w.epoch != epoch {
		cmds = append(cmds, w.images.Enqueue(graphics.Delete(w.release()...)))
		w.epoch = epoch
	}
	live := make(map[agent.BlockID]bool)
	// A second pass catches a widget that a resized box moved into view.
	for range 2 {
		blocks, visible := list.Widgets()
		views := make(map[agent.BlockID][]chat.WidgetView, len(blocks))
		for _, block := range blocks {
			if !block.Complete || (block.App == nil && block.Widget == nil) {
				continue
			}
			live[block.ID] = true
			e, cmd := w.entry(block, conversationID, dark)
			cmds = append(cmds, cmd)
			cards, cmd := w.view(e, mode, visible[block.ID], list.Width())
			cmds = append(cmds, cmd)
			views[block.ID] = cards
		}
		if !list.SetWidgetViews(views) {
			break
		}
	}
	for id := range w.entries {
		if !live[id] {
			cmds = append(cmds, w.remove(id))
		}
	}
	return tea.Batch(cmds...)
}

// webAction uses the single-chart contract or the saved app's conversation
// identity. The app does not need to be restored to open its conversation.
func (w *widgets) webAction(e *widgetEntry) chat.WidgetAction {
	if w.origin == "" {
		return chat.WidgetNone
	}
	if e.summary.Chart != nil && (e.request.LegacyWidget != nil || e.request.App.ResourceURI == viz.DatavizURI) {
		return chat.WidgetWeb
	}
	if e.request.CanRestore() {
		return chat.WidgetConversation
	}
	return chat.WidgetNone
}

func (w *widgets) view(e *widgetEntry, mode widgetMode, visible bool, width int) ([]chat.WidgetView, tea.Cmd) {
	request := e.request
	var state viz.State
	if e.controller != nil {
		request.App = e.controller.App()
		state = e.controller.State()
	}
	app := request.App
	hasResult := len(app.Result) > 0
	local := mode != widgetLink && w.client.Interactive()
	supported := app.ResourceURI == viz.DatavizURI
	if mode == widgetInline && !local && supported && request.LegacyWidget == nil && len(e.summary.Items) > 0 {
		if cards, cmd, ok := w.collectionView(e, request, visible, width); ok {
			return cards, cmd
		}
	}
	view := chat.WidgetView{Title: e.summary.Title}
	canOpen := local && supported && (hasResult && app.RelayHandle != "" || request.CanRestore())
	canSnapshot := !local && supported && (e.summary.Chart != nil || !hasResult && request.CanRestore())
	if request.LegacyWidget != nil {
		view.Title = cmp.Or(view.Title, "Widget")
		canOpen = local && e.summary.Chart != nil
		canSnapshot = !local && e.summary.Chart != nil
	}
	preview := mode == widgetInline && (canOpen || canSnapshot)

	var cmd tea.Cmd
	if (canOpen || preview) && e.controller == nil {
		e.controller = viz.NewController(w.client, e.request)
	}
	if preview && visible && state.Render.Phase == viz.Idle {
		cmd = widgetTask(e.controller.Render(context.Background()))
		state = e.controller.State()
	}
	fallback := w.webAction(e)
	view.Note = failureReason(state.Open)
	switch {
	case state.Open.Phase == viz.Loading:
		view.Loading = "Opening"
	case preview && state.Render.Phase != viz.Idle && state.CanRender():
		view.Action, view.Link = chat.WidgetRetry, fallback
	case canOpen && state.CanOpen():
		view.Action = chat.WidgetOpen
	default:
		view.Action = fallback
	}
	if mode == widgetInline && (preview || state.Image != nil) {
		if state.Image != nil || state.Render.Phase == viz.Loading || state.Render.Phase == viz.Idle {
			var draw tea.Cmd
			view.Image, draw = e.place(state.Image, width, visible)
			cmd = tea.Batch(cmd, w.images.Enqueue(draw))
		}
		if view.Loading == "" && state.Render.Phase == viz.Loading {
			view.Loading = "Rendering"
		}
		if view.Note == "" {
			view.Note = failureReason(state.Render)
		}
	}
	if request.LegacyWidget == nil && view.Action == chat.WidgetNone && view.Link == chat.WidgetNone && view.Image.Rows == 0 && view.Loading == "" && view.Note == "" {
		return nil, cmd
	}
	return []chat.WidgetView{view}, cmd
}

// collectionView expands a multi-view app into per-chart server-side snapshot
// cards when running in snapshot mode, with a conversation link footer for any
// non-chart or capped views.
func (w *widgets) collectionView(e *widgetEntry, request viz.Request, visible bool, width int) ([]chat.WidgetView, tea.Cmd, bool) {
	var skipped []assistant.ViewSummary
	init := len(e.items) == 0
	shown := 0
	for _, item := range e.summary.Items {
		if item.Chart != nil && shown < widgetMaxCollectionSnapshots {
			if init {
				e.items = append(e.items, widgetSlot{summary: item, image: w.newImage()})
			}
			shown++
		} else {
			skipped = append(skipped, item)
		}
	}
	if len(e.items) == 0 {
		return nil, nil, false
	}

	var cmds []tea.Cmd
	cards := make([]chat.WidgetView, 0, len(e.items)+1)
	fallback := chat.WidgetNone
	if w.origin != "" {
		fallback = chat.WidgetWeb
	}
	for i := range e.items {
		slot := &e.items[i]
		if slot.controller == nil {
			req := request
			req.Chart = slot.summary.Chart
			slot.controller = viz.NewController(w.client, req)
		}
		state := slot.controller.State()
		if visible && state.Render.Phase == viz.Idle {
			cmds = append(cmds, widgetTask(slot.controller.Render(context.Background())))
			state = slot.controller.State()
		}
		child := chat.WidgetView{Title: slot.summary.Title}
		if state.Render.Phase != viz.Idle && state.CanRender() {
			child.Action, child.Link = chat.WidgetRetry, fallback
		} else {
			child.Action = fallback
		}
		if state.Image != nil || state.Render.Phase == viz.Loading || state.Render.Phase == viz.Idle {
			var draw tea.Cmd
			child.Image, draw = slot.place(state.Image, width, visible)
			cmds = append(cmds, w.images.Enqueue(draw))
		}
		if state.Render.Phase == viz.Loading {
			child.Loading = "Rendering"
		}
		child.Note = failureReason(state.Render)
		cards = append(cards, child)
	}
	if len(skipped) > 0 && w.origin != "" && request.CanRestore() {
		title := fmt.Sprintf("%d more views", len(skipped))
		if len(skipped) == 1 {
			title = cmp.Or(skipped[0].Title, "1 more view")
		}
		cards = append(cards, chat.WidgetView{Title: title, Action: chat.WidgetConversation})
	}
	return cards, tea.Batch(cmds...), true
}

func (w *widgets) newImage() graphics.Image {
	w.nextID++
	return graphics.Image{ID: 0xB10000 + w.nextID}
}

// entry returns the block's current entry, replacing one whose view changed.
func (w *widgets) entry(block agent.Block, conversationID string, dark bool) (*widgetEntry, tea.Cmd) {
	e := w.entries[block.ID]
	request := viz.Request{LegacyWidget: block.Widget, ConversationID: conversationID, MessageID: block.MessageID, Dark: dark}
	if block.App != nil {
		request.App = *block.App // revisions replace payloads without mutating them
	}
	// A newly assigned conversation ID lets an existing app be restored.
	if e != nil && e.request.ConversationID == conversationID && (e.rev == block.Rev || sameView(e.request, request)) {
		e.rev = block.Rev
		return e, nil
	}
	cmd := w.remove(block.ID)
	if w.entries == nil {
		w.entries = make(map[agent.BlockID]*widgetEntry)
	}
	summary := request.App.Summary()
	if block.Widget != nil {
		summary = assistant.ViewSummary{Title: block.Widget.Title, Chart: block.Widget.Chart(time.Now())}
	}
	e = &widgetEntry{
		rev:     block.Rev,
		request: request,
		widgetSlot: widgetSlot{
			summary: summary,
			image:   w.newImage(),
		},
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

// apply routes a completion to its controller. A helper that cannot run
// switches every widget to links rather than failing them one by one. When
// that answers an Open, it returns the web page to open instead, so the
// click still goes somewhere.
func (w *widgets) apply(done viz.Completion) string {
	for _, e := range w.entries {
		if e.controller != nil {
			// Only an Open in flight can answer the click; a snapshot marking its
			// widget not interactive leaves an idle Open, a limit of that widget.
			opening := e.controller.State().Open.Phase == viz.Loading
			if e.controller.Apply(done) {
				// A restore can supply a title and chart definition for a saved app.
				if app := e.controller.App(); len(app.Result) > 0 {
					e.summary = app.Summary()
				}
				state := e.controller.State()
				openFailed := opening && state.Open.Phase == viz.Unavailable
				if state.Render.Phase == viz.Unavailable || openFailed {
					w.unavailable = true
				}
				if openFailed {
					return w.webURL(e, e.summary.Chart, w.webAction(e))
				}
				return ""
			}
		}
		for i := range e.items {
			if e.items[i].controller == nil || !e.items[i].controller.Apply(done) {
				continue
			}
			if e.items[i].controller.State().Render.Phase == viz.Unavailable {
				w.unavailable = true
			}
			return ""
		}
	}
	return ""
}

func (w *widgets) webURL(e *widgetEntry, chart *assistant.Chart, action chat.WidgetAction) string {
	var target string
	var err error
	switch action {
	case chat.WidgetWeb:
		if e.request.LegacyWidget != nil {
			chart = e.request.LegacyWidget.Chart(time.Now())
		}
		if chart == nil {
			return ""
		}
		target, err = viz.SandboxURL(w.origin, *chart)
	case chat.WidgetConversation:
		target, err = browser.ConversationURL(w.origin, e.request.ConversationID)
	case chat.WidgetNone, chat.WidgetOpen, chat.WidgetRetry:
		return ""
	}
	if err != nil {
		return ""
	}
	return target
}

// click starts the operation or constructs the selected web destination.
func (w *widgets) click(hit chat.LinkHit) (tea.Cmd, string) {
	e := w.entries[hit.BlockID]
	if e == nil {
		return nil, ""
	}
	slot := &e.widgetSlot
	if len(e.items) > 0 {
		if hit.WidgetIndex >= 0 && hit.WidgetIndex < len(e.items) {
			slot = &e.items[hit.WidgetIndex]
		} else if hit.Action == chat.WidgetConversation {
			return nil, w.webURL(e, nil, hit.Action)
		} else {
			return nil, ""
		}
	}
	switch hit.Action {
	case chat.WidgetWeb, chat.WidgetConversation:
		return nil, w.webURL(e, slot.summary.Chart, hit.Action)
	case chat.WidgetOpen, chat.WidgetRetry:
		if slot.controller == nil {
			return nil, ""
		}
		if hit.Action == chat.WidgetRetry {
			return widgetTask(slot.controller.Render(context.Background())), ""
		}
		return widgetTask(slot.controller.Open(context.Background())), ""
	case chat.WidgetNone:
	}
	return nil, ""
}

// release drops every entry, canceling its work, and returns the images the
// terminal still stores for them.
func (w *widgets) release() []graphics.Image {
	var stored []graphics.Image
	for id := range w.entries {
		stored = append(stored, w.drop(id)...)
	}
	return stored
}

// close releases the client once the program has stopped. Images must be
// freed before that, by quitWith.
func (w *widgets) close() {
	w.release()
	if w.client != nil {
		_ = w.client.Close()
	}
}

func (w *widgets) remove(id agent.BlockID) tea.Cmd {
	images := w.drop(id)
	if len(images) == 0 {
		return nil
	}
	return w.images.Enqueue(graphics.Delete(images...))
}

// drop removes an entry without scheduling a terminal write. release collects
// those writes into one deletion command.
func (w *widgets) drop(id agent.BlockID) []graphics.Image {
	e := w.entries[id]
	if e == nil {
		return nil
	}
	delete(w.entries, id)
	var stored []graphics.Image
	if e.controller != nil {
		e.controller.Close()
	}
	if e.snapshot != nil {
		stored = append(stored, e.image)
	}
	for i := range e.items {
		if e.items[i].controller != nil {
			e.items[i].controller.Close()
		}
		if e.items[i].snapshot != nil {
			stored = append(stored, e.items[i].image)
		}
	}
	return stored
}

// place sizes the box to the transcript width. When visible, it stores a new
// snapshot, or only re-places a stored one whose size changed. Without pixels
// the box is reserved at its final size.
func (s *widgetSlot) place(snapshot *viz.Snapshot, width int, visible bool) (graphics.Image, tea.Cmd) {
	aspect := widgetDefaultAspect
	if snapshot != nil {
		aspect = float64(snapshot.Height()) / float64(snapshot.Width())
	}
	// Cells are about twice as tall as wide.
	columns := max(1, min(widgetMaxColumns, width*4/5))
	box := graphics.Image{ID: s.image.ID, Columns: columns, Rows: max(4, min(widgetMaxRows, int(float64(columns)*aspect/2)))}
	if snapshot == nil {
		box.ID = 0
		return box, nil
	}
	if snapshot == s.snapshot && box == s.image {
		return box, nil
	}
	if !visible {
		box.ID = 0
		return box, nil
	}
	resized := snapshot == s.snapshot
	s.image, s.snapshot = box, snapshot
	if resized {
		return box, box.Place()
	}
	return box, box.Transmit(snapshot.PNG())
}

func widgetTask(task viz.Task) tea.Cmd {
	if task == nil {
		return nil
	}
	return func() tea.Msg { return task() }
}

// failureReason is shown only for failures; unsupported setups degrade
// silently through widgetMode.
func failureReason(s viz.Status) string {
	if s.Phase != viz.Failed {
		return ""
	}
	if s.Reason == "" {
		return "Visualization could not be loaded."
	}
	return s.Reason
}
