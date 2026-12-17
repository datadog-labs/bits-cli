package tui

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/kitty"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/agent/env"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tui/chat"
	"github.com/datadog-labs/bits-cli/internal/tui/graphics"
	"github.com/datadog-labs/bits-cli/internal/viz"
)

// widgetTestClient records the calls the transcript makes. Its events are
// closed: tests deliver each event with deliver.
type widgetTestClient struct {
	mode    viz.Mode
	shown   []viz.ViewID
	last    viz.Request // of the last Show
	dropped []viz.ViewID
	retried []viz.ViewID
	themes  []viz.Theme
	events  chan viz.Event // optional; nil returns a closed channel
	closed  bool
}

func (c *widgetTestClient) Mode() viz.Mode { return c.mode }

func (c *widgetTestClient) Show(id viz.ViewID, r viz.Request) {
	c.shown = append(c.shown, id)
	c.last = r
}

func (c *widgetTestClient) Drop(id viz.ViewID)  { c.dropped = append(c.dropped, id) }
func (c *widgetTestClient) Retry(id viz.ViewID) { c.retried = append(c.retried, id) }

func (c *widgetTestClient) SetTheme(_ viz.ViewID, t viz.Theme) { c.themes = append(c.themes, t) }

func (c *widgetTestClient) Events() <-chan viz.Event {
	if c.events != nil {
		return c.events
	}
	events := make(chan viz.Event)
	close(events)
	return events
}

func (c *widgetTestClient) Close() error { c.closed = true; return nil }

// deliver hands the model the client's event and returns what it wrote to
// the terminal.
func deliver(m *Model, ev viz.Event) string {
	_, cmd := m.Update(widgetEventMsg{&ev})
	return runWidgetTasks(m, cmd)
}

// still is view's event with a frame of the usual snapshot size.
func still(t *testing.T, view viz.ViewID, summary assistant.ViewSummary) viz.Event {
	t.Helper()
	return viz.Event{View: view, State: viz.State{Phase: viz.Still, Summary: summary}, Frame: snapshotOf(t, 820, 450)}
}

func snapshotOf(t *testing.T, width, height int) *viz.Snapshot {
	t.Helper()
	var data bytes.Buffer
	if err := png.Encode(&data, image.NewRGBA(image.Rect(0, 0, width, height))); err != nil {
		t.Fatal(err)
	}
	snapshot, err := viz.NewSnapshot(data.Bytes(), true)
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

// chartApp is a get_widget result rendering definition.
func chartApp(definition string) assistant.AppPayload {
	result := `{"structuredContent":{"source_tool":"get_widget","widget_definition":` + definition + `,"from_ts":1700000000,"to_ts":1700003600}}`
	return assistant.AppPayload{ResourceURI: viz.DatavizURI, Result: json.RawMessage(result), RelayHandle: "h"}
}

var (
	timeseries = chartApp(`{"type":"timeseries","title":"CPU"}`)
	toplist    = chartApp(`{"type":"toplist","title":"CPU"}`)
	incident   = assistant.AppPayload{ResourceURI: viz.DatavizURI, Result: json.RawMessage(`{"_meta":{"datadog/show_ui":{"view_spec":{"view":{"name":"incident_detail"}}}}}`)}
)

// widgetModel shows one app block; opened records URLs sent to the browser.
func widgetModel(t *testing.T, client *widgetTestClient, support graphics.Support, app assistant.AppPayload) (m *Model, id agent.BlockID, opened *[]string) {
	block := agent.Block{Kind: assistant.KindApp, App: &app}
	return widgetModelForBlock(t, client, support, block)
}

func widgetModelForBlock(t *testing.T, client *widgetTestClient, support graphics.Support, block agent.Block) (m *Model, id agent.BlockID, opened *[]string) {
	opened = new([]string)
	var visualizer Visualizer
	if client != nil {
		visualizer = client
	}
	m = New(Config{
		Engine:        agent.New(&spyBackend{t: t, webOrigin: "https://demo.datadoghq.com"}, agent.Config{}),
		Visualization: visualizer,
		OpenURL:       func(_ context.Context, u string) error { *opened = append(*opened, u); return nil },
	})
	m.mode = ModeChat
	m.terminal.graphics.Support = support
	m.state.ConversationID = "conv"
	id = agent.BlockID{Key: "widget"}
	block.ID, block.MessageID, block.Complete = id, "msg", true
	m.state.Blocks = []agent.Block{block}
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 40})
	m.syncTranscript()
	_, cmd := m.Update(struct{}{})
	runWidgetTasks(m, cmd)
	return m, id, opened
}

