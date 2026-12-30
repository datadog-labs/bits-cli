package tui

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"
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
	mode      viz.Mode
	shown     []viz.ViewID
	last      viz.Request // of the last Show
	dropped   []viz.ViewID
	themes    []viz.Theme
	liveSizes []image.Point // every SetLiveSize, for any view
	inputs    []viz.Input   // every Pointer, for any view
	rested    []viz.ViewID
	events    chan viz.Event // optional; nil returns a closed channel
	closed    bool
}

func (c *widgetTestClient) Mode() viz.Mode { return c.mode }

func (c *widgetTestClient) Show(id viz.ViewID, r viz.Request) {
	c.shown = append(c.shown, id)
	c.last = r
}

func (c *widgetTestClient) Drop(id viz.ViewID) { c.dropped = append(c.dropped, id) }

func (c *widgetTestClient) SetTheme(_ viz.ViewID, t viz.Theme) { c.themes = append(c.themes, t) }
func (c *widgetTestClient) SetLiveSize(_ viz.ViewID, w, h int) {
	c.liveSizes = append(c.liveSizes, image.Pt(w, h))
}

func (c *widgetTestClient) Pointer(_ viz.ViewID, in viz.Input) { c.inputs = append(c.inputs, in) }
func (c *widgetTestClient) Rest(id viz.ViewID)                 { c.rested = append(c.rested, id) }

// takeInputs returns the pointer input sent since the last call.
func (c *widgetTestClient) takeInputs() []viz.Input {
	in := c.inputs
	c.inputs = nil
	return in
}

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

// snapshotStill is view's event with a Datadog snapshot, which has no
// chrome of its own.
func snapshotStill(t *testing.T, view viz.ViewID, summary assistant.ViewSummary) viz.Event {
	t.Helper()
	return viz.Event{View: view, State: viz.State{Phase: viz.Still, Summary: summary}, Frame: pictureOf(t, 820, 450, false)}
}

// snapshotOf is a frame the local browser drew.
func snapshotOf(t *testing.T, width, height int) *viz.Snapshot {
	t.Helper()
	return pictureOf(t, width, height, true)
}

