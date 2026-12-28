// Package graphics draws raster images in the transcript through the Kitty
// graphics protocol, and tracks whether the terminal can paint them.
//
// Image bytes cannot travel in a Bubble Tea view — ultraviolet's printString
// parses content into cells and drops unrecognized escape sequences. Hence
// virtual placement: pixels transmit out of band through tea.Raw, and the view
// holds only printable placeholder cells marking where to paint them.
package graphics

import (
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/kitty"

	"github.com/datadog-labs/bits-cli/internal/terminal"
)

// ProbeID and FileProbeID are distinct from every image ID so a probe reply
// cannot be mistaken for an image's.
const (
	ProbeID     = 31
	FileProbeID = 32
)

// cellSizeQuery asks for a cell's size in pixels (XTWINOPS 16).
var cellSizeQuery = ansi.WindowOp(16)

// Support is what the terminal is known to paint. Unsupported is final.
type Support uint8

const (
	Unknown Support = iota
	Supported
	Unsupported
)

// Detection combines protocol reachability with a terminal identity known to
// paint Unicode placeholders. Its zero value is ready to query.
type Detection struct {
	Support
	queried, probeOK bool
	force, fallback  bool
	terminal         string
	// fileProbe is the file the terminal reads to answer the t=t probe, until
	// it answered; fileTransport is whether it could.
	fileProbe     string
	fileTransport bool
	// cellWidth and cellHeight are a cell's pixels, once the terminal said.
	cellWidth, cellHeight int
}

// Query asks for graphics reachability, local file reads, XTVERSION, and the
// cell size in one write, followed by DA1. Its reply settles ignored queries
// without a timeout. BITS_GRAPHICS defaults to auto; on bypasses identity
// checks, and off skips the queries. Multiplexers stay disabled even with on.
func (d *Detection) Query() tea.Cmd {
	if d.queried || d.Support != Unknown {
		return nil
	}
	d.queried = true
	disabled, force, fallback := envGraphics()
	if disabled {
		d.Support = Unsupported
		return nil
	}
	d.force, d.fallback = force, fallback
	query := ansi.KittyGraphics(
		[]byte("AAAA"),
		"i="+strconv.Itoa(ProbeID), "s=1", "v=1", "a=q", "t=d", "f=24",
	)
	// Only a terminal on this machine reads the file; over SSH it cannot.
	// On Windows, os.CreateTemp inherits the temp directory's ACL rather than
	// enforcing 0600, so Windows stays on direct inline (t=d) transfer.
	if runtime.GOOS != "windows" {
		if path, err := tempFile("tty-graphics-protocol-probe-*", []byte{0, 0, 0}); err != nil {
			slog.Debug("graphics file probe skipped", "error", err)
		} else {
			d.fileProbe = path
			query += ansi.KittyGraphics(
				[]byte(base64.StdEncoding.EncodeToString([]byte(path))),
				"i="+strconv.Itoa(FileProbeID), "s=1", "v=1", "a=q", "t=t", "f=24",
			)
		}
	}
	return tea.Raw(query + ansi.RequestNameVersion + cellSizeQuery + ansi.RequestPrimaryDeviceAttributes)
}

// FileTransport reports whether the terminal reads images from local
// temporary files, sparing their base64 over the pty.
func (d *Detection) FileTransport() bool {
	return d.Support == Supported && d.fileTransport
}

// ObserveCellSize records the terminal's answer to the cell size query.
func (d *Detection) ObserveCellSize(width, height int) {
	if width > 0 && height > 0 {
		d.cellWidth, d.cellHeight = width, height
	}
}

// CellSize returns a cell's physical pixels, or 0, 0 until the terminal said.
func (d *Detection) CellSize() (width, height int) {
	return d.cellWidth, d.cellHeight
}

// CellAspect is a cell's height over its width: 2 until the terminal said.
func (d *Detection) CellAspect() float64 {
	if d.cellWidth == 0 {
		return 2
	}
	return float64(d.cellHeight) / float64(d.cellWidth)
}

// QueryCellSize asks for the cell size again, which a font change alters
// along with the window size.
func (d *Detection) QueryCellSize() tea.Cmd {
	if d.Support != Supported {
		return nil
	}
	return tea.Raw(cellSizeQuery)
}