// clickWidget clicks the first cell offering action, as the user would;
// WidgetNone clicks a markdown link.
func clickWidget(t *testing.T, m *Model, action chat.WidgetAction) tea.Cmd {
	t.Helper()
	for y := range m.list.Height() {
		for x := range m.list.Width() {
			if hit, ok := m.list.LinkAt(x, y); ok && hit.Action == action {
				at := m.frame.transcript.Min.Add(image.Pt(x, y))
				m.selection.clicks.reset() // a separate click, not a double-click
				m.Update(tea.MouseClickMsg{Button: tea.MouseLeft, X: at.X, Y: at.Y})
				_, cmd := m.Update(tea.MouseReleaseMsg{Button: tea.MouseLeft, X: at.X, Y: at.Y})
				return cmd
			}
		}
	}
	t.Fatalf("no matching link in:\n%s", ansi.Strip(m.list.Document()))
	return nil
}

// widgetActions lists the distinct actions the transcript's cells offer.
func widgetActions(m *Model) []chat.WidgetAction {
	seen := map[chat.WidgetAction]bool{}
	var actions []chat.WidgetAction
	for y := range m.list.Height() {
		for x := range m.list.Width() {
			if hit, ok := m.list.LinkAt(x, y); ok && hit.Action != chat.WidgetNone && !seen[hit.Action] {
				seen[hit.Action] = true
				actions = append(actions, hit.Action)
			}
		}
	}
	return actions
}

// Each capability combination offers its best action on the title and image,
// with no action row and nothing that reads as an error.
func TestWidgetModes(t *testing.T) {
	for name, tc := range map[string]struct {
		client  *widgetTestClient
		support graphics.Support
		box     bool // and the view loads
	}{
		"no client":                      {},
		"links":                          {client: &widgetTestClient{mode: viz.Links}, support: graphics.Supported},
		"browser without graphics":       {client: &widgetTestClient{}, support: graphics.Unsupported},
		"snapshots without graphics":     {client: &widgetTestClient{mode: viz.Snapshots}, support: graphics.Unsupported},
		"browser inline":                 {client: &widgetTestClient{}, support: graphics.Supported, box: true},
		"snapshots inline":               {client: &widgetTestClient{mode: viz.Snapshots}, support: graphics.Supported, box: true},
		"probe pending":                  {client: &widgetTestClient{}, support: graphics.Unknown, box: true},
		"snapshots with a probe pending": {client: &widgetTestClient{mode: viz.Snapshots}, support: graphics.Unknown, box: true},
	} {
		t.Run(name, func(t *testing.T) {
			m, _, _ := widgetModel(t, tc.client, tc.support, timeseries)
			defer m.Detach()
			doc := ansi.Strip(m.list.Document())
			if actions := widgetActions(m); !slices.Equal(actions, []chat.WidgetAction{chat.WidgetWeb}) {
				t.Errorf("actions = %v, want the web sandbox", actions)
			}
			if strings.Contains(doc, "Rendering") != tc.box {
				t.Errorf("box shown = %v, want %v:\n%s", !tc.box, tc.box, doc)
			}
			for _, s := range []string{"Open", "Datadog", "unavailable", "Requires"} {
				if strings.Contains(doc, s) {
					t.Errorf("unexpected %q:\n%s", s, doc)
				}
			}
			if shown := tc.client != nil && len(tc.client.shown) == 1; shown != tc.box {
				t.Errorf("shown = %v, want %v", shown, tc.box)
			}
			// No run is active: a widget's spinner must not depend on one.
			if m.animClock.armed != tc.box {
				t.Errorf("animating = %v, want %v", m.animClock.armed, tc.box)
			}
		})
	}
}