func pictureOf(t *testing.T, width, height int, local bool) *viz.Snapshot {
	t.Helper()
	var data bytes.Buffer
	if err := png.Encode(&data, image.NewRGBA(image.Rect(0, 0, width, height))); err != nil {
		t.Fatal(err)
	}
	snapshot, err := viz.NewSnapshot(data.Bytes(), local)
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

// A failed preview shows its reason with a direct web link, and a client that
// turns to links drops the failure note.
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
	deliver(m, viz.Event{View: view, State: viz.State{Phase: viz.Failed, Reason: "Query failed.", Summary: timeseries.Summary()}})
	if m.animClock.armed {
		t.Fatal("an offscreen widget kept the animation clock running")
	}
	m.state.Blocks = m.state.Blocks[:1]
	m.syncTranscript()
	m.Update(struct{}{})
	if doc := ansi.Strip(m.list.Document()); !strings.Contains(doc, "Query failed.") || strings.Contains(doc, "Open chart in Datadog") || !slices.Equal(widgetActions(m), []chat.WidgetAction{chat.WidgetWeb}) {
		t.Fatalf("failure not offered:\n%s", doc)
	}
	runWidgetTasks(m, clickWidget(t, m, chat.WidgetWeb))
	if len(*opened) != 1 || !strings.HasPrefix((*opened)[0], "https://demo.datadoghq.com/dataviz/sandbox?") {
		t.Fatalf("opened %q after a failed preview", *opened)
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
	deliver(m, viz.Event{View: original.view, State: viz.State{Phase: viz.Failed, Reason: "Old view."}})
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

// The next event is read only once the terminal took a frame's write, which
// sync enqueues for a still and a live chart writes under the pointer.
func TestFramePacingWaitsForDrain(t *testing.T) {
	for name, live := range map[string]bool{"still": false, "live": true} {
		t.Run(name, func(t *testing.T) {
			m, client, e, _ := liveModel(t)
			ev := still(t, e.view, timeseries.Summary())
			if live {
				goLive(t, m, client)
				ev = liveEvent(t, e.view, 820, 450)
			}
			ch := make(chan viz.Event, 1)
			client.events = ch
			ch <- still(t, e.view, timeseries.Summary())

			_, cmd := m.Update(widgetEventMsg{&ev})
			var raw tea.RawMsg
			var gotEvent bool
			var collect func(tea.Cmd)
			collect = func(c tea.Cmd) {
				if c == nil || isTickCmd(c) {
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
			if !strings.Contains(fmt.Sprint(raw.Msg), fmt.Sprintf("a=T,f=100,t=d,U=1,q=1,i=%d,", e.image.ID)) {
				t.Fatalf("frame event did not enqueue its Kitty write: %.80q", fmt.Sprint(raw.Msg))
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
		})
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
			deliver(m, snapshotStill(t, m.widgets.entries[id].view, timeseries.Summary()))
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
		{"chart", snapshotStill(t, 1, timeseries.Summary()), "CPU", chat.WidgetWeb},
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

// A rich definition makes a sandbox URL longer than any OSC 8 hyperlink cap
// allows; the action must still open it whole as a plain link, on a rendered
// snapshot card, and from a live local chart's own Open-in-Datadog button.
func TestLargeWidgetLinkOpens(t *testing.T) {
	random := make([]byte, 12<<10)
	if _, err := rand.Read(random); err != nil {
		t.Fatal(err)
	}
	note := chartApp(fmt.Sprintf(`{"type":"note","content":%q}`, hex.EncodeToString(random)))
	sandboxURL, err := viz.SandboxURL("https://demo.datadoghq.com", *note.Summary().Chart)
	if err != nil || len(sandboxURL) <= 8<<10 {
		t.Fatalf("sandbox URL = len %d, err %v", len(sandboxURL), err)
	}
	for _, tc := range []struct {
		name    string
		mode    string // "links", "snapshot", "live"
		support graphics.Support
	}{
		{"links", "links", graphics.Unsupported},
		{"snapshot card", "snapshot", graphics.Supported},
		{"live local card", "live", graphics.Supported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var client *widgetTestClient
			if tc.mode != "links" {
				client = &widgetTestClient{}
			}
			m, id, opened := widgetModel(t, client, tc.support, note)
			defer m.Detach()
			switch tc.mode {
			case "links":
				runWidgetTasks(m, clickWidget(t, m, chat.WidgetWeb))
			case "snapshot":
				deliver(m, snapshotStill(t, m.widgets.entries[id].view, note.Summary()))
				runWidgetTasks(m, clickWidget(t, m, chat.WidgetWeb))
			case "live":
				view := m.widgets.entries[id].view
				deliver(m, still(t, view, note.Summary()))
				deliver(m, viz.Event{View: view, State: viz.State{Phase: viz.Live, Summary: note.Summary()}, Link: sandboxURL})
			}
			if len(*opened) != 1 || !strings.HasPrefix((*opened)[0], "https://demo.datadoghq.com/dataviz/sandbox?") || len((*opened)[0]) <= 8<<10 {
				t.Fatalf("opened %d URLs", len(*opened))
			}
		})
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

// liveModel shows a still the local browser drew at the top of a transcript
// that scrolls on below it.
func liveModel(t *testing.T) (*Model, *widgetTestClient, *widgetEntry, *[]string) {
	t.Helper()
	client := &widgetTestClient{}
	m, id, opened := widgetModel(t, client, graphics.Supported, timeseries)
	t.Cleanup(m.Detach)
	m.state.Blocks = append(m.state.Blocks, agent.Block{
		ID:       agent.BlockID{Key: "filler"},
		Kind:     assistant.KindText,
		Role:     assistant.RoleAssistant,
		Complete: true,
		Markdown: &assistant.MarkdownPayload{Content: strings.Repeat("filler\n\n", 40)},
	})
	m.syncTranscript()
	m.list.ScrollToTop()
	m.Update(struct{}{})
	e := m.widgets.entries[id]
	deliver(m, still(t, e.view, timeseries.Summary()))
	return m, client, e, opened
}

// step updates the model with msg and runs what follows, returning what the
// terminal received.
func step(m *Model, msg tea.Msg) string {
	_, cmd := m.Update(msg)
	return runWidgetTasks(m, cmd)
}

// liveEvent is a live frame of view, width x height.
func liveEvent(t *testing.T, view viz.ViewID, width, height int) viz.Event {
	t.Helper()
	return viz.Event{View: view, State: viz.State{Phase: viz.Live, Summary: timeseries.Summary()}, Frame: snapshotOf(t, width, height)}
}

// chartCell finds the screen cell at col, row of the chart's image.
func chartCell(t *testing.T, m *Model, col, row int) image.Point {
	t.Helper()
	for y := range m.list.Height() {
		for x := range m.list.Width() {
			if hit, ok := m.list.WidgetImageAt(x, y); ok && hit.Col == col && hit.Row == row {
				return m.frame.transcript.Min.Add(image.Pt(x, y))
			}
		}
	}
	t.Fatalf("no image cell %d,%d in:\n%s", col, row, ansi.Strip(m.list.Document()))
	return image.Point{}
}

// goLive rests the pointer on the chart's center cell until it goes live.
func goLive(t *testing.T, m *Model, client *widgetTestClient) image.Point {
	t.Helper()
	center := chartCell(t, m, 47, 13)
	step(m, tea.MouseMotionMsg{X: center.X, Y: center.Y})
	step(m, widgetDwellMsg{m.widgets.pointer})
	if in := client.takeInputs(); len(in) != 1 || in[0].Kind != viz.Move {
		t.Fatalf("inputs = %+v, want the hover that starts the session", in)
	}
	return center
}

// near compares a fraction to the four decimals a test computes by hand.
func near(a, b float64) bool { return math.Abs(a-b) < 1e-4 }

// A chart goes live once the pointer rests on it for one visit: a sweep or a
// visit that ended starts nothing. A click goes live at once, but never
// forwards the press: it would land on a chart the user has yet to see live.
func TestDwellAndClickGoLive(t *testing.T) {
	t.Run("dwell", func(t *testing.T) {
		m, client, e, _ := liveModel(t)
		// The 820x450 still fits a 96x27 box of 2:1 cells, filling its width
		// and painting 52.68 cell-widths tall: cell 47, 13's center is at
		// (47.5/96, 0.5).
		if e.image.Columns != 96 || e.image.Rows != 27 {
			t.Fatalf("image box = %dx%d, want 96x27", e.image.Columns, e.image.Rows)
		}
		center := chartCell(t, m, 47, 13)
		step(m, tea.MouseMotionMsg{X: center.X, Y: center.Y})
		first := m.widgets.pointer
		step(m, tea.MouseMotionMsg{X: 0, Y: m.frame.transcript.Max.Y - 1})
		step(m, tea.MouseMotionMsg{X: center.X, Y: center.Y})
		step(m, widgetDwellMsg{first})
		if len(client.inputs) != 0 {
			t.Fatalf("a dwell from an earlier visit made the chart live: %+v", client.inputs)
		}
		step(m, widgetDwellMsg{m.widgets.pointer})
		in := client.takeInputs()
		if len(in) != 1 || in[0].Kind != viz.Move || !near(in[0].X, 0.49479) || !near(in[0].Y, 0.5) {
			t.Fatalf("inputs = %+v, want a hover at the center", in)
		}
		step(m, widgetDwellMsg{m.widgets.pointer})
		if len(client.inputs) != 0 {
			t.Fatalf("a second dwell sent %+v", client.inputs)
		}
	})
	t.Run("click", func(t *testing.T) {
		m, client, _, _ := liveModel(t)
		center := chartCell(t, m, 47, 13)
		step(m, tea.MouseClickMsg{Button: tea.MouseLeft, X: center.X, Y: center.Y})
		if in := client.takeInputs(); len(in) != 1 || in[0].Kind != viz.Move {
			t.Fatalf("inputs = %+v, want only the hover that starts the session", in)
		}
		if m.selection.selecting() || m.selection.selected() {
			t.Fatal("a click on the chart selected text")
		}
	})
	t.Run("dwell during redraw", func(t *testing.T) {
		m, client, e, _ := liveModel(t)
		center := chartCell(t, m, 40, 8)
		step(m, tea.MouseMotionMsg{X: center.X, Y: center.Y})
		p := m.widgets.pointer
		// A theme redraw puts the view in Loading before the 80ms dwell fires.
		deliver(m, viz.Event{View: e.view, State: viz.State{Phase: viz.Loading, Summary: timeseries.Summary()}})
		step(m, widgetDwellMsg{p})
		if len(client.inputs) != 0 || p.live {
			t.Fatalf("dwell during Loading went live: inputs=%+v live=%v", client.inputs, p.live)
		}
		// Completing the redraw paints the new still and resumes the deferred hover.
		rethemed := snapshotOf(t, 820, 450)
		raw := deliver(m, viz.Event{View: e.view, State: viz.State{Phase: viz.Still, Summary: timeseries.Summary()}, Frame: rethemed})
		if e.stored != rethemed || !strings.Contains(raw, fmt.Sprintf("i=%d,", e.image.ID)) {
			t.Fatalf("rethemed still was not painted: stored=%v raw=%q", e.stored == rethemed, raw)
		}
		if in := client.takeInputs(); len(in) != 1 || in[0].Kind != viz.Move || !p.live {
			t.Fatalf("deferred hover did not resume after redraw: inputs=%+v live=%v", in, p.live)
		}
	})
	t.Run("snapshot", func(t *testing.T) {
		m, client, e, _ := liveModel(t)
		deliver(m, snapshotStill(t, e.view, timeseries.Summary()))
		center := chartCell(t, m, 47, 13)
		step(m, tea.MouseClickMsg{Button: tea.MouseLeft, X: center.X, Y: center.Y})
		step(m, widgetDwellMsg{m.widgets.pointer})
		if len(client.inputs) != 0 || m.widgets.pointer != nil {
			t.Fatalf("a Datadog snapshot went live: %+v", client.inputs)
		}
	})
}

// A live chart takes the pointer where it lands on the painted frame. A press
// beside the frame lands nowhere, a move there lands on its edge, and the
// wheel and keys stay with the transcript and the composer.
func TestLiveChartTakesOnlyThePointer(t *testing.T) {
	m, client, e, _ := liveModel(t)
	goLive(t, m, client)
	// A 410x450 PNG in the 820x450 layout paints 49.2 cells wide from 23.4 in the 96x27 box.
	deliver(m, viz.Event{View: e.view, State: viz.State{Phase: viz.Live, Summary: timeseries.Summary()}, Frame: snapshotOf(t, 410, 450).WithLayoutSize(820, 450)})
	client.takeInputs()
	margin, at := chartCell(t, m, 2, 13), chartCell(t, m, 60, 13)
	step(m, tea.MouseMotionMsg{X: margin.X, Y: margin.Y})
	step(m, tea.MouseClickMsg{Button: tea.MouseLeft, X: margin.X, Y: margin.Y})
	step(m, tea.MouseMotionMsg{X: at.X, Y: at.Y})
	step(m, tea.MouseClickMsg{Button: tea.MouseLeft, X: at.X, Y: at.Y})
	step(m, tea.MouseReleaseMsg{Button: tea.MouseLeft, X: at.X, Y: at.Y})
	step(m, tea.KeyPressMsg{Code: 'a', Text: "a"})
	in := client.takeInputs()
	kinds := make([]viz.InputKind, len(in))
	for i, input := range in {
		kinds[i] = input.Kind
	}
	if !slices.Equal(kinds, []viz.InputKind{viz.Move, viz.Move, viz.Press, viz.Release}) || in[0].X != 0 || in[2].Button != viz.ButtonLeft {
		t.Fatalf("inputs = %+v, want an edge move, then a click", in)
	}
	if !near(in[2].X, 0.75407) || !near(in[2].Y, 0.5) || in[3].X != in[2].X {
		t.Fatalf("click at %v, %v", in[2].X, in[2].Y)
	}
	if m.selection.selecting() || m.editor.Value() != "a" {
		t.Fatalf("selecting = %v, composer = %q", m.selection.selecting(), m.editor.Value())
	}
	top := m.list.VisibleSurface().Top
	step(m, tea.MouseWheelMsg{Button: tea.MouseWheelDown, X: at.X, Y: at.Y})
	if len(client.inputs) != 0 || m.list.VisibleSurface().Top == top {
		t.Fatalf("the wheel reached the chart (%+v) or did not scroll", client.inputs)
	}
}

// Live frames replace the still in its own image while layout dimensions stay
// constant; a PNG size change alone remaps the hover in place, and a viewport
// resize leaves live mode so the box refits immediately.
func TestLiveFramesDrawInPlace(t *testing.T) {
	m, client, e, _ := liveModel(t)
	goLive(t, m, client)
	box := e.image
	// A capped PNG with the same layout size draws in place and remaps the hover.
	capped := snapshotOf(t, 820, 300).WithLayoutSize(820, 450)
	raw := deliver(m, viz.Event{View: e.view, State: viz.State{Phase: viz.Live, Summary: timeseries.Summary()}, Frame: capped})
	if !strings.Contains(raw, fmt.Sprintf("a=T,f=100,t=d,U=1,q=1,i=%d,p=1,c=96,r=27", box.ID)) || e.image != box {
		t.Fatalf("frame not drawn in the chart's box %+v: %.120q", e.image, raw)
	}
	in := client.takeInputs()
	if len(in) != 1 || in[0].Kind != viz.Move || !near(in[0].X, 0.49479) || !near(in[0].Y, 0.5) {
		t.Fatalf("inputs after resize = %+v, want the hover remapped to 0.49479, 0.5", in)
	}
	if raw := deliver(m, viz.Event{View: e.view, State: viz.State{Phase: viz.Live, Summary: timeseries.Summary()}, Frame: capped}); !strings.Contains(raw, fmt.Sprintf("i=%d,", box.ID)) || len(client.inputs) != 0 {
		t.Fatalf("a frame of the same size wrote %.80q and sent %+v", raw, client.inputs)
	}
	// A small layout resize that keeps the same box rows stays live and remaps the hover.
	sameBox := snapshotOf(t, 820, 300).WithLayoutSize(820, 448)
	deliver(m, viz.Event{View: e.view, State: viz.State{Phase: viz.Live, Summary: timeseries.Summary()}, Frame: sameBox})
	if len(client.rested) != 0 || m.widgets.pointer == nil || len(client.takeInputs()) != 1 {
		t.Fatalf("same-box layout resize rested=%v pointer=%+v", client.rested, m.widgets.pointer)
	}

	// A viewport resize refits the box immediately while staying live if the pointer
	// remains over the card (or leaves if it fell below a collapsed card).
	top := chartCell(t, m, e.image.Columns/2, 1)
	step(m, tea.MouseMotionMsg{X: top.X, Y: top.Y})
	client.takeInputs()
	raw = deliver(m, liveEvent(t, e.view, 820, 300))
	if len(client.rested) != 0 || m.widgets.pointer == nil || !m.widgets.pointer.live {
		t.Fatalf("live resize rested prematurely: rested=%v pointer=%+v", client.rested, m.widgets.pointer)
	}
	if e.image.Rows >= box.Rows || !strings.Contains(raw, fmt.Sprintf("a=T,f=100,t=d,U=1,q=1,i=%d,p=1,c=%d,r=%d", box.ID, e.image.Columns, e.image.Rows)) {
		t.Fatalf("resized live box = %+v: %.120q", e.image, raw)
	}
	// A viewport resize during a held press keeps the box steady until release,
	// refits on release if rows still differ, and stays live if rows returned.
	heldBox := e.image
	step(m, tea.MouseClickMsg{Button: tea.MouseLeft, X: top.X, Y: top.Y})
	client.takeInputs()
	deliver(m, liveEvent(t, e.view, 820, 450))
	if e.image != heldBox || len(client.rested) != 0 {
		t.Fatalf("mid-press resize changed box=%+v rested=%v", e.image, client.rested)
	}
	// Returning to the original height before release avoids any refit.
	deliver(m, liveEvent(t, e.view, 820, 300))
	step(m, tea.MouseReleaseMsg{Button: tea.MouseLeft, X: top.X, Y: top.Y})
	if e.image != heldBox || len(client.rested) != 0 || m.widgets.pointer == nil {
		t.Fatalf("returned height on release: box=%+v rested=%v pointer=%+v", e.image, client.rested, m.widgets.pointer)
	}
	// Leaving the card rests it and stores the rest still.
	step(m, tea.MouseMotionMsg{X: 0, Y: m.frame.transcript.Max.Y - 1})
	if !slices.Equal(client.rested, []viz.ViewID{e.view}) {
		t.Fatalf("rested = %v", client.rested)
	}
	rest := still(t, e.view, timeseries.Summary())
	if raw := deliver(m, rest); e.stored != rest.Frame || !strings.Contains(raw, fmt.Sprintf("a=T,f=100,t=d,U=1,q=1,i=%d,", box.ID)) {
		t.Fatalf("the chart at rest was not stored: %.80q", raw)
	}
}

// When the terminal supports local file reads, stills (initial load, theme
// redraw, and rest still) transmit via t=t just like live frames, while a
// box-only resize keeps using a=p without rewriting pixels.
func TestStillsUseFileTransport(t *testing.T) {
	m, client, e, _ := liveModel(t)
	dir := t.TempDir()
	terminalEnv(t, map[string]string{
		"TERM":   "xterm-kitty",
		"TMPDIR": dir,
		"TMP":    dir,
		"TEMP":   dir,
	})
	m.terminal.graphics = graphics.Detection{}
	m.terminal.graphics.Query()
	if runtime.GOOS != "windows" {
		// Simulate the terminal reading and deleting the t=t probe file.
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 1 {
			t.Fatalf("probe files in %q = %v, %v", dir, entries, err)
		}
		if err := os.Remove(filepath.Join(dir, entries[0].Name())); err != nil {
			t.Fatal(err)
		}
	}
	m.terminal.graphics.Observe(uv.KittyGraphicsEvent{Options: kitty.Options{ID: graphics.ProbeID}, Payload: []byte("OK")}, 42)
	m.terminal.graphics.Observe(uv.KittyGraphicsEvent{Options: kitty.Options{ID: graphics.FileProbeID}, Payload: []byte("OK")}, 42)
	m.terminal.graphics.ObserveTerminalVersion("kitty(0.46.2)")
	m.terminal.graphics.ObserveDeviceAttributes()

	wantMedium := "t=t"
	if runtime.GOOS == "windows" {
		wantMedium = "t=d"
	}
	wantHeader := fmt.Sprintf("a=T,f=100,%s,U=1,q=1,i=%d,", wantMedium, e.image.ID)

	// Theme redraw still uses file transport.
	rethemed := still(t, e.view, timeseries.Summary())
	raw := deliver(m, rethemed)
	if !strings.Contains(raw, wantHeader) {
		t.Fatalf("still transmission = %.120q, want %q", raw, wantHeader)
	}
	if runtime.GOOS != "windows" {
		payload := raw[strings.LastIndexByte(raw, ';')+1 : strings.Index(raw, "\x1b\\")]
		path, err := base64.StdEncoding.DecodeString(payload)
		if err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(string(path))
		if err != nil || !bytes.Equal(got, rethemed.Frame.PNG()) {
			t.Fatalf("still temp file mismatch: err=%v len=%d want=%d", err, len(got), len(rethemed.Frame.PNG()))
		}
	}

	// Leaving a live session transmits its rest still via file transport too.
	goLive(t, m, client)
	deliver(m, liveEvent(t, e.view, 820, 450))
	step(m, tea.MouseMotionMsg{X: 0, Y: m.frame.transcript.Max.Y - 1})
	rest := still(t, e.view, timeseries.Summary())
	if raw := deliver(m, rest); !strings.Contains(raw, wantHeader) {
		t.Fatalf("rest still transmission = %.120q, want %q", raw, wantHeader)
	}

	// Resizing the terminal re-places the stored still with a=p, no t=t write.
	if raw := step(m, tea.WindowSizeMsg{Width: 70, Height: 40}); strings.Contains(raw, "a=T") || !strings.Contains(raw, fmt.Sprintf("a=p,U=1,q=1,i=%d,", e.image.ID)) {
		t.Fatalf("resize wrote %.120q, want a=p only", raw)
	}
}

// Every way the pointer can stop pointing at a live chart rests it once.
func TestLeaveRestsOnce(t *testing.T) {
	for name, leave := range map[string]func(t *testing.T, m *Model){
		"pointer moves off": func(t *testing.T, m *Model) { step(m, tea.MouseMotionMsg{X: 0, Y: m.frame.transcript.Max.Y - 1}) },
		"focus lost":        func(t *testing.T, m *Model) { step(m, tea.BlurMsg{}) },
		"scroll":            func(t *testing.T, m *Model) { m.list.ScrollBy(1); step(m, struct{}{}) },
		"relayout":          func(t *testing.T, m *Model) { step(m, tea.WindowSizeMsg{Width: 60, Height: 40}) },
		"too small":         func(t *testing.T, m *Model) { step(m, tea.WindowSizeMsg{Width: 100, Height: 4}) },
		"cell aspect":       func(t *testing.T, m *Model) { step(m, uv.CellSizeEvent{Width: 10, Height: 22}) },
		"cell pixel scale":  func(t *testing.T, m *Model) { step(m, uv.CellSizeEvent{Width: 16, Height: 32}) },
		"exit card":         func(t *testing.T, m *Model) { m.openExitCard(); step(m, struct{}{}) },
		"completion menu":   func(t *testing.T, m *Model) { m.editor.Update(tea.PasteMsg{Content: "/status"}); step(m, struct{}{}) },
		"follow control": func(t *testing.T, m *Model) {
			at := m.frame.follow.Min.Add(image.Pt(2, 1))
			step(m, tea.MouseMotionMsg{X: at.X, Y: at.Y})
		},
		"block removed": func(t *testing.T, m *Model) {
			m.state.Blocks = m.state.Blocks[1:]
			m.syncTranscript()
			step(m, struct{}{})
		},
		"conversation changed": func(t *testing.T, m *Model) { m.conversationEpoch++; step(m, struct{}{}) },
		"logging out":          func(t *testing.T, m *Model) { m.op.kind = opLogout; step(m, struct{}{}) },
	} {
		t.Run(name, func(t *testing.T) {
			m, client, e, _ := liveModel(t)
			goLive(t, m, client)
			deliver(m, liveEvent(t, e.view, 820, 450))
			if name == "follow control" && m.frame.follow.Empty() {
				t.Fatal("no follow control")
			}
			leave(t, m)
			step(m, struct{}{})
			if !slices.Equal(client.rested, []viz.ViewID{e.view}) || m.widgets.pointer != nil {
				t.Fatalf("rested = %v, pointer = %+v", client.rested, m.widgets.pointer)
			}
		})
	}
}

// A link a chart opens after a click goes to the browser only while its view
// exists, and only if it is a Datadog page.
func TestLiveChartLinks(t *testing.T) {
	m, client, e, opened := liveModel(t)
	goLive(t, m, client)
	step(m, tea.MouseMotionMsg{X: 0, Y: m.frame.transcript.Max.Y - 1})
	for _, link := range []string{"https://evil.example.com/", "https://app.datadoghq.com/dash/1"} {
		deliver(m, viz.Event{View: e.view, State: viz.State{Phase: viz.Still}, Link: link})
	}
	if !slices.Equal(*opened, []string{"https://app.datadoghq.com/dash/1"}) {
		t.Fatalf("opened %q", *opened)
	}
	// A conversation switch while too small keeps entries until resized, so a
	// trailing link from the old conversation must still be ignored.
	m.frame.tooSmall = true
	m.conversationEpoch++
	deliver(m, viz.Event{View: e.view, State: viz.State{Phase: viz.Still}, Link: "https://app.datadoghq.com/dash/stale"})
	if len(*opened) != 1 {
		t.Fatalf("a stale conversation opened %q", *opened)
	}
	m.frame.tooSmall = false
	m.state.Blocks = m.state.Blocks[1:]
	m.syncTranscript()
	step(m, struct{}{})
	deliver(m, viz.Event{View: e.view, State: viz.State{Phase: viz.Still}, Link: "https://app.datadoghq.com/dash/2"})
	if len(*opened) != 1 {
		t.Fatalf("a dropped view opened %q", *opened)
	}
}

// Once the local browser painted a live-capable chart, the app's own chrome
// carries its title and Open-in-Datadog link, so Bits drops its header, also
// while it redraws. Non-chart apps, failed or unavailable live views, degraded
// frames, failures, loading boxes, and Datadog snapshots keep the header.
func TestLocalFrameOmitsHeaderAcrossReload(t *testing.T) {
	saved := timeseries
	saved.Restorable = true
	relayedIncident := incident
	relayedIncident.RelayHandle, relayedIncident.Restorable = "h", true
	for _, tc := range []struct {
		name           string
		app            assistant.AppPayload
		noOrigin       bool
		wantHeaderLive bool
		liveActions    []chat.WidgetAction
		degraded       []chat.WidgetAction
	}{
		{"chart", timeseries, false, false, nil, []chat.WidgetAction{chat.WidgetWeb}},
		{"saved chart", saved, false, false, nil, []chat.WidgetAction{chat.WidgetWeb}},
		{"chart without origin", timeseries, true, false, nil, nil},
		{"app", relayedIncident, false, true, []chat.WidgetAction{chat.WidgetConversation}, []chat.WidgetAction{chat.WidgetConversation}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, id, _ := widgetModel(t, &widgetTestClient{}, graphics.Supported, tc.app)
			defer m.Detach()
			if tc.noOrigin {
				m.widgets.origin = ""
				step(m, struct{}{})
			}
			e := m.widgets.entries[id]
			title := tc.app.Summary().Title
			if title == "" {
				title = "Datadog view"
			}
			header := func() bool { return strings.Contains(ansi.Strip(m.list.Document()), title) }
			if !header() || !strings.Contains(ansi.Strip(m.list.Document()), "Rendering") {
				t.Fatal("a box waiting for pixels lost its header")
			}
			summary := tc.app.Summary()
			deliver(m, viz.Event{View: e.view, State: viz.State{Phase: viz.Still, Summary: summary}, Frame: snapshotOf(t, 820, 450)})
			painted := m.list.Document()
			if header() != tc.wantHeaderLive || !slices.Equal(widgetActions(m), tc.liveActions) {
				t.Fatalf("painted view offers %v, header %v:\n%s", widgetActions(m), header(), ansi.Strip(painted))
			}
			deliver(m, viz.Event{View: e.view, State: viz.State{Phase: viz.Loading, Summary: summary}})
			if doc := m.list.Document(); lipgloss.Height(doc) != lipgloss.Height(painted) || header() != tc.wantHeaderLive {
				t.Fatalf("the redrawing view's card changed:\n%s", ansi.Strip(doc))
			}
			// LiveFailed restores the header link while still allowing hover recovery.
			deliver(m, viz.Event{View: e.view, State: viz.State{Phase: viz.Still, Live: viz.LiveFailed, Summary: summary}})
			if !header() || !slices.Equal(widgetActions(m), tc.degraded) || !m.widgets.canGoLive(e) {
				t.Fatalf("LiveFailed offers %v, header %v, canGoLive %v:\n%s", widgetActions(m), header(), m.widgets.canGoLive(e), ansi.Strip(m.list.Document()))
			}
			// LiveUnavailable restores the header link and blocks further live attempts.
			deliver(m, viz.Event{View: e.view, State: viz.State{Phase: viz.Still, Live: viz.LiveUnavailable, Summary: summary}})
			if !header() || !slices.Equal(widgetActions(m), tc.degraded) || m.widgets.canGoLive(e) {
				t.Fatalf("LiveUnavailable offers %v, header %v, canGoLive %v:\n%s", widgetActions(m), header(), m.widgets.canGoLive(e), ansi.Strip(m.list.Document()))
			}
			// Degrading to Snapshots restores the header so static pixels keep a clickable link.
			deliver(m, viz.Event{View: e.view, Mode: viz.Snapshots, State: viz.State{Phase: viz.Still, Summary: summary}})
			if !header() || !slices.Equal(widgetActions(m), tc.degraded) {
				t.Fatalf("degraded mode offers %v, header %v:\n%s", widgetActions(m), header(), ansi.Strip(m.list.Document()))
			}
			deliver(m, viz.Event{View: e.view, Mode: viz.Browser, State: viz.State{Phase: viz.Failed, Reason: "Visualization timed out.", Summary: summary}})
			if !header() || !slices.Equal(widgetActions(m), tc.degraded) {
				t.Fatalf("a failed view offers %v, header %v:\n%s", widgetActions(m), header(), ansi.Strip(m.list.Document()))
			}
			deliver(m, viz.Event{View: e.view, State: viz.State{Phase: viz.Still, Summary: summary}, Frame: pictureOf(t, 820, 450, false)})
			if !header() {
				t.Fatal("a Datadog snapshot lost its header")
			}
		})
	}
}

// The box fills the transcript between markdown's margins up to a wide card,
// keeping a constant width across aspect ratios.
func TestWidgetBoxFitsTranscript(t *testing.T) {
	for _, tc := range []struct {
		width, height  int
		frameW, frameH int // 0: default 820x450 snapshot
		columns, rows  int
	}{
		{100, 40, 0, 0, 96, 27},
		{200, 60, 0, 0, 132, 37},
		{200, 60, 2080, 2200, 132, 70},
		{80, 40, 2080, 112, 76, 3},
		{80, 40, 2080, 80, 76, 2},
		{80, 40, 2080, 48, 76, 1},
		{40, 15, 0, 0, 36, 10},
	} {
		t.Run(fmt.Sprintf("%dx%d_%dx%d", tc.width, tc.height, tc.frameW, tc.frameH), func(t *testing.T) {
			m, id, _ := widgetModel(t, &widgetTestClient{}, graphics.Supported, timeseries)
			defer m.Detach()
			ev := snapshotStill(t, m.widgets.entries[id].view, timeseries.Summary())
			if tc.frameW > 0 {
				ev.Frame = pictureOf(t, tc.frameW, tc.frameH, false)
			}
			deliver(m, ev)
			step(m, tea.WindowSizeMsg{Width: tc.width, Height: tc.height})
			m.list.ScrollToBottom()
			box := m.widgets.entries[id].image
			if box.Columns != tc.columns || box.Rows != tc.rows {
				t.Fatalf("box = %dx%d, want %dx%d", box.Columns, box.Rows, tc.columns, tc.rows)
			}
			if box.Columns > tc.width-4 {
				t.Fatalf("box %dx%d overflows the %d-column transcript", box.Columns, box.Rows, m.list.Width())
			}
			if box.Rows+1 <= m.list.Height() {
				if rendered := ansi.Strip(m.list.Render()); !strings.Contains(rendered, "CPU") {
					t.Fatalf("the transcript clipped the widget's title:\n%s", rendered)
				}
			}
		})
	}
}

// Views draw on the card's surface, which follows the terminal's theme.
func TestWidgetSurfaceBackground(t *testing.T) {
	client := &widgetTestClient{}
	m, id, _ := widgetModel(t, client, graphics.Supported, timeseries)
	defer m.Detach()
	if want := (viz.Theme{Dark: true, Background: "#22252f"}); client.last.Theme != want {
		t.Fatalf("shown in %+v, want %+v", client.last.Theme, want)
	}
	deliver(m, still(t, m.widgets.entries[id].view, timeseries.Summary()))
	step(m, tea.BackgroundColorMsg{Color: color.White})
	if want := []viz.Theme{{Dark: false, Background: "#fdfdfe"}}; !slices.Equal(client.themes, want) {
		t.Fatalf("themes = %+v, want %+v", client.themes, want)
	}
}

// Going live passes the box's physical pixel bounds when cell size is known,
// or 0x0 when unknown.
func TestLiveSizeCap(t *testing.T) {
	t.Run("unknown cell size defaults to 0x0", func(t *testing.T) {
		m, client, _, _ := liveModel(t)
		goLive(t, m, client)
		if want := []image.Point{{0, 0}}; !slices.Equal(client.liveSizes, want) {
			t.Fatalf("liveSizes = %+v, want %+v", client.liveSizes, want)
		}
	})
	t.Run("known cell size caps to box pixels", func(t *testing.T) {
		m, client, e, _ := liveModel(t)
		step(m, uv.CellSizeEvent{Width: 12, Height: 24})
		deliver(m, viz.Event{View: e.view, State: viz.State{Phase: viz.Still, Summary: timeseries.Summary()}, Frame: snapshotOf(t, 2080, 900)})
		box := e.image
		center := chartCell(t, m, box.Columns/2, box.Rows/2)
		step(m, tea.MouseMotionMsg{X: center.X, Y: center.Y})
		step(m, widgetDwellMsg{m.widgets.pointer})
		want := []image.Point{{box.Columns * 12, 0}}
		if !slices.Equal(client.liveSizes, want) {
			t.Fatalf("liveSizes = %+v, want %+v", client.liveSizes, want)
		}
	})
	t.Run("pointer uses painted png dims while layout keeps viewport dims", func(t *testing.T) {
		m, client, e, _ := liveModel(t)
		step(m, uv.CellSizeEvent{Width: 6, Height: 12})
		step(m, tea.WindowSizeMsg{Width: 12, Height: 14})
		full := snapshotOf(t, 2080, 2194)
		deliver(m, viz.Event{View: e.view, State: viz.State{Phase: viz.Still, Summary: timeseries.Summary()}, Frame: full})
		box := e.image
		edge := chartCell(t, m, 0, 0)
		step(m, tea.MouseMotionMsg{X: edge.X, Y: edge.Y})
		step(m, widgetDwellMsg{m.widgets.pointer})
		client.takeInputs()

		// A capped PNG whose rounded aspect differs from the viewport remaps
		// the stationary hover and subsequent clicks to the painted PNG, while
		// leaving live mode preserves the viewport's box dimensions.
		capped := snapshotOf(t, 46, 48).WithLayoutSize(2080, 2194)
		deliver(m, viz.Event{View: e.view, State: viz.State{Phase: viz.Live, Summary: timeseries.Summary()}, Frame: capped})
		hit, ok := m.list.WidgetImageAt(edge.X-m.frame.transcript.Min.X, edge.Y-m.frame.transcript.Min.Y)
		if !ok {
			t.Fatal("edge cell did not hit chart")
		}
		wantX, wantY := imageFraction(hit, 46, 48, 2)
		_, viewY := imageFraction(hit, 2080, 2194, 2)
		if near(wantY, viewY) {
			t.Fatalf("test setup did not distinguish painted (%v) from viewport (%v)", wantY, viewY)
		}
		if in := client.takeInputs(); len(in) != 1 || in[0].Kind != viz.Move || !near(in[0].X, wantX) || !near(in[0].Y, wantY) {
			t.Fatalf("remapped hover = %+v, want Move at (%v, %v)", in, wantX, wantY)
		}
		step(m, tea.MouseClickMsg{Button: tea.MouseLeft, X: edge.X, Y: edge.Y})
		if in := client.takeInputs(); len(in) != 1 || in[0].Kind != viz.Press || !near(in[0].X, wantX) || !near(in[0].Y, wantY) {
			t.Fatalf("click = %+v, want Press at (%v, %v)", in, wantX, wantY)
		}
		step(m, tea.MouseMotionMsg{X: 0, Y: m.frame.transcript.Max.Y - 1})
		if e.image != box {
			t.Fatalf("box reflowed on leave: %+v, want %+v", e.image, box)
		}
	})
}