// Close removes the file probe's file once the terminal answered, or once the
// program stops before it did. A terminal that read the file may have deleted
// it already.
func (d *Detection) Close() {
	if d.fileProbe == "" {
		return
	}
	if err := os.Remove(d.fileProbe); err != nil && !errors.Is(err, os.ErrNotExist) {
		slog.Debug("graphics file probe not removed", "error", err)
	}
	d.fileProbe = ""
}

// Observe records a graphics reply. An OK probe still needs an identity check
// at DA1: a terminal can answer OK without painting placeholders.
// Only the probe and the canary, an image every session stores, speak for the
// terminal: another image's error is that image's own problem.
func (d *Detection) Observe(event uv.KittyGraphicsEvent, canary int) {
	ok := string(event.Payload) == "OK"
	switch id := event.Options.ID; {
	case !ok && (id == ProbeID || id == canary):
		d.Support = Unsupported
	case ok && id == ProbeID && d.Support == Unknown:
		d.probeOK = true
	case id == FileProbeID:
		// Enable t=t only when the terminal also deleted the probe file:
		// a terminal that accepts a path outside its safe-delete temp dir
		// would otherwise leave every TransmitFile PNG behind.
		if ok && d.fileProbe != "" {
			_, err := os.Stat(d.fileProbe)
			d.fileTransport = errors.Is(err, os.ErrNotExist)
		}
		d.Close()
	}
}

// ObserveTerminalVersion records XTVERSION, which takes precedence over
// inherited environment markers. A multiplexer identity also vetoes on.
func (d *Detection) ObserveTerminalVersion(version string) {
	d.terminal = version
	switch terminalName(version) {
	case "tmux", "screen", "zellij":
		d.Support = Unsupported
	}
}

// ObserveDeviceAttributes settles the probe and identity queries, and reports
// whether images should now be transmitted. Replies to both queries precede
// DA1; absent XTVERSION, only the environment can identify the renderer.
func (d *Detection) ObserveDeviceAttributes() bool {
	d.Close()
	if d.Support != Unknown {
		return false
	}
	paints := d.fallback
	if d.terminal != "" {
		paints = knownPlaceholderTerminal(d.terminal)
	}
	if d.probeOK && (d.force || paints) {
		d.Support = Supported
		return true
	}
	d.Support = Unsupported
	return false
}

// ObserveColorProfile rules out a terminal not driven in truecolor:
// placeholders find their image through an exact 24-bit foreground color,
// which a downsampled profile would lose or change.
func (s *Support) ObserveColorProfile(p colorprofile.Profile) {
	if p < colorprofile.TrueColor {
		*s = Unsupported
	}
}

// LikelySupported reports whether the environment indicates inline Kitty
// graphics support before the async terminal probe settles.
func LikelySupported() bool {
	disabled, force, fallback := envGraphics()
	return !disabled && (force || fallback)
}

// envGraphics vetoes multiplexers, which do not forward placements though the
// outer terminal may still answer the query. Its fallback names the terminal
// when XTVERSION is ignored: answering a=q does not imply placeholder support,
// as partial implementations can ignore U=1 and draw U+10EEEE as an unknown
// glyph.
func envGraphics() (disabled, force, fallback bool) {
	mode := os.Getenv("BITS_GRAPHICS")
	env := terminal.Detect(os.Getenv)
	if mode == "off" || env.Multiplexer != "" {
		return true, false, false
	}
	return false, mode == "on", knownPlaceholderTerminal(env.Terminal)
}

// XTVERSION uses both name(version) and name version forms. Match the name
// exactly so an unrelated terminal cannot qualify by including "kitty".
func terminalName(version string) string {
	fields := strings.Fields(strings.ToLower(version))
	if len(fields) == 0 {
		return ""
	}
	name, _, _ := strings.Cut(fields[0], "(")
	return name
}

func knownPlaceholderTerminal(version string) bool {
	switch terminalName(version) {
	case "kitty", "ghostty", "rex", "cmux":
		return true
	}
	return false
}

// Image is a virtual placement: ID names the stored pixels, scaled to a grid
// of Columns x Rows cells. IDs stay under 1<<24 so the placeholder foreground
// carries them whole, and both dimensions under 297, the diacritics' range.
type Image struct {
	ID, Columns, Rows int
}