func TestLegacyWidgetPresentation(t *testing.T) {
	var content assistant.Content
	if err := json.Unmarshal([]byte(`{"type":"widget_def","widget_def":{"type":"timeseries","title":"Legacy CPU","time":{"type":"fixed","from":1700000000123.0,"to":1700000030456.0}}}`), &content); err != nil {
		t.Fatal(err)
	}
	block := agent.Block{Kind: content.Kind(), Widget: content.Widget}
	for _, tc := range []struct {
		name    string
		client  *widgetTestClient
		support graphics.Support
	}{
		{"links", nil, graphics.Unsupported},
		{"snapshots without graphics", &widgetTestClient{mode: viz.Snapshots}, graphics.Unsupported},
		{"browser without graphics", &widgetTestClient{}, graphics.Unsupported},
		{"inline", &widgetTestClient{}, graphics.Supported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _, opened := widgetModelForBlock(t, tc.client, tc.support, block)
			defer m.Detach()
			if tc.support == graphics.Supported && (len(tc.client.shown) != 1 || tc.client.last.LegacyWidget == nil) {
				t.Fatalf("legacy view request = %+v", tc.client.last)
			}
			if doc := ansi.Strip(m.list.Document()); !strings.Contains(doc, "Legacy CPU") || strings.Contains(doc, "[unknown]") {
				t.Fatal(doc)
			}
			runWidgetTasks(m, clickWidget(t, m, chat.WidgetWeb))
			if len(*opened) != 1 {
				t.Fatalf("opened %v", *opened)
			}
			u, err := url.Parse((*opened)[0])
			if err != nil {
				t.Fatal(err)
			}
			if u.Path != "/dataviz/sandbox" || u.Query().Get("start") != "1700000000123" || u.Query().Get("end") != "1700000030456" {
				t.Fatalf("sandbox = %s", u)
			}
		})
	}

	// A rolling legacy chart resolves its window at click time rather than
	// using the timestamps captured when its event arrived.
	var liveContent assistant.Content
	if err := json.Unmarshal([]byte(`{"type":"widget_def","widget_def":{"type":"timeseries","title":"Rolling CPU","time":{"type":"live","value":4,"unit":"hour"}}}`), &liveContent); err != nil {
		t.Fatal(err)
	}
	client := &widgetTestClient{}
	m, id, opened := widgetModelForBlock(t, client, graphics.Supported, agent.Block{Kind: liveContent.Kind(), Widget: liveContent.Widget})
	defer m.Detach()
	stale := liveContent.Widget.Chart(time.Unix(1_700_000_000, 0))
	deliver(m, viz.Event{View: m.widgets.entries[id].view, Mode: viz.Snapshots, State: viz.State{Phase: viz.Still, Summary: assistant.ViewSummary{Title: "Rolling CPU", Chart: stale}}})
	runWidgetTasks(m, clickWidget(t, m, chat.WidgetWeb))
	if len(*opened) != 1 {
		t.Fatalf("opened %v", *opened)
	}
	u, err := url.Parse((*opened)[0])
	if err != nil {
		t.Fatal(err)
	}
	if u.Query().Get("end") == fmt.Sprint(stale.End.UnixMilli()) {
		t.Fatalf("rolling chart link kept stale event timestamp: %s", u)
	}
}

// A failure worth retrying offers Retry with its reason, and a client that
// turns to links moves every view to them.
func TestWidgetFailures(t *testing.T) {
	client := &widgetTestClient{}
	m, id, opened := widgetModel(t, client, graphics.Supported, timeseries)
	defer m.Detach()
	view := m.widgets.entries[id].view

	// The failure arrives after streaming pushed the widget off screen: its
	// spinner must still stop.
	long := strings.Repeat("line\n\n", 60)
	m.state.Blocks = append(m.state.Blocks, agent.Block{ID: agent.BlockID{Key: "text"}, Kind: assistant.KindText, Complete: true, Markdown: &assistant.MarkdownPayload{Content: long}})
	m.syncTranscript()
	m.Update(struct{}{})
	if _, visible := m.list.Widgets(); len(visible) != 0 || !m.animClock.armed {
		t.Fatal("test setup: widget should be off screen and still rendering")
	}
	deliver(m, viz.Event{View: view, State: viz.State{Phase: viz.Retryable, Reason: "Query failed.", Summary: timeseries.Summary()}})
	if m.animClock.armed {
		t.Fatal("an offscreen widget kept the animation clock running")
	}
	m.state.Blocks = m.state.Blocks[:1]
	m.syncTranscript()
	m.Update(struct{}{})
	if doc := ansi.Strip(m.list.Document()); !strings.Contains(doc, "Query failed.") || !strings.Contains(doc, "Open chart in Datadog") || !slices.Equal(widgetActions(m), []chat.WidgetAction{chat.WidgetRetry, chat.WidgetWeb}) {
		t.Fatalf("retryable failure not offered:\n%s", doc)
	}
	runWidgetTasks(m, clickWidget(t, m, chat.WidgetWeb))
	if len(*opened) != 1 || !strings.HasPrefix((*opened)[0], "https://demo.datadoghq.com/dataviz/sandbox?") {
		t.Fatalf("opened %q after a failed preview", *opened)
	}
	runWidgetTasks(m, clickWidget(t, m, chat.WidgetRetry))
	if !slices.Equal(client.retried, []viz.ViewID{view}) {
		t.Fatalf("retried %v", client.retried)
	}

	deliver(m, viz.Event{View: view, Mode: viz.Links, State: viz.State{Phase: viz.Failed, Reason: "This view can't be shown here.", Summary: timeseries.Summary()}})
	if doc := ansi.Strip(m.list.Document()); m.widgetsInline() || strings.Contains(doc, "can't be shown") || !slices.Equal(widgetActions(m), []chat.WidgetAction{chat.WidgetWeb}) {
		t.Fatalf("links mode shows:\n%s", doc)
	}
}

