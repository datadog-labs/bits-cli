package viz

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/page"
	cdpruntime "github.com/chromedp/cdproto/runtime"
	"github.com/chromedp/cdproto/security"
	"github.com/chromedp/chromedp"

	"github.com/datadog-labs/bits-cli/internal/assistant"
)

const (
	nativeBridgeName = "nativeBridge"
	maxContentHeight = 1200
	// NOTE: 4px filters sub-pixel/border jitter without clipping short cards;
	// maxContentHeight bounds any buggy 100vh+Npx feedback loop.
	contentHeightEpsilon   = 4
	maxBridgeMessageBytes  = 32 << 20
	maxConcurrentCallbacks = 16
	// themeSettle is how long a tab stays quiet after a theme change before a
	// still: the app applies it over two React commits.
	themeSettle = 250 * time.Millisecond
	// linkClickWindow is how long after a click the app may open a link.
	linkClickWindow = 5 * time.Second
)

// A still waits for its tab to be quiet for snapshotSettleDelay, checking
// every snapshotSettlePoll. Tests shorten both.
var (
	snapshotSettleDelay = 3 * time.Second
	snapshotSettlePoll  = 100 * time.Millisecond
)

// toolCaller answers the app's tool calls with MCP CallToolResults. It must
// support concurrent calls and honor cancellation. Credentials stay with it,
// never in the browser.
type toolCaller func(ctx context.Context, name string, arguments json.RawMessage) (json.RawMessage, error)