// Transmit stores and scales a PNG, sent as is: the terminal decodes it. A
// virtual placement paints nothing until placeholder cells appear, so this
// write is invisible and its cursor position irrelevant — which is what makes
// tea.Raw safe here.
func (i Image) Transmit(png []byte) tea.Cmd {
	data := []byte(base64.StdEncoding.EncodeToString(png))
	var buf strings.Builder
	for first := true; first || len(data) > 0; first = false {
		chunk := data[:min(len(data), 4096)]
		data = data[len(chunk):]
		more := "m=0"
		if len(data) > 0 {
			more = "m=1"
		}
		// q=1 on every chunk suppresses the OK but keeps errors: a rejected
		// image would otherwise leave placeholder cells with nothing behind them.
		if !first {
			buf.WriteString(ansi.KittyGraphics(chunk, "q=1", more))
			continue
		}
		buf.WriteString(ansi.KittyGraphics(chunk, append([]string{"a=T", "f=100", "t=d"}, append(i.placement(), more)...)...))
	}
	return tea.Raw(buf.String())
}

// TransmitFile is Transmit through a temporary file, which the terminal reads
// and deletes. Use it once Detection.FileTransport holds. It falls back to
// Transmit when the file cannot be written.
//
// NOTE: an abrupt external signal (SIGINT/SIGTERM) before stdout drains, or a
// terminal that never reads a t=t path despite passing the probe, can leave
// that frame's temporary PNG in the OS temp dir.
func (i Image) TransmitFile(png []byte) tea.Cmd {
	if runtime.GOOS == "windows" {
		return i.Transmit(png)
	}
	path, err := tempFile("tty-graphics-protocol-*.png", png)
	if err != nil {
		slog.Debug("image file not written", "error", err)
		return i.Transmit(png)
	}
	return tea.Raw(ansi.KittyGraphics(
		[]byte(base64.StdEncoding.EncodeToString([]byte(path))),
		append([]string{"a=T", "f=100", "t=t"}, i.placement()...)...,
	))
}

// tempFile writes data to a new file only this user can read. Terminals delete
// t=t files only when their name says tty-graphics-protocol.
func tempFile(pattern string, data []byte) (string, error) {
	f, err := os.CreateTemp("", pattern)
	if err != nil {
		return "", err
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Close()); err != nil {
		return "", errors.Join(err, os.Remove(f.Name()))
	}
	return f.Name(), nil
}

// Place resizes the stored image's placement without sending pixels again.
func (i Image) Place() tea.Cmd {
	return tea.Raw(ansi.KittyGraphics(nil, append([]string{"a=p"}, i.placement()...)...))
}

// placement keys a single virtual placement per image, so placing again
// replaces it.
func (i Image) placement() []string {
	return []string{"U=1", "q=1", "i=" + strconv.Itoa(i.ID), "p=1", "c=" + strconv.Itoa(i.Columns), "r=" + strconv.Itoa(i.Rows)}
}

// Delete frees the images' stored pixels in a single write, so it can be
// sequenced before the program stops writing.
func Delete(images ...Image) tea.Cmd {
	if len(images) == 0 {
		return nil
	}
	var buf strings.Builder
	for _, i := range images {
		buf.WriteString(ansi.KittyGraphics(nil, "a=d", "d=I", "i="+strconv.Itoa(i.ID), "q=2"))
	}
	return tea.Raw(buf.String())
}

// Placeholder returns every row of cells.
func (i Image) Placeholder() string {
	rows := make([]string, i.Rows)
	for y := range rows {
		rows[y] = i.Row(y, 0, i.Columns, lipgloss.NewStyle())
	}
	return strings.Join(rows, "\n")
}

// Row returns cells [from, to) of row y, in base with the image ID as their
// foreground. Each cell names its own row and column, so a row can be split
// around other content and still paint the right pixels. The terminal fits
// the picture inside the cells without stretching it: base's background shows
// wherever the picture does not cover them.
func (i Image) Row(y, from, to int, base lipgloss.Style) string {
	if from >= to {
		return ""
	}
	var row strings.Builder
	for x := from; x < to; x++ {
		row.WriteRune(kitty.Placeholder)
		row.WriteRune(kitty.Diacritic(y))
		row.WriteRune(kitty.Diacritic(x))
	}
	return base.Foreground(lipgloss.Color(fmt.Sprintf("#%06X", i.ID))).Render(row.String())
}