// Old work must not reach a replacement conversation or a newer revision.
func TestWidgetLifecycle(t *testing.T) {
	client := &widgetTestClient{}
	m, id, opened := widgetModel(t, client, graphics.Supported, timeseries)
	original := m.widgets.entries[id]

	m.state.Blocks[0].Rev++
	m.syncTranscript()
	m.Update(struct{}{})
	if m.widgets.entries[id] != original || len(client.shown) != 1 {
		t.Fatal("a revision with the same app replaced the entry")
	}
	m.state.Blocks[0].App = &toplist
	m.state.Blocks[0].Rev++
	m.syncTranscript()
	m.Update(struct{}{})
	replacement := m.widgets.entries[id]
	if replacement == original || replacement.view == original.view || !slices.Equal(client.dropped, []viz.ViewID{original.view}) ||
		!slices.Equal(client.shown, []viz.ViewID{original.view, replacement.view}) {
		t.Fatalf("a changed app did not replace the view: shown %v, dropped %v", client.shown, client.dropped)
	}
	// The old view's events change nothing.
	deliver(m, viz.Event{View: original.view, State: viz.State{Phase: viz.Retryable, Reason: "Old view."}})
	if strings.Contains(ansi.Strip(m.list.Document()), "Old view.") || replacement.state != nil || len(*opened) != 0 {
		t.Fatal("the old view's event reached the new one")
	}

	m.conversationEpoch++
	m.state.Blocks = nil
	m.syncTranscript()
	m.Update(struct{}{})
	if len(m.widgets.entries) != 0 || !slices.Contains(client.dropped, replacement.view) {
		t.Fatal("conversation change kept widget work")
	}
	m.Detach()
	if !client.closed {
		t.Fatal("client not closed")
	}
}

func TestStreamedAppAdoptsConversationID(t *testing.T) {
	for _, revise := range []bool{false, true} {
		t.Run(fmt.Sprintf("revised=%t", revise), func(t *testing.T) {
			client := &widgetTestClient{}
			m, id, _ := widgetModel(t, client, graphics.Supported, timeseries)
			defer m.Detach()
			m.widgets.release()
			m.state.ConversationID = ""
			m.Update(struct{}{})
			original := m.widgets.entries[id]

			m.state.ConversationID = "assigned"
			if revise {
				m.state.Blocks[0].Rev++
				m.syncTranscript()
			}
			m.Update(struct{}{})
			if m.widgets.entries[id] == original || !slices.Contains(client.dropped, original.view) {
				t.Fatal("conversation ID assignment kept the old view")
			}
			if client.last.ConversationID != "assigned" || client.last.MessageID != "msg" {
				t.Fatalf("restore keys = %q, %q", client.last.ConversationID, client.last.MessageID)
			}
		})
	}
}