// wireMessage is one JSON-RPC message between Bits and the app.
type wireMessage struct {
	JSONRPC string          `json:"jsonrpc,omitempty"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *wireError      `json:"error,omitempty"`
}

type wireError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// transparentBackgroundParams sends an explicit alpha=0. cdproto's cdp.RGBA
// tags A with omitzero, which drops 0 and causes Chrome to default alpha to 1.
type transparentBackgroundParams struct {
	Color transparentRGBA `json:"color"`
}

type transparentRGBA struct {
	R int64   `json:"r"`
	G int64   `json:"g"`
	B int64   `json:"b"`
	A float64 `json:"a"`
}

var setTransparentBackground = cdp.Command[transparentBackgroundParams, cdp.Empty]{
	Method: emulation.CommandSetDefaultBackgroundColorOverride,
}

// cdpTab is one tab of the shared browser hosting one app.
type cdpTab struct {
	browser        *browser
	tabCtx         context.Context
	tabCancel      context.CancelFunc
	mainFrameID    cdp.FrameID
	mainExecCtxID  atomic.Int64
	ready          chan struct{}
	readyOnce      sync.Once
	closeOnce      sync.Once
	callbacks      workers
	tools          toolCaller
	busy           atomic.Int64
	rejectBusy     atomic.Int64
	overloaded     atomic.Bool
	activity       atomic.Int64
	legacy         atomic.Bool
	legacyFailed   atomic.Bool
	sizeMu         sync.Mutex
	desiredHeight  int64
	appliedHeight  int64
	resizing       bool
	resizeFn       func(ctx context.Context, height int64) error
	theme          Theme
	shutdownMu     sync.Mutex
	shutdownReason string
	frames         chan liveFrame // the latest screencast frame; only onEvent sends
	links          chan string    // a link the app asked to open after a click
	clicked        atomic.Int64   // UnixNano of the last click dispatched to the tab
}

// openTab opens a tab serving hostHTML and returns once its app initialized.
// Errors are raw; callers classify them with launchError.
func (b *browser) openTab(startup context.Context, hostHTML string, theme Theme, tools toolCaller) (*cdpTab, error) {
	tabCtx, tabCancel, err := b.newTab(startup)
	if err != nil {
		return nil, err
	}
	t := &cdpTab{
		browser:       b,
		tabCtx:        tabCtx,
		tabCancel:     sync.OnceFunc(tabCancel),
		ready:         make(chan struct{}),
		tools:         tools,
		desiredHeight: defaultViewportHeight,
		appliedHeight: defaultViewportHeight,
		theme:         theme,
		frames:        make(chan liveFrame, 1),
		links:         make(chan string, 1),
	}
	t.activity.Store(time.Now().UnixNano())
	// Bound startup without tying the tab's lifetime to the startup context.
	stopStartup := context.AfterFunc(startup, t.tabCancel)
	if err := t.initPage(startup, hostHTML); err != nil {
		stopStartup()
		t.close()
		return nil, err
	}
	if !stopStartup() {
		t.close()
		return nil, startup.Err()
	}
	return t, nil
}

func (t *cdpTab) initPage(startup context.Context, hostHTML string) error {
	detached, err := chromedp.Detached(t.tabCtx)
	if err != nil {
		return err
	}
	go func() {
		select {
		case <-detached:
			t.tabCancel()
		case <-t.tabCtx.Done():
		}
	}()

	if t.browser.ignoreCertErrors {
		if _, err := chromedp.Call(t.tabCtx, security.SetIgnoreCertificateErrors, security.SetIgnoreCertificateErrorsParams{
			Ignore: true,
		}); err != nil {
			return err
		}
	}
	tree, err := chromedp.Call(t.tabCtx, page.GetFrameTree, cdp.Empty{})
	if err != nil {
		return err
	}
	if tree.FrameTree == nil || tree.FrameTree.Frame == nil {
		return errors.New("browser returned an empty frame tree")
	}
	t.mainFrameID = tree.FrameTree.Frame.ID
	t.browser.serve(t.mainFrameID, hostHTML)

	if _, err := chromedp.Call(t.tabCtx, cdpruntime.AddBinding, cdpruntime.AddBindingParams{
		Name: nativeBridgeName,
	}); err != nil {
		return err
	}
	if err := t.setViewportHeight(t.tabCtx, defaultViewportHeight); err != nil {
		return err
	}
	if _, err := chromedp.Call(t.tabCtx, setTransparentBackground, transparentBackgroundParams{
		Color: transparentRGBA{R: 0, G: 0, B: 0, A: 0},
	}); err != nil {
		return err
	}
	if err := t.applyEmulatedTheme(t.tabCtx, t.theme.Dark); err != nil {
		return err
	}
	if err := chromedp.Listen(t.tabCtx, t.onEvent); err != nil {
		return err
	}
	navRes, err := chromedp.Call(t.tabCtx, page.Navigate, page.NavigateParams{
		URL: hostPageURL,
	})
	if err != nil {
		return err
	}
	if navRes.ErrorText != "" {
		return fmt.Errorf("host page navigation failed: %s", navRes.ErrorText)
	}

	return t.waitReady(startup)
}

func (t *cdpTab) waitReady(ctx context.Context) error {
	timer := time.NewTimer(45 * time.Second)
	defer timer.Stop()
	select {
	case <-t.ready:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-t.tabCtx.Done():
		t.shutdownMu.Lock()
		reason := t.shutdownReason
		t.shutdownMu.Unlock()
		if reason != "" {
			return fmt.Errorf("visualization tab shut down before initialization: %s", reason)
		}
		return &startError{err: errors.New("visualization tab closed before initialization")}
	case <-timer.C:
		return errors.New("visualization tab initialization timed out")
	}
}

func (t *cdpTab) onEvent(ev any) {
	switch e := ev.(type) {
	case *cdpruntime.EventExecutionContextCreated:
		t.recordExecutionContext(e)
	case *cdpruntime.EventBindingCalled:
		t.handleBinding(e)
	case *page.EventScreencastFrame:
		t.screencastFrame(e)
	}
}

// screencastFrame acknowledges a frame, which lets Chromium send the next,
// and keeps it as the latest.
func (t *cdpTab) screencastFrame(e *page.EventScreencastFrame) {
	t.callbacks.spawn(func() {
		if _, err := chromedp.Call(t.tabCtx, page.ScreencastFrameAck, page.ScreencastFrameAckParams{SessionID: e.SessionID}); err != nil {
			slog.Debug("screencast frame not acknowledged", "error", err)
		}
	})
	frame := liveFrame{data: e.Data}
	if m := e.Metadata; m != nil && m.DeviceWidth > 0 && m.DeviceHeight > 0 {
		frame.width = int(math.Round(m.DeviceWidth * defaultDeviceScaleFactor))
		frame.height = int(math.Round(m.DeviceHeight * defaultDeviceScaleFactor))
	}
	select {
	case <-t.frames:
	default:
	}
	t.frames <- frame
}

func (t *cdpTab) recordExecutionContext(e *cdpruntime.EventExecutionContextCreated) {
	if e.Context == nil || e.Context.Origin != hostOrigin {
		return
	}
	var aux struct {
		IsDefault bool   `json:"isDefault"`
		FrameID   string `json:"frameId"`
	}
	if json.Unmarshal(e.Context.AuxData, &aux) != nil {
		return
	}
	if aux.IsDefault && aux.FrameID == string(t.mainFrameID) {
		t.mainExecCtxID.Store(int64(e.Context.ID))
	}
}

func (t *cdpTab) handleBinding(e *cdpruntime.EventBindingCalled) {
	if e.Name != nativeBridgeName {
		return
	}
	// Accept bridge calls only from the main host document context.
	mainCtxID := cdpruntime.ExecutionContextID(t.mainExecCtxID.Load())
	if mainCtxID == 0 || e.ExecutionContextID != mainCtxID {
		return
	}
	if len(e.Payload) > maxBridgeMessageBytes {
		return
	}
	var msg wireMessage
	if json.Unmarshal([]byte(e.Payload), &msg) != nil || msg.JSONRPC != "2.0" {
		return
	}
	t.activity.Store(time.Now().UnixNano())

	switch msg.Method {
	case "ui/notifications/initialized":
		t.readyOnce.Do(func() { close(t.ready) })
		return
	case "ui/notifications/size-changed":
		var params struct {
			Height float64 `json:"height"`
		}
		if json.Unmarshal(msg.Params, &params) == nil && params.Height > 0 {
			t.applyContentHeight(params.Height)
		}
		return
	case "ui/shutdown":
		var params struct {
			Reason string `json:"reason"`
		}
		if json.Unmarshal(msg.Params, &params) == nil && params.Reason != "" {
			t.shutdownMu.Lock()
			t.shutdownReason = params.Reason
			t.shutdownMu.Unlock()
		}
		// Cancel asynchronously so we never block chromedp's event loop under listenersMu.
		go t.tabCancel()
		return
	}

	// Notifications the host does not handle, such as inline chart previews,
	// need no answer.
	if len(msg.ID) == 0 {
		return
	}
	// Bound callbacks from the remote frame, including overload rejections.
	if t.busy.Add(1) > maxConcurrentCallbacks {
		t.busy.Add(-1)
		if t.rejectBusy.Add(1) > maxConcurrentCallbacks {
			t.rejectBusy.Add(-1)
			t.overloaded.Store(true)
			return
		}
		if !t.callbacks.spawn(func() {
			defer t.rejectBusy.Add(-1)
			t.reply(wireMessage{
				JSONRPC: "2.0",
				ID:      msg.ID,
				Error:   &wireError{-32000, "too many visualization requests"},
			})
		}) {
			t.rejectBusy.Add(-1)
		}
		return
	}
	if !t.callbacks.spawn(func() {
		defer func() {
			t.busy.Add(-1)
			t.activity.Store(time.Now().UnixNano())
		}()
		t.callback(msg)
	}) {
		t.busy.Add(-1)
	}
}

func (t *cdpTab) callback(msg wireMessage) {
	response := wireMessage{JSONRPC: "2.0", ID: msg.ID}
	var err error
	switch msg.Method {
	case "tools/call":
		var call struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err = json.Unmarshal(msg.Params, &call); err == nil {
			callCtx, cancel := context.WithTimeout(t.tabCtx, time.Minute)
			response.Result, err = t.tools(callCtx, call.Name, call.Arguments)
			cancel()
		}
		if t.legacy.Load() {
			var result struct {
				IsError bool `json:"isError"`
			}
			if err != nil || (json.Unmarshal(response.Result, &result) == nil && result.IsError) {
				t.legacyFailed.Store(true)
			}
		}
	case "ui/open-link":
		var link struct {
			URL string `json:"url"`
		}
		if err = json.Unmarshal(msg.Params, &link); err == nil {
			err = t.openLink(link.URL)
		}
	default:
		err = errors.New("unsupported visualization method")
	}
	if err != nil {
		slog.Debug("visualization request failed", "method", msg.Method, "error", err)
		response.Error = &wireError{-32000, "visualization tool request failed"}
		response.Result = nil
	}
	if response.Error == nil && len(response.Result) == 0 {
		response.Result = json.RawMessage(`{}`)
	}
	t.reply(response)
}

// reply answers the app. A reply that cannot reach it, as when the tab is
// closing, leaves nothing to answer.
func (t *cdpTab) reply(response wireMessage) {
	if err := t.sendToApp(t.tabCtx, response); err != nil {
		slog.Debug("visualization reply not sent", "error", err)
	}
}

// present shows app: the frame calls tools until it settles.
func (t *cdpTab) present(ctx context.Context, app assistant.AppPayload, theme Theme) error {
	callCtx, cancel := t.deriveCallContext(ctx)
	defer cancel()

	// A tab is bound to either the legacy connection or a live relay.
	t.legacy.Store(app.RelayHandle == "")
	t.legacyFailed.Store(false)
	t.overloaded.Store(false)
	t.activity.Store(time.Now().UnixNano())

	if err := t.syncTheme(ctx, theme); err != nil {
		return err
	}

	// Like other MCP Apps hosts, name the tool and send its input before its
	// result: apps label their loading state and telemetry with them.
	type tool struct {
		Name        string            `json:"name"`
		InputSchema map[string]string `json:"inputSchema"`
	}
	type toolInfo struct {
		ID   string `json:"id,omitempty"`
		Tool tool   `json:"tool"`
	}
	hostContext, err := json.Marshal(struct {
		ToolInfo toolInfo `json:"toolInfo"`
	}{toolInfo{app.ToolCallID, tool{app.ToolName, map[string]string{"type": "object"}}}})
	if err != nil {
		return err
	}
	input, err := json.Marshal(struct {
		Arguments json.RawMessage `json:"arguments,omitempty"`
	}{app.ToolInput})
	if err != nil {
		return err
	}
	for _, msg := range []wireMessage{
		{JSONRPC: "2.0", Method: "ui/notifications/host-context-changed", Params: hostContext},
		{JSONRPC: "2.0", Method: "ui/notifications/tool-input", Params: input},
		{JSONRPC: "2.0", Method: "ui/notifications/tool-result", Params: app.Result},
	} {
		if err := t.sendToApp(callCtx, msg); err != nil {
			return t.classifyCallError(ctx, err)
		}
	}
	t.activity.Store(time.Now().UnixNano())
	return nil
}

func clampContentHeight(contentHeight float64) int64 {
	if math.IsNaN(contentHeight) || contentHeight <= 1 {
		return 1
	}
	if contentHeight >= maxContentHeight {
		return maxContentHeight
	}
	return int64(math.Round(contentHeight))
}

func absInt64(n int64) int64 {
	if n < 0 {
		return -n
	}
	return n
}

// applyContentHeight fits the viewport to the app's content. Resizes run one
// at a time, and a height reported while one runs replaces any waiting one.
func (t *cdpTab) applyContentHeight(contentHeight float64) {
	target := clampContentHeight(contentHeight)
	t.sizeMu.Lock()
	baseline := t.appliedHeight
	if t.resizing {
		baseline = t.desiredHeight
	}
	if absInt64(target-baseline) < contentHeightEpsilon {
		t.sizeMu.Unlock()
		return
	}
	t.desiredHeight = target
	if t.resizing {
		t.sizeMu.Unlock()
		return
	}
	t.resizing = true
	t.busy.Add(1)
	t.sizeMu.Unlock()

	if !t.callbacks.spawn(t.drainResizes) {
		t.sizeMu.Lock()
		t.resizing = false
		t.sizeMu.Unlock()
		t.busy.Add(-1)
	}
}

func (t *cdpTab) drainResizes() {
	defer func() {
		t.busy.Add(-1)
		t.activity.Store(time.Now().UnixNano())
	}()
	for {
		t.sizeMu.Lock()
		target := t.desiredHeight
		if absInt64(target-t.appliedHeight) < contentHeightEpsilon {
			t.resizing = false
			t.sizeMu.Unlock()
			return
		}
		t.sizeMu.Unlock()

		err := t.resizeViewport(t.tabCtx, target)

		t.sizeMu.Lock()
		if err != nil {
			slog.Debug("visualization tab not resized", "error", err)
			t.desiredHeight = t.appliedHeight
			t.resizing = false
			t.sizeMu.Unlock()
			return
		}
		t.appliedHeight = target
		t.sizeMu.Unlock()
		t.activity.Store(time.Now().UnixNano())
	}
}

func (t *cdpTab) resizeViewport(ctx context.Context, height int64) error {
	if t.resizeFn != nil {
		return t.resizeFn(ctx, height)
	}
	return t.setViewportHeight(ctx, height)
}

func (t *cdpTab) setViewportHeight(ctx context.Context, height int64) error {
	_, err := chromedp.Call(ctx, emulation.SetDeviceMetricsOverride, emulation.SetDeviceMetricsOverrideParams{
		Width:             defaultViewportWidth,
		Height:            height,
		DeviceScaleFactor: defaultDeviceScaleFactor,
		Mobile:            false,
	})
	return err
}

// syncTheme switches the app's theme and background in place. The tab must
// be ready: the app only hears of a change after it initialized.
func (t *cdpTab) syncTheme(ctx context.Context, theme Theme) error {
	if t.theme == theme {
		return nil
	}
	callCtx, cancel := t.deriveCallContext(ctx)
	defer cancel()
	if t.theme.Dark != theme.Dark {
		if err := t.applyEmulatedTheme(callCtx, theme.Dark); err != nil {
			return t.classifyCallError(ctx, err)
		}
	}
	if err := t.evalJS(callCtx, "handleThemeChanged", map[string]string{
		"theme":      themeName(theme.Dark),
		"background": theme.cssBackground(),
	}); err != nil {
		return t.classifyCallError(ctx, err)
	}
	t.theme = theme
	// A still waits for the app to repaint from now on.
	t.activity.Store(time.Now().UnixNano())
	return nil
}

// applyEmulatedTheme keeps components that follow the system theme in line
// with the app's.
func (t *cdpTab) applyEmulatedTheme(ctx context.Context, dark bool) error {
	_, err := chromedp.Call(ctx, emulation.SetEmulatedMedia, emulation.SetEmulatedMediaParams{
		Features: []*emulation.MediaFeature{
			{Name: "prefers-color-scheme", Value: themeName(dark)},
		},
	})
	return err
}

func (t *cdpTab) sendToApp(ctx context.Context, value any) error {
	return t.evalJS(ctx, "sendToApp", value)
}

func (t *cdpTab) evalJS(ctx context.Context, fnName string, payload any) error {
	expr, err := prepareJSCall(fnName, payload)
	if err != nil {
		return err
	}
	params := cdpruntime.EvaluateParams{
		Expression: expr,
		ContextID:  cdpruntime.ExecutionContextID(t.mainExecCtxID.Load()),
	}
	res, err := chromedp.Call(ctx, cdpruntime.Evaluate, params)
	if err != nil {
		return err
	}
	if res.ExceptionDetails != nil {
		return fmt.Errorf("visualization tab JS %s failed: %s", fnName, res.ExceptionDetails.Text)
	}
	return nil
}

func (t *cdpTab) waitSettle(ctx context.Context, delay time.Duration) error {
	// The tab has no render-complete event; RPC inactivity is a heuristic.
	ticker := time.NewTicker(snapshotSettlePoll)
	defer ticker.Stop()
	for t.busy.Load() != 0 || time.Since(time.Unix(0, t.activity.Load())) < delay {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.tabCtx.Done():
			return errors.New("visualization tab exited")
		case <-ticker.C:
		}
	}
	return nil
}

// snapshot captures the tab once its frame was quiet for settle.
func (t *cdpTab) snapshot(ctx context.Context, settle time.Duration) ([]byte, error) {
	if err := t.waitSettle(ctx, settle); err != nil {
		return nil, err
	}
	if t.overloaded.Load() {
		return nil, errors.New("too many visualization requests")
	}
	// Legacy charts report data callback failures so their preview can be retried.
	// Relayed apps handle their own tool retries and error states.
	if t.legacyFailed.Load() {
		return nil, errors.New("visualization data request failed")
	}

	callCtx, cancel := t.deriveCallContext(ctx)
	defer cancel()
	// headless=new paints only the foreground tab: a background tab captures
	// as solid white.
	if err := t.browser.front(callCtx); err != nil {
		return nil, t.classifyCallError(ctx, err)
	}
	defer t.browser.leave(t)
	shotCtx, cancelTimeout := context.WithTimeout(callCtx, 10*time.Second)
	defer cancelTimeout()
	if _, err := chromedp.Call(shotCtx, page.BringToFront, cdp.Empty{}); err != nil {
		return nil, t.classifyCallError(ctx, err)
	}
	// Two animation frames let the compositor paint the front surface.
	awaitPromise := true
	if _, err := chromedp.Call(shotCtx, cdpruntime.Evaluate, cdpruntime.EvaluateParams{
		Expression:   "new Promise(r => requestAnimationFrame(() => requestAnimationFrame(r)))",
		ContextID:    cdpruntime.ExecutionContextID(t.mainExecCtxID.Load()),
		AwaitPromise: &awaitPromise,
	}); err != nil {
		return nil, t.classifyCallError(ctx, err)
	}

	fromSurface := true
	res, err := chromedp.Call(shotCtx, page.CaptureScreenshot, page.CaptureScreenshotParams{
		Format:      page.CaptureScreenshotFormatPng,
		FromSurface: &fromSurface,
	})
	if err != nil {
		return nil, t.classifyCallError(ctx, err)
	}
	return res.Data, nil
}

// openLink passes a trusted link on, only right after a click: the app cannot
// send the user anywhere on its own, and one click authorizes at most one
// link.
func (t *cdpTab) openLink(rawURL string) error {
	clicked := t.clicked.Load()
	switch {
	case !isTrustedURL(rawURL, t.browser.trustedSuffixes, t.browser.trustedHosts):
		return errors.New("untrusted link")
	case clicked == 0 || time.Since(time.Unix(0, clicked)) > linkClickWindow:
		return errors.New("link without a click")
	case !t.clicked.CompareAndSwap(clicked, 0):
		return errors.New("link without a click")
	}
	select {
	case t.links <- rawURL:
		return nil
	default:
		return errors.New("another link is pending")
	}
}

const (
	maxScreencastWidth  = defaultViewportWidth * defaultDeviceScaleFactor
	maxScreencastHeight = maxContentHeight * defaultDeviceScaleFactor
)

// screencastBounds clamps requested frame bounds to [1, 2x viewport]; zero or
// negative falls back to the full 2x ceiling.
func screencastBounds(maxWidth, maxHeight int) (width, height int64) {
	width = maxScreencastWidth
	if maxWidth > 0 {
		width = min(int64(maxWidth), maxScreencastWidth)
	}
	height = maxScreencastHeight
	if maxHeight > 0 {
		height = min(int64(maxHeight), maxScreencastHeight)
	}
	return width, height
}

// stream screencasts the tab once its frame was quiet for settle. Headless
// Chromium paints and routes input only to its front, focused tab, which the
// tab stays until endStream. Frames stay at most maxWidth x maxHeight pixels,
// up to the 2x scale of the stills at any viewport height.
func (t *cdpTab) stream(ctx context.Context, settle time.Duration, maxWidth, maxHeight int) (liveFeed, error) {
	if settle > 0 {
		if err := t.waitSettle(ctx, settle); err != nil {
			return liveFeed{}, err
		}
	}
	if t.overloaded.Load() {
		return liveFeed{}, errors.New("too many visualization requests")
	}
	if t.legacyFailed.Load() {
		return liveFeed{}, errors.New("visualization data request failed")
	}
	// Forget what an earlier session on this tab left.
	t.clicked.Store(0)
	select {
	case <-t.frames:
	default:
	}
	select {
	case <-t.links:
	default:
	}

	callCtx, cancel := t.deriveCallContext(ctx)
	defer cancel()
	if err := t.browser.front(callCtx); err != nil {
		return liveFeed{}, t.classifyCallError(ctx, err)
	}
	defer t.browser.leave(t)
	streamCtx, cancelTimeout := context.WithTimeout(callCtx, 10*time.Second)
	defer cancelTimeout()
	if _, err := chromedp.Call(streamCtx, page.BringToFront, cdp.Empty{}); err != nil {
		return liveFeed{}, t.classifyCallError(ctx, err)
	}
	if _, err := chromedp.Call(streamCtx, emulation.SetFocusEmulationEnabled, emulation.SetFocusEmulationEnabledParams{Enabled: true}); err != nil {
		return liveFeed{}, t.classifyCallError(ctx, err)
	}
	w, h := screencastBounds(maxWidth, maxHeight)
	if _, err := chromedp.Call(streamCtx, page.StartScreencast, page.StartScreencastParams{
		Format:        page.StartScreencastFormatPng,
		EveryNthFrame: 1,
		MaxWidth:      w,
		MaxHeight:     h,
	}); err != nil {
		return liveFeed{}, t.classifyCallError(ctx, err)
	}
	t.browser.live.Store(t)
	return liveFeed{frames: t.frames, links: t.links, done: t.tabCtx.Done()}, nil
}

// cdpButtons names each button and its bit in the pressed buttons.
var cdpButtons = [...]struct {
	name input.MouseButton
	bit  int64
}{
	ButtonNone:   {input.MouseButtonNone, 0},
	ButtonLeft:   {input.MouseButtonLeft, 1},
	ButtonRight:  {input.MouseButtonRight, 2},
	ButtonMiddle: {input.MouseButtonMiddle, 4},
}

// dispatch maps in onto the viewport as it is now, which an app may resize
// while it streams. A left-button release that reached the tab lets the app
// open one link.
//
// NOTE: input maps against the viewport's current height rather than tagging
// every event with the displayed frame's size, accepting a rare mid-resize
// offset.
func (t *cdpTab) dispatch(ctx context.Context, in Input) error {
	t.sizeMu.Lock()
	height := t.appliedHeight
	t.sizeMu.Unlock()
	button := cdpButtons[in.Button]
	params := input.DispatchMouseEventParams{
		X:       min(max(in.X*defaultViewportWidth, 0), defaultViewportWidth-1),
		Y:       min(max(in.Y*float64(height), 0), float64(height-1)),
		Button:  button.name,
		Buttons: button.bit,
	}
	switch in.Kind {
	case Move:
		params.Type = input.DispatchMouseEventTypeMouseMoved
	case Press:
		params.Type, params.ClickCount = input.DispatchMouseEventTypeMousePressed, 1
	case Release:
		params.Type, params.ClickCount, params.Buttons = input.DispatchMouseEventTypeMouseReleased, 1, 0
	}
	callCtx, cancel := t.deriveCallContext(ctx)
	defer cancel()
	timeoutCtx, stop := context.WithTimeout(callCtx, liveCallTimeout)
	defer stop()
	// Authorize before dispatching: Chromium can fire DOM click -> nativeBridge
	// before Input.dispatchMouseEvent's reply arrives.
	var releaseAt int64
	if in.Kind == Release && in.Button == ButtonLeft {
		releaseAt = time.Now().UnixNano()
		t.clicked.Store(releaseAt)
	}
	if _, err := chromedp.Call(timeoutCtx, input.DispatchMouseEvent, params); err != nil {
		if releaseAt != 0 {
			t.clicked.CompareAndSwap(releaseAt, 0)
		}
		return t.classifyCallError(ctx, err)
	}
	return nil
}

// endStream stops the screencast. No click authorizes a link from now on.
func (t *cdpTab) endStream(ctx context.Context) error {
	t.clicked.Store(0)
	t.browser.live.CompareAndSwap(t, nil)
	callCtx, cancel := t.deriveCallContext(ctx)
	defer cancel()
	_, stopErr := chromedp.Call(callCtx, page.StopScreencast, cdp.Empty{})
	_, focusErr := chromedp.Call(callCtx, emulation.SetFocusEmulationEnabled, emulation.SetFocusEmulationEnabledParams{Enabled: false})
	return errors.Join(stopErr, focusErr)
}

// classifyCallError distinguishes caller cancellation from a browser disconnect
// (which cancels tabCtx and causes chromedp to return context.Canceled).
func (t *cdpTab) classifyCallError(reqCtx context.Context, err error) error {
	if reqCtx.Err() != nil {
		return reqCtx.Err()
	}
	if errors.Is(err, context.Canceled) {
		return errors.New("visualization tab exited")
	}
	return err
}

func (t *cdpTab) deriveCallContext(ctx context.Context) (context.Context, func()) {
	callCtx, cancel := context.WithCancel(t.tabCtx)
	stop := context.AfterFunc(ctx, cancel)
	return callCtx, func() {
		stop()
		cancel()
	}
}

func (t *cdpTab) close() {
	t.closeOnce.Do(func() {
		t.browser.live.CompareAndSwap(t, nil)
		t.callbacks.stop(t.tabCancel)
		if t.mainFrameID != "" {
			t.browser.forget(t.mainFrameID)
		}
	})
}

func (t *cdpTab) exited() bool {
	return t.tabCtx.Err() != nil
}

func prepareJSCall(fnName string, payload any) (string, error) {
	if fnName == "" {
		return "", errors.New("empty JS function name")
	}
	for _, r := range fnName {
		isAlphaNum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if !isAlphaNum && r != '_' {
			return "", fmt.Errorf("invalid JS identifier %q", fnName)
		}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	if len(raw) > maxBridgeMessageBytes {
		return "", errors.New("visualization message too large")
	}
	quoted, err := json.Marshal(string(raw))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("if (typeof %s === 'function') { %s(JSON.parse(%s)); }", fnName, fnName, quoted), nil
}
