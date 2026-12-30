// Package viz shows Datadog views, MCP apps and legacy charts, as terminal
// pictures, and streams a chart live under the pointer, without exposing the
// browser or credentials to callers.
package viz

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image/png"
	"time"

	"github.com/datadog-labs/bits-cli/internal/assistant"
)

// DatavizURI is the only app resource the local browser hosts.
const DatavizURI = "ui://apps/dataviz"

// Mode is what a client can show. It only degrades: Browser, then
// Snapshots once Chromium cannot run, then Links once Datadog refuses
// snapshots.
type Mode uint8

const (
	Browser   Mode = iota // local Chromium stills, live charts and full apps; snapshots of charts it cannot host
	Snapshots             // Datadog snapshots of charts
	Links                 // no pictures: every view is a link
)

// Shows reports whether a client in mode m works on r, so a caller can
// reserve space before the first event. A view it shows may still fail.
func (m Mode) Shows(r Request) bool {
	chart := r.Summary().Chart != nil
	if r.LegacyWidget != nil {
		return m != Links && chart
	}
	app := r.App
	if app.ResourceURI != DatavizURI {
		return false
	}
	switch m {
	case Browser:
		return chart || len(app.Result) > 0 && app.RelayHandle != "" || r.CanRestore()
	case Snapshots:
		return chart || len(app.Result) == 0 && r.CanRestore()
	case Links:
	}
	return false
}

// ViewID names one view for the life of a Client. The caller picks it; 0 is
// never a view.
type ViewID uint64

// Theme is the terminal surface a view matches.
type Theme struct {
	Dark       bool
	Background string // CSS color for --color-background-primary; "" is transparent
}

// Request borrows one app or legacy widget read-only.
type Request struct {
	App                       assistant.AppPayload
	LegacyWidget              *assistant.LegacyWidget
	ConversationID, MessageID string // locate a saved app for RestoreApp
	Theme                     Theme
}

// CanRestore reports whether the server saved the app and supplied its identity.
func (r Request) CanRestore() bool {
	return r.App.Restorable && r.ConversationID != "" && r.MessageID != ""
}

// Summary is the title and chart of r's payload: the legacy widget's own
// when it has one.
func (r Request) Summary() assistant.ViewSummary {
	if w := r.LegacyWidget; w != nil {
		return assistant.ViewSummary{Title: w.Title, Chart: w.Chart(time.Now())}
	}
	return r.App.Summary()
}

// Phase is where a view stands.
type Phase uint8

const (
	Loading Phase = iota // a still is on its way; the last Frame, if any, stays until replaced
	Still                // the last Frame is current
	Live                 // the view streams under the pointer; Frames follow
	Failed               // Reason says why
)

// LiveState reports whether a local browser frame can enter live mode on hover.
type LiveState uint8

const (
	LiveReady       LiveState = iota // local browser frame can go live
	LiveFailed                       // last live attempt or rest failed; hover may still recover
	LiveUnavailable                  // view can no longer go live (e.g. unsaved relay expired)
)

// State is one view as the client last left it.
type State struct {
	Phase   Phase
	Live    LiveState
	Reason  string                // for Failed only
	Summary assistant.ViewSummary // of the payload the view shows now, restored or not
}

// Event is one update. Events for a view arrive in order. An undelivered
// Frame is replaced by a newer one; a Link is never merged away.
type Event struct {
	View  ViewID
	Mode  Mode // the client's mode once this happened
	State State
	Frame *Snapshot // new pixels, or nil when they did not change
	Link  string    // a trusted page the user clicked to open, or ""
}

// Snapshot is an immutable PNG. Consumers must not modify PNG().
type Snapshot struct {
	png                       []byte
	width, height             int
	layoutWidth, layoutHeight int
	local                     bool
}

// NewSnapshot validates and copies a PNG of at most 8192 px a side and
// 16 Mpx. local says the local browser drew it.
func NewSnapshot(data []byte, local bool) (*Snapshot, error) {
	s, err := sizedPNG(data, local)
	if err != nil {
		return nil, err
	}
	if _, err := png.Decode(bytes.NewReader(data)); err != nil {
		return nil, err
	}
	s.png = append([]byte(nil), data...)
	return s, nil
}

// sizedPNG checks a PNG's dimensions without decoding or copying its pixels,
// for the browser's own frames.
func sizedPNG(data []byte, local bool) (*Snapshot, error) {
	config, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if config.Width > 8192 || config.Height > 8192 || config.Width*config.Height > 16<<20 {
		return nil, errors.New("snapshot dimensions exceed limit")
	}
	return &Snapshot{png: data, width: config.Width, height: config.Height, local: local}, nil
}

// WithLayoutSize returns a copy of s whose layout dimensions are width by
// height, while keeping the encoded PNG dimensions in Width and Height.
// Non-positive dimensions reset the layout size to the encoded size.
func (s *Snapshot) WithLayoutSize(width, height int) *Snapshot {
	cp := *s
	if width > 0 && height > 0 {
		cp.layoutWidth, cp.layoutHeight = width, height
	} else {
		cp.layoutWidth, cp.layoutHeight = 0, 0
	}
	return &cp
}

// PNG returns the encoded image without copying.
func (s *Snapshot) PNG() []byte { return s.png }
func (s *Snapshot) Width() int  { return s.width }
func (s *Snapshot) Height() int { return s.height }

// LayoutSize returns the dimensions to size the image box to: the 2x viewport
// dimensions for a capped screencast frame, or Width and Height otherwise.
func (s *Snapshot) LayoutSize() (width, height int) {
	if s.layoutWidth > 0 && s.layoutHeight > 0 {
		return s.layoutWidth, s.layoutHeight
	}
	return s.width, s.height
}

// Local reports whether the local browser drew the pixels, so the view can
// go live.
func (s *Snapshot) Local() bool { return s.local }

// API reaches the Assistant; *assistant.Client implements it. The server
// decides which tools an app may call.
type API interface {
	RestoreApp(ctx context.Context, conversationID, messageID string) (assistant.AppPayload, error)
	CallAppTool(ctx context.Context, relayHandle, name string, arguments json.RawMessage) (json.RawMessage, error)
	RenderSnapshot(context.Context, assistant.SnapshotOptions) ([]byte, error)
}

// Backend is one login's access, which Config.Connect supplies.
type Backend struct {
	API API
	// CallLegacyTool serves the direct, read-only MCP route of legacy charts;
	// nil sends them to snapshots.
	CallLegacyTool func(ctx context.Context, name string, arguments json.RawMessage) (json.RawMessage, error)
	FrameURL       string   // the dataviz app over HTTPS; "" switches Browser to Snapshots
	TrustedHosts   []string // exact hostnames trusted besides production suffixes
}

// Config binds a client to one login. Recreate the client on account changes.
type Config struct {
	Mode Mode
	// Connect runs once off the caller's goroutine before the first load,
	// retrying once on failure. It is never called after Close returns.
	Connect     func(context.Context) (Backend, error)
	BrowserPath string // an executable path or command name; "" discovers
	Version     string
}