// A still's pixels go to the terminal once, and leave with their widget.
func TestWidgetInlineImage(t *testing.T) {
	client := &widgetTestClient{}
	m, id, _ := widgetModel(t, client, graphics.Supported, timeseries)
	defer m.Detach()
	if raw := deliver(m, still(t, m.widgets.entries[id].view, timeseries.Summary())); !strings.Contains(raw, "a=T") {
		t.Fatal("the still was not transmitted")
	}
	if !strings.ContainsRune(m.list.Document(), kitty.Placeholder) || m.animClock.armed {
		t.Fatal("the still is not drawn, or its spinner kept running")
	}
	if _, cmd := m.Update(struct{}{}); strings.Contains(runWidgetTasks(m, cmd), "a=T") {
		t.Fatal("an unchanged still was transmitted again")
	}
	if _, cmd := m.Update(tea.WindowSizeMsg{Width: 60, Height: 40}); !strings.Contains(runWidgetTasks(m, cmd), "a=p") {
		t.Fatal("a resized still was not placed again without its pixels")
	}
	m.state.Blocks[0].App = &toplist
	m.state.Blocks[0].Rev++
	m.syncTranscript()
	old := m.widgets.entries[id].image.ID
	_, cmd := m.Update(struct{}{})
	if !strings.Contains(runWidgetTasks(m, cmd), fmt.Sprintf("a=d,d=I,i=%d", old)) {
		t.Fatal("the old revision's image was not deleted")
	}

	// Quitting frees what the terminal stores before the program stops writing.
	deliver(m, still(t, m.widgets.entries[id].view, toplist.Summary()))
	stored := m.widgets.entries[id].image.ID
	_, quit := m.quit()
	if raw := runWidgetTasks(m, quit); !strings.Contains(raw, fmt.Sprintf("a=d,d=I,i=%d", stored)) {
		t.Fatalf("quitting did not delete still %d: %q", stored, raw)
	}
	// Until the program stops, later messages start nothing again.
	if _, cmd := m.Update(struct{}{}); len(m.widgets.entries) != 0 || strings.Contains(runWidgetTasks(m, cmd), "a=T") {
		t.Fatal("work restarted while quitting")
	}
}

func TestFramePacingWaitsForDrain(t *testing.T) {
	ch := make(chan viz.Event, 1)
	client := &widgetTestClient{events: ch}
	m, id, _ := widgetModel(t, client, graphics.Supported, timeseries)
	defer m.Detach()
	view := m.widgets.entries[id].view
	ch <- still(t, view, timeseries.Summary())

	_, cmd := m.Update(widgetEventMsg{&viz.Event{
		View:  view,
		State: viz.State{Phase: viz.Still, Summary: timeseries.Summary()},
		Frame: snapshotOf(t, 820, 450),
	}})
	var raw tea.RawMsg
	var gotEvent bool
	var collect func(tea.Cmd)
	collect = func(c tea.Cmd) {
		if c == nil {
			return
		}
		switch msg := c().(type) {
		case tea.BatchMsg:
			for _, sub := range msg {
				collect(sub)
			}
		case tea.RawMsg:
			raw = msg
		case widgetEventMsg:
			gotEvent = true
		}
	}
	collect(cmd)
	if raw.Msg == "" {
		t.Fatal("frame event did not enqueue a Kitty write")
	}
	if gotEvent {
		t.Fatal("next listen fired before the Kitty write drained")
	}
	// Draining the write releases the paced listen command.
	drained, handled := m.terminal.images.Handle(raw)
	if !handled {
		t.Fatal("image queue did not handle its own write")
	}
	collect(drained)
	if !gotEvent {
		t.Fatal("draining the Kitty write did not release the next listen")
	}
}

// Switching the terminal theme keeps the view and its Kitty image slot, shows
// no loading badge over existing pixels, and defers offscreen views until seen.
func TestThemeSwitchKeepsViewAndSlot(t *testing.T) {
	client := &widgetTestClient{}
	m, id, _ := widgetModel(t, client, graphics.Supported, timeseries)
	defer m.Detach()
	entry := m.widgets.entries[id]
	slot := entry.image.ID
	deliver(m, still(t, entry.view, timeseries.Summary()))

	m.terminal.styles.IsDark = !m.terminal.styles.IsDark
	_, cmd := m.Update(struct{}{})
	if raw := runWidgetTasks(m, cmd); strings.Contains(raw, fmt.Sprintf("a=d,d=I,i=%d", slot)) {
		t.Fatalf("theme switch deleted image slot %d: %q", slot, raw)
	}
	if m.widgets.entries[id] != entry || len(client.dropped) != 0 || len(client.themes) != 1 || client.themes[0].Dark != m.terminal.styles.IsDark {
		t.Fatalf("entry kept=%v dropped=%v themes=%+v", m.widgets.entries[id] == entry, client.dropped, client.themes)
	}
	deliver(m, viz.Event{View: entry.view, Mode: viz.Browser, State: viz.State{Phase: viz.Loading, Summary: timeseries.Summary()}})
	if doc := ansi.Strip(m.list.Document()); strings.Contains(doc, "Rendering") {
		t.Fatalf("theme reload flashed Rendering over existing pixels:\n%s", doc)
	}
	if raw := deliver(m, still(t, entry.view, timeseries.Summary())); !strings.Contains(raw, fmt.Sprintf("i=%d", slot)) || strings.Contains(raw, "a=d") {
		t.Fatalf("rethemed still did not repaint slot %d in place: %q", slot, raw)
	}
}

