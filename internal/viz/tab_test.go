package viz

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/datadog-labs/bits-cli/internal/assistant"
)

func TestPrepareJSCall(t *testing.T) {
	expr, err := prepareJSCall("sendToApp", map[string]string{"text": "a\n\"b\"</script>"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(expr, "if (typeof sendToApp === 'function') { sendToApp(JSON.parse(") {
		t.Fatalf("unexpected expression: %s", expr)
	}
	if _, err := prepareJSCall("bad-name", map[string]string{}); err == nil {
		t.Fatal("expected error for invalid JS identifier")
	}
}

// fixtureAppHTML mimics dataviz-mcp-ui inside the sandboxed iframe: it
// completes ui/initialize, calls a pre-init tool (_dd_gff), asks for the
// inline display mode, and signals initialized. It paints its background from
// the host's --color-background-primary and a centered box, blue when dark
// and red when light. It reports what it saw through _test_report after its
// lookup on tool-result and after every later host context.
const fixtureAppHTML = `<!doctype html>
<html>
<head><meta charset="utf-8"><style>
  html, body { margin: 0; padding: 0; width: 100%; height: 100%; background: transparent; }
  #chart { position: absolute; left: 200px; top: 100px; width: 420px; height: 250px; background: #1e88e5; }
  body[data-theme="light"] #chart { background: #e53935; }
</style></head>
<body>
  <div id="chart"></div>
  <script>
    const state = { initializes: 0, init: null, notifications: [], contexts: [], displayModeResponses: 0, lookupResult: null };
    function post(msg) { window.parent.postMessage(msg, '*'); }
    function apply(ctx) {
      document.body.dataset.theme = ctx.theme;
      document.body.style.background = ctx.styles.variables['--color-background-primary'];
    }
    function report() {
      post({ jsonrpc: '2.0', id: 'report-' + state.notifications.length, method: 'tools/call', params: { name: '_test_report', arguments: state } });
    }

    window.addEventListener('message', (event) => {
      const msg = event.data;
      if (!msg || msg.jsonrpc !== '2.0') return;
      if (msg.id === 'init') {
        state.initializes++;
        state.init = msg.result;
        apply(msg.result.hostContext);
        post({ jsonrpc: '2.0', id: 'flags', method: 'tools/call', params: { name: '_dd_gff', arguments: {} } });
        return;
      }
      if (msg.id === 'flags') {
        post({ jsonrpc: '2.0', id: 'display-mode', method: 'ui/request-display-mode', params: { mode: 'fullscreen' } });
        return;
      }
      if (msg.id === 'display-mode') {
        state.displayModeResponses++;
        state.displayMode = msg.result.mode;
        post({ jsonrpc: '2.0', method: 'ui/notifications/initialized' });
        return;
      }
      if (msg.id === 'lookup') {
        state.lookupResult = msg.result || msg.error;
        report();
        return;
      }
      if (!msg.method) return;
      state.notifications.push(msg.method);
      if (msg.method === 'ui/notifications/host-context-changed') {
        state.contexts.push(msg.params);
        apply(msg.params);
        if (state.lookupResult) report();
      }
      if (msg.method === 'ui/notifications/tool-result') {
        post({ jsonrpc: '2.0', id: 'lookup', method: 'tools/call', params: { name: 'lookup', arguments: {} } });
      }
    });

    post({ jsonrpc: '2.0', id: 'init', method: 'ui/initialize', params: { protocolVersion: '2026-01-26' } });
  </script>
</body>
</html>`

// fixtureHostContext is the part of the host context the fixture checks.
type fixtureHostContext struct {
	Theme                 string             `json:"theme"`
	DisplayMode           string             `json:"displayMode"`
	AvailableDisplayModes []string           `json:"availableDisplayModes"`
	ContainerDimensions   map[string]float64 `json:"containerDimensions"`
	Presentation          map[string]any     `json:"datadog/presentation"`
	InlineCharts          string             `json:"datadog/inline-chart-presentation"`
	ToolInfo              *struct {
		Tool struct {
			Name string `json:"name"`
		} `json:"tool"`
	} `json:"toolInfo"`
	Styles struct {
		Variables map[string]string `json:"variables"`
	} `json:"styles"`
}

type fixtureReport struct {
	Initializes int `json:"initializes"`
	Init        struct {
		HostCapabilities map[string]any `json:"hostCapabilities"`
		HostInfo         struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"hostInfo"`
		HostContext fixtureHostContext `json:"hostContext"`
	} `json:"init"`
	Notifications        []string             `json:"notifications"`
	Contexts             []fixtureHostContext `json:"contexts"`
	DisplayModeResponses int                  `json:"displayModeResponses"`
	DisplayMode          string               `json:"displayMode"`
	LookupResult         json.RawMessage      `json:"lookupResult"`
}

// fixtureTools answers the fixture's tool calls like a relay and keeps its
// latest report.
type fixtureTools struct {
	mu     sync.Mutex
	report fixtureReport
	flags  atomic.Int32
	lookup string // the lookup tool's CallToolResult
}

func (f *fixtureTools) call(_ context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
	switch name {
	case "_dd_gff":
		f.flags.Add(1)
	case "lookup":
		return json.RawMessage(f.lookup), nil
	case "_test_report":
		var report fixtureReport
		if err := json.Unmarshal(args, &report); err != nil {
			return nil, err
		}
		f.mu.Lock()
		f.report = report
		f.mu.Unlock()
	}
	return json.RawMessage(`{}`), nil
}

func (f *fixtureTools) latest() fixtureReport {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.report
}

// startFixtureServer serves app as the dataviz app.
func startFixtureServer(t *testing.T, app string) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if _, err := w.Write([]byte(app)); err != nil {
			t.Errorf("fixture app not served: %v", err)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

const lookupError = `{"isError":true,"content":[{"type":"text","text":"lookup failed"}]}`

// presentedApp is a relayed app the fixture shows.
var presentedApp = assistant.AppPayload{
	ToolCallID: "call", ToolName: "show_ui", ToolInput: json.RawMessage(`{"q":1}`),
	ResourceURI: DatavizURI, RelayHandle: "h", Result: json.RawMessage(`{"structuredContent":{}}`),
}

func shortSnapshotSettle(t *testing.T) {
	t.Helper()
	prevDelay, prevPoll := snapshotSettleDelay, snapshotSettlePoll
	snapshotSettleDelay = 50 * time.Millisecond
	snapshotSettlePoll = 5 * time.Millisecond
	t.Cleanup(func() {
		snapshotSettleDelay, snapshotSettlePoll = prevDelay, prevPoll
	})
}

var fixtureOptions = launchOptions{extraTrustedSuffixes: []string{".127.0.0.1"}, ignoreCertErrors: true}

func fixtureConfig(srv *httptest.Server, binary string) browserConfig {
	return browserConfig{FrameURL: srv.URL + "/api/unstable/dataviz-mcp-ui", Version: "bits-test-fixture", BrowserPath: binary}
}

func decodeStill(t *testing.T, data []byte) image.Image {
	t.Helper()
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if b := img.Bounds(); b.Dx() != defaultViewportWidth*defaultDeviceScaleFactor || b.Dy() != defaultViewportHeight*defaultDeviceScaleFactor {
		t.Fatalf("still is %dx%d, want the viewport at 2x", b.Dx(), b.Dy())
	}
	return img
}

// painted reports the still's corner, the app's background, and whether its
// center shows the fixture's dark (blue) or light (red) box.
func painted(img image.Image) (corner color.NRGBA, dark bool) {
	corner = color.NRGBAModel.Convert(img.At(5, 5)).(color.NRGBA)
	b := img.Bounds()
	center := color.NRGBAModel.Convert(img.At(b.Dx()/2, b.Dy()/2)).(color.NRGBA)
	return corner, center.A != 0 && center.B > center.R
}

func TestChromeEndToEnd(t *testing.T) {
	binary := requireChromeIntegration(t)
	shortSnapshotSettle(t)
	srv := startFixtureServer(t, fixtureAppHTML)
	c := newChromium(fixtureConfig(srv, binary), fixtureOptions)
	defer c.close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// A relayed app: the frame calls a tool before it initializes, and
	// reports a failed lookup in its own view.
	relay := &fixtureTools{lookup: lookupError}
	theme := Theme{Dark: true}
	tab, err := c.tab(ctx, ctx, theme, relay.call)
	if err != nil {
		t.Fatal(err)
	}
	if err := tab.present(ctx, presentedApp, theme); err != nil {
		t.Fatal(err)
	}
	data, err := tab.snapshot(ctx, snapshotSettleDelay)
	if err != nil {
		t.Fatal(err)
	}
	corner, dark := painted(decodeStill(t, data))
	if corner.A != 0 || !dark {
		t.Fatalf("still corner = %v, dark box = %v; want a transparent background and the dark box", corner, dark)
	}
	if relay.flags.Load() != 1 {
		t.Fatalf("_dd_gff calls = %d, want 1", relay.flags.Load())
	}
	report := relay.latest()
	init := report.Init
	if !hasKey(init.HostCapabilities, "openLinks") || !hasKey(init.HostCapabilities, "serverTools") || len(init.HostCapabilities) != 2 {
		t.Errorf("host capabilities = %v, want openLinks and serverTools", init.HostCapabilities)
	}
	if init.HostInfo.Name != "bits-viz" || init.HostInfo.Version != "bits-test-fixture" {
		t.Errorf("host info = %+v", init.HostInfo)
	}
	hc := init.HostContext
	if hc.Theme != "dark" || hc.DisplayMode != "inline" || !slices.Equal(hc.AvailableDisplayModes, []string{"inline"}) ||
		hc.ContainerDimensions["maxHeight"] != maxContentHeight || hasKey(hc.ContainerDimensions, "height") ||
		hc.Presentation["padding"] != "sm" || hc.Presentation["hideChrome"] != nil || hc.InlineCharts != "expanded" ||
		hc.Styles.Variables["--color-background-primary"] != "transparent" {
		t.Errorf("initial host context = %+v", hc)
	}
	if report.DisplayModeResponses != 1 || report.DisplayMode != "inline" {
		t.Errorf("display mode answered %d times with %q, want once with inline", report.DisplayModeResponses, report.DisplayMode)
	}
	wantNotifications := []string{"ui/notifications/host-context-changed", "ui/notifications/tool-input", "ui/notifications/tool-result"}
	if !slices.Equal(report.Notifications, wantNotifications) {
		t.Errorf("notifications = %v, want %v", report.Notifications, wantNotifications)
	}
	if len(report.Contexts) != 1 || report.Contexts[0].ToolInfo == nil || report.Contexts[0].ToolInfo.Tool.Name != "show_ui" {
		t.Errorf("presented host context = %+v, want the tool named", report.Contexts)
	}
	if string(report.LookupResult) != lookupError {
		t.Errorf("lookup result = %s, want the tool's own error", report.LookupResult)
	}

	// A legacy chart whose data callback fails cannot show a still.
	legacy := &fixtureTools{lookup: lookupError}
	legacyTab, err := c.tab(ctx, ctx, theme, legacy.call)
	if err != nil {
		t.Fatal(err)
	}
	app := presentedApp
	app.RelayHandle = ""
	if err := legacyTab.present(ctx, app, theme); err != nil {
		t.Fatal(err)
	}
	if _, err := legacyTab.snapshot(ctx, snapshotSettleDelay); err == nil {
		t.Fatal("legacy chart with a failed data callback captured a still")
	}

	c.close()
	if !tab.exited() || !legacyTab.exited() {
		t.Fatal("tabs did not exit after close")
	}
}

// A theme change reaches the initialized app in place: no reload, and the
// still that follows shows the new theme and background.
func TestChromeThemeInPlace(t *testing.T) {
	binary := requireChromeIntegration(t)
	shortSnapshotSettle(t)
	srv := startFixtureServer(t, fixtureAppHTML)
	c := newChromium(fixtureConfig(srv, binary), fixtureOptions)
	defer c.close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	light := Theme{Background: "#f2f3f5"}
	dark := Theme{Dark: true, Background: "#22252f"}
	tools := &fixtureTools{lookup: `{}`}
	tab, err := c.tab(ctx, ctx, light, tools.call)
	if err != nil {
		t.Fatal(err)
	}
	if err := tab.present(ctx, presentedApp, light); err != nil {
		t.Fatal(err)
	}
	if _, err := tab.snapshot(ctx, snapshotSettleDelay); err != nil {
		t.Fatal(err)
	}
	for _, want := range []Theme{dark, light, dark} {
		if err := tab.syncTheme(ctx, want); err != nil {
			t.Fatal(err)
		}
		data, err := tab.snapshot(ctx, themeSettle)
		if err != nil {
			t.Fatal(err)
		}
		corner, gotDark := painted(decodeStill(t, data))
		if got := fmt.Sprintf("#%02x%02x%02x", corner.R, corner.G, corner.B); corner.A != 255 || got != want.Background || gotDark != want.Dark {
			t.Fatalf("still after %+v: corner %s (alpha %d), dark box %v", want, got, corner.A, gotDark)
		}
		report := tools.latest()
		last := report.Contexts[len(report.Contexts)-1]
		if last.Theme != themeName(want.Dark) || last.Styles.Variables["--color-background-primary"] != want.Background || last.ToolInfo == nil {
			t.Fatalf("host context after %+v = %+v", want, last)
		}
		if report.Initializes != 1 || tab.exited() {
			t.Fatalf("the app initialized %d times; tab exited = %v", report.Initializes, tab.exited())
		}
	}
}

// liveFixtureHTML turns red under the pointer, writing where it is, and blue
// again once it leaves, over all but the page's top-left corner. It reports
// its moves, clicks and leaving, asks to open a link before any click, and
// on a click asks for an untrusted page and two trusted ones. It reports
// each answer.
const liveFixtureHTML = `<!doctype html>
<html>
<head><meta charset="utf-8"><style>
  html, body { margin: 0; width: 100%; height: 100%; }
  #box { position: absolute; inset: 1px 0 0 1px; background: #1e88e5; font: 40px sans-serif; }
  #box.hover { background: #e53935; }
</style></head>
<body>
  <div id="box"></div>
  <script>
    let calls = 0;
    function post(msg) { window.parent.postMessage(msg, '*'); }
    function call(name, args) { post({ jsonrpc: '2.0', id: 'call-' + calls++, method: 'tools/call', params: { name, arguments: args } }); }
    function open(id, url) { post({ jsonrpc: '2.0', id, method: 'ui/open-link', params: { url } }); }
    const box = document.getElementById('box');
    box.addEventListener('mousemove', (e) => {
      box.className = 'hover';
      box.textContent = e.clientX + ',' + e.clientY;
      call('_test_move', { x: e.clientX, y: e.clientY });
    });
    box.addEventListener('mouseleave', () => {
      box.className = '';
      call('_test_leave', {});
    });
    box.addEventListener('click', (e) => {
      call('_test_click', { x: e.clientX, y: e.clientY });
      open('untrusted', 'https://evil.example.com/');
      open('first', 'https://app.datadoghq.com/dash/1');
      open('second', 'https://app.datadoghq.com/dash/2');
    });
    window.addEventListener('message', (event) => {
      const msg = event.data;
      if (!msg || msg.jsonrpc !== '2.0') return;
      if (msg.id === 'init') post({ jsonrpc: '2.0', method: 'ui/notifications/initialized' });
      if (['unclicked', 'untrusted', 'first', 'second'].includes(msg.id)) call('_test_link', { id: msg.id, opened: !msg.error });
      if (msg.method === 'ui/notifications/tool-result') {
        post({ jsonrpc: '2.0', method: 'ui/notifications/size-changed', params: { height: 320 } });
        open('unclicked', 'https://app.datadoghq.com/dash/0');
      }
    });
    post({ jsonrpc: '2.0', id: 'init', method: 'ui/initialize', params: { protocolVersion: '2026-01-26' } });
  </script>
</body>
</html>`

// A live tab streams 2x frames of its viewport, maps input onto it, keeps
// streaming while another tab captures, opens only a trusted page, once per
// click and never without one, and rests without the hover.
func TestChromeLive(t *testing.T) {
	binary := requireChromeIntegration(t)
	shortSnapshotSettle(t)
	srv := startFixtureServer(t, liveFixtureHTML)
	c := newChromium(fixtureConfig(srv, binary), fixtureOptions)
	defer c.close()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	type point struct{ X, Y float64 }
	type answer struct {
		ID     string
		Opened bool
	}
	moves := make(chan point, 64)
	clicks := make(chan point, 4)
	leaves := make(chan struct{}, 4)
	answers := make(chan answer, 8)
	tools := func(_ context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
		var p point
		var a answer
		var err error
		switch name {
		case "_test_move":
			if err = json.Unmarshal(args, &p); err == nil {
				moves <- p
			}
		case "_test_click":
			if err = json.Unmarshal(args, &p); err == nil {
				clicks <- p
			}
		case "_test_leave":
			leaves <- struct{}{}
		case "_test_link":
			if err = json.Unmarshal(args, &a); err == nil {
				answers <- a
			}
		}
		return json.RawMessage(`{}`), err
	}
	theme := Theme{Dark: true}
	tab, err := c.tab(ctx, ctx, theme, tools)
	if err != nil {
		t.Fatal(err)
	}
	if err := tab.present(ctx, presentedApp, theme); err != nil {
		t.Fatal(err)
	}
	if a := receive(t, answers); a != (answer{"unclicked", false}) {
		t.Fatalf("answer = %+v, want a link without a click refused", a)
	}
	feed, err := tab.stream(ctx, liveSettle, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	decode := func(data []byte) image.Image {
		t.Helper()
		img, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		if b := img.Bounds(); b.Dx() != defaultViewportWidth*defaultDeviceScaleFactor || b.Dy() != 640 {
			t.Fatalf("frame is %dx%d, want the 320 px viewport at 2x", b.Dx(), b.Dy())
		}
		return img
	}
	hovered := func(img image.Image) bool {
		b := img.Bounds()
		center := color.NRGBAModel.Convert(img.At(b.Dx()/2, b.Dy()/2)).(color.NRGBA)
		return center.R > center.B
	}
	dispatch := func(in Input) {
		t.Helper()
		if err := tab.dispatch(ctx, in); err != nil {
			t.Fatal(err)
		}
	}

	dispatch(Input{Kind: Move, X: 0.25, Y: 0.5})
	if p := receive(t, moves); p != (point{defaultViewportWidth / 4, 160}) {
		t.Fatalf("move landed at %+v, want %d,160", p, defaultViewportWidth/4)
	}
	// Frames follow until one shows the hover.
	for !hovered(decode(receive(t, feed.frames).data)) {
	}

	// Another tab takes the front for its capture, then gives it back.
	quiet := func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{}`), nil
	}
	other, err := c.tab(ctx, ctx, theme, quiet)
	if err != nil {
		t.Fatal(err)
	}
	defer other.close()
	if err := other.present(ctx, presentedApp, theme); err != nil {
		t.Fatal(err)
	}
	if _, err := other.snapshot(ctx, snapshotSettleDelay); err != nil {
		t.Fatal(err)
	}
	select {
	case <-feed.frames:
	default:
	}
	dispatch(Input{Kind: Move, X: 0.5, Y: 0.5})
	if p := receive(t, moves); p != (point{defaultViewportWidth / 2, 160}) {
		t.Fatalf("move landed at %+v", p)
	}
	decode(receive(t, feed.frames).data) // the live tab still paints

	dispatch(Input{Kind: Press, X: 0.5, Y: 0.25, Button: ButtonLeft})
	dispatch(Input{Kind: Release, X: 0.5, Y: 0.25, Button: ButtonLeft})
	if p := receive(t, clicks); p != (point{defaultViewportWidth / 2, 80}) {
		t.Fatalf("click landed at %+v, want %d,80", p, defaultViewportWidth/2)
	}
	opened := map[string]bool{}
	for range 3 {
		a := receive(t, answers)
		opened[a.ID] = a.Opened
	}
	link := receive(t, feed.links)
	want := map[string]bool{"untrusted": false, "first": link == "https://app.datadoghq.com/dash/1", "second": link == "https://app.datadoghq.com/dash/2"}
	if !maps.Equal(opened, want) || opened["first"] == opened["second"] {
		t.Fatalf("opened %v with link %q, want only one trusted page", opened, link)
	}

	dispatch(Input{Kind: Move})
	receive(t, leaves)
	if err := tab.endStream(ctx); err != nil {
		t.Fatal(err)
	}
	data, err := tab.snapshot(ctx, liveSettle)
	if err != nil {
		t.Fatal(err)
	}
	if hovered(decode(data)) {
		t.Fatal("the chart rested hovered")
	}

	// Capping screencast bounds scales live frames proportionally without
	// altering pointer coordinates or viewport DPR.
	feed, err = tab.stream(ctx, 0, 1000, 430)
	if err != nil {
		t.Fatal(err)
	}
	dispatch(Input{Kind: Move, X: 0.25, Y: 0.5})
	if p := receive(t, moves); p != (point{defaultViewportWidth / 4, 160}) {
		t.Fatalf("capped move landed at %+v, want %d,160", p, defaultViewportWidth/4)
	}
	for {
		lf := receive(t, feed.frames)
		img, err := png.Decode(bytes.NewReader(lf.data))
		if err != nil {
			t.Fatal(err)
		}
		b := img.Bounds()
		if b.Dx() > 1000 || b.Dy() > 430 {
			t.Fatalf("capped frame is %dx%d, want <= 1000x430", b.Dx(), b.Dy())
		}
		// 1040x320 viewport scaled into 1000x430 fits width 1000 (1000x308),
		// while metadata preserves the exact 2x viewport size (2080x640).
		if b.Dx() != 1000 || b.Dy() < 306 || b.Dy() > 310 {
			t.Fatalf("capped frame is %dx%d, want ~1000x308", b.Dx(), b.Dy())
		}
		wantW, wantH := int(defaultViewportWidth*defaultDeviceScaleFactor), int(320*defaultDeviceScaleFactor)
		if lf.width != wantW || lf.height != wantH {
			t.Fatalf("capped frame viewport = %dx%d, want %dx%d", lf.width, lf.height, wantW, wantH)
		}
		if hovered(img) {
			break
		}
	}
	if err := tab.endStream(ctx); err != nil {
		t.Fatal(err)
	}
}

func hasKey[V any](m map[string]V, key string) bool {
	_, ok := m[key]
	return ok
}

func TestTabOutlivesStartupContext(t *testing.T) {
	binary := requireChromeIntegration(t)
	shortSnapshotSettle(t)
	srv := startFixtureServer(t, fixtureAppHTML)
	cfg := fixtureConfig(srv, binary)

	lifetime, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	startup, stopStartup := context.WithCancel(lifetime)
	defer stopStartup()

	b, err := startBrowser(lifetime, startup, binary, cfg, fixtureOptions)
	if err != nil {
		t.Fatal(err)
	}
	defer b.close()
	theme := Theme{Dark: true}
	hostHTML, err := renderHostHTML(cfg, theme, b.trustedSuffixes)
	if err != nil {
		t.Fatal(err)
	}
	tools := &fixtureTools{lookup: `{}`}
	tab, err := b.openTab(startup, hostHTML, theme, tools.call)
	if err != nil {
		t.Fatal(err)
	}
	defer tab.close()
	stopStartup()

	if err := tab.present(lifetime, presentedApp, theme); err != nil {
		t.Fatal(err)
	}
	data, err := tab.snapshot(lifetime, snapshotSettleDelay)
	if err != nil {
		t.Fatalf("startup cancellation stopped an initialized tab: %v", err)
	}
	if _, dark := painted(decodeStill(t, data)); !dark {
		t.Fatal("the still does not show the app")
	}
}

func TestApplyContentHeightOrderingAndCoalescing(t *testing.T) {
	newTestTab := func(fn func(context.Context, int64) error) *cdpTab {
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		return &cdpTab{
			browser:       &browser{},
			tabCtx:        ctx,
			tabCancel:     cancel,
			desiredHeight: defaultViewportHeight,
			appliedHeight: defaultViewportHeight,
			resizeFn:      fn,
		}
	}

	t.Run("250 then 450 while 250 is in flight settles on 450", func(t *testing.T) {
		started250 := make(chan struct{})
		release250 := make(chan struct{})
		var mu sync.Mutex
		var applied []int64

		tab := newTestTab(func(_ context.Context, h int64) error {
			mu.Lock()
			applied = append(applied, h)
			mu.Unlock()
			if h == 250 {
				close(started250)
				<-release250
			}
			return nil
		})
		defer tab.close()

		tab.applyContentHeight(250)
		<-started250
		// Second resize back to 450 arrives before 250 finishes; must not be dropped.
		tab.applyContentHeight(450)
		close(release250)
		tab.callbacks.wg.Wait()

		mu.Lock()
		got := slices.Clone(applied)
		mu.Unlock()
		if !slices.Equal(got, []int64{250, 450}) {
			t.Fatalf("applied heights = %v, want [250 450]", got)
		}
		if tab.appliedHeight != 450 || tab.busy.Load() != 0 {
			t.Fatalf("final appliedHeight=%d busy=%d, want 450/0", tab.appliedHeight, tab.busy.Load())
		}
	})

	t.Run("rapid intermediate heights coalesce to latest", func(t *testing.T) {
		started250 := make(chan struct{})
		release250 := make(chan struct{})
		var mu sync.Mutex
		var applied []int64

		tab := newTestTab(func(_ context.Context, h int64) error {
			mu.Lock()
			applied = append(applied, h)
			mu.Unlock()
			if h == 250 {
				close(started250)
				<-release250
			}
			return nil
		})
		defer tab.close()

		tab.applyContentHeight(250)
		<-started250
		tab.applyContentHeight(300)
		tab.applyContentHeight(380)
		tab.applyContentHeight(420)
		close(release250)
		tab.callbacks.wg.Wait()

		mu.Lock()
		got := slices.Clone(applied)
		mu.Unlock()
		if !slices.Equal(got, []int64{250, 420}) {
			t.Fatalf("applied heights = %v, want [250 420]", got)
		}
	})

	t.Run("epsilon clamping", func(t *testing.T) {
		var mu sync.Mutex
		var applied []int64
		tab := newTestTab(func(_ context.Context, h int64) error {
			mu.Lock()
			applied = append(applied, h)
			mu.Unlock()
			return nil
		})
		defer tab.close()

		// Within epsilon of defaultViewportHeight (450): ignored.
		tab.applyContentHeight(453)
		tab.callbacks.wg.Wait()
		if len(applied) != 0 {
			t.Fatalf("expected epsilon height to be ignored, got %v", applied)
		}

		// Short heights and small step increases above epsilon are honored.
		for _, h := range []float64{56, 60, 64, 74} {
			tab.applyContentHeight(h)
			tab.callbacks.wg.Wait()
		}
		tab.applyContentHeight(0.4) // clamps to 1
		tab.callbacks.wg.Wait()
		tab.applyContentHeight(2000) // clamps to maxContentHeight (1200)
		tab.callbacks.wg.Wait()

		mu.Lock()
		got := slices.Clone(applied)
		mu.Unlock()
		want := []int64{56, 60, 64, 74, 1, maxContentHeight}
		if !slices.Equal(got, want) {
			t.Fatalf("applied heights = %v, want %v", got, want)
		}
	})
}

// The app may open only a trusted page, and only right after a click: it
// cannot send the user anywhere on its own.
func TestOpenLink(t *testing.T) {
	for name, tc := range map[string]struct {
		url     string
		clicked time.Duration // ago; zero for never
		pending bool
		opened  bool
	}{
		"after a click":    {url: "https://app.datadoghq.com/dash/1", clicked: time.Second, opened: true},
		"untrusted":        {url: "https://evil.example.com/", clicked: time.Second},
		"plain http":       {url: "http://app.datadoghq.com/dash/1", clicked: time.Second},
		"without a click":  {url: "https://app.datadoghq.com/dash/1"},
		"long after":       {url: "https://app.datadoghq.com/dash/1", clicked: linkClickWindow + time.Second},
		"behind a pending": {url: "https://app.datadoghq.com/dash/1", clicked: time.Second, pending: true},
	} {
		t.Run(name, func(t *testing.T) {
			tab := &cdpTab{
				browser: &browser{trustedSuffixes: defaultTrustedDomainSuffixes},
				links:   make(chan string, 1),
			}
			if tc.clicked != 0 {
				tab.clicked.Store(time.Now().Add(-tc.clicked).UnixNano())
			}
			if tc.pending {
				tab.links <- "https://app.datadoghq.com/other"
			}
			err := tab.openLink(tc.url)
			if (err == nil) != tc.opened {
				t.Fatalf("openLink(%q) = %v, want opened %v", tc.url, err, tc.opened)
			}
			select {
			case got := <-tab.links:
				if !tc.opened && !tc.pending || tc.opened && got != tc.url {
					t.Fatalf("link = %q", got)
				}
			default:
				if tc.opened {
					t.Fatal("no link for the session")
				}
			}
			if tc.opened {
				if err := tab.openLink(tc.url); err == nil {
					t.Fatal("one click authorized a second link")
				}
			}
		})
	}
}

func TestScreencastBounds(t *testing.T) {
	for name, tc := range map[string]struct {
		maxW, maxH   int
		wantW, wantH int64
	}{
		"zero defaults to 2x":         {0, 0, maxScreencastWidth, maxScreencastHeight},
		"negative defaults to 2x":     {-10, -5, maxScreencastWidth, maxScreencastHeight},
		"within ceiling":              {1400, 600, 1400, 600},
		"clamps above 2x ceiling":     {3000, 4000, maxScreencastWidth, maxScreencastHeight},
		"clamps width only":           {2500, 500, maxScreencastWidth, 500},
		"minimum 1x1":                 {1, 1, 1, 1},
		"partial zero falls back dim": {1000, 0, 1000, maxScreencastHeight},
	} {
		t.Run(name, func(t *testing.T) {
			w, h := screencastBounds(tc.maxW, tc.maxH)
			if w != tc.wantW || h != tc.wantH {
				t.Fatalf("screencastBounds(%d, %d) = %dx%d, want %dx%d", tc.maxW, tc.maxH, w, h, tc.wantW, tc.wantH)
			}
		})
	}
}