func TestOffscreenThemeDeferred(t *testing.T) {
	client := &widgetTestClient{}
	m, id, _ := widgetModel(t, client, graphics.Supported, timeseries)
	defer m.Detach()
	deliver(m, still(t, m.widgets.entries[id].view, timeseries.Summary()))

	// Push the widget above the viewport so it is offscreen.
	m.state.Blocks = append(m.state.Blocks, agent.Block{
		ID:       agent.BlockID{Key: "filler"},
		Kind:     assistant.KindText,
		Complete: true,
		Markdown: &assistant.MarkdownPayload{Content: strings.Repeat("filler\n\n", 80)},
	})
	m.syncTranscript()
	m.list.ScrollToBottom()
	m.terminal.styles.IsDark = !m.terminal.styles.IsDark
	m.Update(struct{}{})
	if len(client.themes) != 0 {
		t.Fatalf("offscreen view called SetTheme early: %+v", client.themes)
	}
	m.list.ScrollToTop()
	m.Update(struct{}{})
	if len(client.themes) != 1 || client.themes[0].Dark != m.terminal.styles.IsDark {
		t.Fatalf("scrolled-in view themes = %+v", client.themes)
	}
}

// A restore replaces the app's summary: a saved app has no result to title
// it, and a live app restored on retry may bring a new chart.
func TestRestoredAppTakesItsTitle(t *testing.T) {
	for _, tc := range []struct {
		name, before string
		app          assistant.AppPayload
	}{
		{"saved", "Datadog view", assistant.AppPayload{ResourceURI: viz.DatavizURI, Restorable: true}},
		{"live", "Old", chartApp(`{"type":"timeseries","title":"Old"}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, id, _ := widgetModel(t, &widgetTestClient{}, graphics.Supported, tc.app)
			defer m.Detach()
			if doc := ansi.Strip(m.list.Document()); !strings.Contains(doc, tc.before) {
				t.Fatalf("view before restore:\n%s", doc)
			}
			deliver(m, still(t, m.widgets.entries[id].view, timeseries.Summary()))
			if doc := ansi.Strip(m.list.Document()); !strings.Contains(doc, "CPU") || strings.Contains(doc, tc.before) {
				t.Fatalf("restored app view:\n%s", doc)
			}
		})
	}
}

func TestWidgetWithoutLocalPresentation(t *testing.T) {
	saved := assistant.AppPayload{ResourceURI: viz.DatavizURI, Restorable: true}
	savedIncident := incident
	savedIncident.Restorable = true
	withoutRelay := timeseries
	withoutRelay.RelayHandle = ""
	for _, tc := range []struct {
		name     string
		app      assistant.AppPayload
		client   *widgetTestClient
		support  graphics.Support
		noOrigin bool
		action   chat.WidgetAction
		target   string
	}{
		{name: "saved app without renderer", app: saved, action: chat.WidgetConversation, target: "https://demo.datadoghq.com/bits/chat/conv"},
		{name: "saved app with snapshots and no graphics", app: saved, client: &widgetTestClient{mode: viz.Snapshots}, support: graphics.Unsupported, action: chat.WidgetConversation, target: "https://demo.datadoghq.com/bits/chat/conv"},
		{name: "saved incident with snapshots", app: savedIncident, client: &widgetTestClient{mode: viz.Snapshots}, support: graphics.Supported, action: chat.WidgetConversation, target: "https://demo.datadoghq.com/bits/chat/conv"},
		{name: "unsaved incident with snapshots", app: incident, client: &widgetTestClient{mode: viz.Snapshots}, support: graphics.Supported},
		{name: "unsaved incident without relay", app: incident, client: &widgetTestClient{}, support: graphics.Supported},
		{name: "saved app without web origin", app: saved, noOrigin: true},
		{name: "relayless chart without graphics", app: withoutRelay, client: &widgetTestClient{}, support: graphics.Unsupported, action: chat.WidgetWeb, target: "https://demo.datadoghq.com/dataviz/sandbox?"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, _, opened := widgetModel(t, tc.client, tc.support, tc.app)
			defer m.Detach()
			if tc.noOrigin {
				m.widgets.origin = ""
				m.Update(struct{}{})
			}
			if tc.client != nil && len(tc.client.shown) != 0 {
				t.Fatal("a view without a picture was shown")
			}
			if tc.action == chat.WidgetNone {
				m.list.SetHeader("")
				if doc := ansi.Strip(m.list.Document()); doc != "" || len(widgetActions(m)) != 0 {
					t.Fatalf("hidden view occupies space or takes clicks: %q", doc)
				}
				return
			}
			if tc.action == chat.WidgetConversation {
				title := tc.app.Summary().Title
				if title == "" {
					title = "Datadog view"
				}
				if doc := ansi.Strip(m.list.Document()); !strings.Contains(doc, title+" · Open conversation ↗") {
					t.Fatalf("conversation action not on the title row: %q", doc)
				}
			}
			if actions := widgetActions(m); !slices.Equal(actions, []chat.WidgetAction{tc.action}) {
				t.Fatalf("actions = %v, want %v", actions, tc.action)
			}
			runWidgetTasks(m, clickWidget(t, m, tc.action))
			if len(*opened) != 1 || !strings.HasPrefix((*opened)[0], tc.target) {
				t.Fatalf("opened %q, want %s", *opened, tc.target)
			}
		})
	}
}

// A relayed app the browser could show, with nowhere else to go, says what
// the terminal lacks.
func TestRequiresInlineGraphicsNote(t *testing.T) {
	relayed := incident
	relayed.RelayHandle = "h"
	for name, tc := range map[string]struct {
		client *widgetTestClient
		app    assistant.AppPayload
		note   bool
	}{
		"browser":         {&widgetTestClient{}, relayed, true},
		"snapshots":       {&widgetTestClient{mode: viz.Snapshots}, relayed, false},
		"chart":           {&widgetTestClient{}, timeseries, false},
		"without relay":   {&widgetTestClient{}, incident, false},
		"without browser": {nil, relayed, false},
	} {
		t.Run(name, func(t *testing.T) {
			m, _, _ := widgetModel(t, tc.client, graphics.Unsupported, tc.app)
			defer m.Detach()
			if note := strings.Contains(ansi.Strip(m.list.Document()), "Requires a terminal with inline graphics."); note != tc.note {
				t.Fatalf("note = %v, want %v:\n%s", note, tc.note, ansi.Strip(m.list.Document()))
			}
		})
	}
}

// A saved app's view offers its conversation until a restore names a chart,
// which then opens in the sandbox.
func TestSavedAppPreviewKeepsConversationUntilRestored(t *testing.T) {
	for _, tc := range []struct {
		name   string
		event  viz.Event
		title  string
		action chat.WidgetAction
	}{
		{"chart", still(t, 1, timeseries.Summary()), "CPU", chat.WidgetWeb},
		{"product card", viz.Event{View: 1, State: viz.State{Phase: viz.Failed, Reason: "This view can't be shown here.", Summary: incident.Summary()}}, "Incident detail", chat.WidgetConversation},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &widgetTestClient{mode: viz.Snapshots}
			m, _, _ := widgetModel(t, client, graphics.Supported, assistant.AppPayload{ResourceURI: viz.DatavizURI, Restorable: true})
			defer m.Detach()
			if len(client.shown) != 1 || !slices.Equal(widgetActions(m), []chat.WidgetAction{chat.WidgetConversation}) {
				t.Fatalf("loading saved app offers %v", widgetActions(m))
			}
			if client.last.ConversationID != "conv" || client.last.MessageID != "msg" {
				t.Fatalf("restore keys = %q, %q", client.last.ConversationID, client.last.MessageID)
			}
			deliver(m, tc.event)
			if actions := widgetActions(m); !slices.Equal(actions, []chat.WidgetAction{tc.action}) {
				t.Fatalf("restored view offers %v, want %v", actions, tc.action)
			}
			if doc := ansi.Strip(m.list.Document()); !strings.Contains(doc, tc.title) {
				t.Fatalf("restored view:\n%s", doc)
			}
		})
	}
}

// A rich definition makes a sandbox URL longer than any OSC 8 hyperlink or web
// link check allows; the action must still open it whole.
func TestLargeWidgetLinkOpens(t *testing.T) {
	random := make([]byte, 12<<10)
	if _, err := rand.Read(random); err != nil {
		t.Fatal(err)
	}
	note := chartApp(fmt.Sprintf(`{"type":"note","content":%q}`, hex.EncodeToString(random)))
	m, _, opened := widgetModel(t, nil, graphics.Unsupported, note)
	runWidgetTasks(m, clickWidget(t, m, chat.WidgetWeb))
	if len(*opened) != 1 || !strings.HasPrefix((*opened)[0], "https://demo.datadoghq.com/dataviz/sandbox?") || len((*opened)[0]) <= 8<<10 {
		t.Fatalf("opened %d URLs", len(*opened))
	}
}

// runWidgetTasks runs cmd, applies the client's events and the image queue's
// writes it yields, and returns the raw terminal output written along the
// way.
func runWidgetTasks(m *Model, cmd tea.Cmd) string {
	if cmd == nil || isTickCmd(cmd) {
		return ""
	}
	var raw strings.Builder
	switch msg := cmd().(type) {
	case tea.BatchMsg:
		for _, c := range msg {
			raw.WriteString(runWidgetTasks(m, c))
		}
	case tea.RawMsg:
		fmt.Fprint(&raw, msg.Msg)
		_, next := m.Update(msg)
		raw.WriteString(runWidgetTasks(m, next))
	case widgetEventMsg:
		_, next := m.Update(msg)
		raw.WriteString(runWidgetTasks(m, next))
	case tea.QuitMsg:
	}
	return raw.String()
}

func TestTurnCapabilities(t *testing.T) {
	finishTurn := func(t *testing.T, m *Model) {
		t.Helper()
		if m.op.run == 0 {
			t.Fatal("turn did not start")
		}
		for ev := range agent.Follow(m.events, m.op.run) {
			if ev.Err != nil {
				t.Fatal(ev.Err)
			}
			m.Update(engineEventMsg{ev: ev})
		}
	}

	t.Run("unknown graphics falls back to environment before probe settles", func(t *testing.T) {
		terminalEnv(t, nil)
		t.Setenv("TERM", "xterm-ghostty")
		backend := &skillRecordingBackend{}
		e := agent.New(backend, agent.Config{UserContext: env.UserContext(nil, "")})
		t.Cleanup(e.Close)
		m := New(Config{Engine: e, Visualization: &widgetTestClient{}, InitialPrompt: "show cpu"})
		t.Cleanup(m.Detach)

		m.Init()
		finishTurn(t, m)
		if !strings.Contains(backend.opts.CustomUserContext, "<visualizations>supported</visualizations>") {
			t.Fatalf("initial turn context:\n%s\nwant <visualizations>supported</visualizations>", backend.opts.CustomUserContext)
		}
	})

	t.Run("supported when confirmed, unsupported once views turn to links", func(t *testing.T) {
		terminalEnv(t, nil)
		backend := &skillRecordingBackend{}
		e := agent.New(backend, agent.Config{UserContext: env.UserContext(nil, "")})
		t.Cleanup(e.Close)
		m := New(Config{Engine: e, Visualization: &widgetTestClient{}})
		t.Cleanup(m.Detach)

		// Confirmed graphics sends supported even without terminal env vars (e.g. Rex over SSH).
		m.terminal.graphics.Support = graphics.Supported
		m.startTurn(e.StartTurn, agent.TurnInput{Message: "first"})
		finishTurn(t, m)
		if !strings.Contains(backend.opts.CustomUserContext, "<visualizations>supported</visualizations>") {
			t.Fatalf("first turn context:\n%s\nwant <visualizations>supported</visualizations>", backend.opts.CustomUserContext)
		}

		deliver(m, viz.Event{View: 1, Mode: viz.Links})
		m.startTurn(e.StartTurn, agent.TurnInput{Message: "second"})
		finishTurn(t, m)
		if !strings.Contains(backend.opts.CustomUserContext, "<visualizations>unsupported</visualizations>") {
			t.Fatalf("second turn context:\n%s\nwant <visualizations>unsupported</visualizations>", backend.opts.CustomUserContext)
		}
	})

	t.Run("unsupported without renderer even when graphics confirmed", func(t *testing.T) {
		terminalEnv(t, nil)
		backend := &skillRecordingBackend{}
		e := agent.New(backend, agent.Config{UserContext: env.UserContext(nil, "")})
		t.Cleanup(e.Close)
		m := New(Config{Engine: e})
		t.Cleanup(m.Detach)

		m.terminal.graphics.Support = graphics.Supported
		m.startTurn(e.StartTurn, agent.TurnInput{Message: "hi"})
		finishTurn(t, m)
		if !strings.Contains(backend.opts.CustomUserContext, "<visualizations>unsupported</visualizations>") {
			t.Fatalf("turn context without renderer:\n%s\nwant <visualizations>unsupported</visualizations>", backend.opts.CustomUserContext)
		}
	})
}
