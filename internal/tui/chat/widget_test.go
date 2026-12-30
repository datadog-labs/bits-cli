package chat

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/kitty"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tui/graphics"
)

// The image aligns with markdown's left indent, with each placeholder cell
// addressing its own column. A painted image without a title or action omits
// the header row, and its margins carry no surface around the picture.
func TestWidgetImageLayout(t *testing.T) {
	sty := DefaultStyles(true)
	band := 80
	img := graphics.Image{ID: 0xB10001, Columns: 40, Rows: 9}
	left := widgetLeft(band, img.Columns)
	if left != len(widgetTitlePad) {
		t.Fatalf("image starts at column %d, want the markdown indent", left)
	}
	lines := strings.Split(ansi.Strip(renderWidgetView(WidgetView{Title: "CPU", Image: img}, renderContext{width: band, sty: sty})), "\n")
	if len(lines) != 1+img.Rows {
		t.Fatalf("titled image rendered %d lines, want %d", len(lines), 1+img.Rows)
	}
	// The title row shares the image box's left indent and width.
	if !strings.HasPrefix(lines[0], strings.Repeat(" ", left)+widgetTitlePad+"CPU") || ansi.StringWidth(lines[0]) != left+img.Columns {
		t.Fatalf("title row %q (width %d) does not align with image box %d+%d", lines[0], ansi.StringWidth(lines[0]), left, img.Columns)
	}
	// Walk columns of the first row: each placeholder cell names column x-left.
	cells, x, first, last := []rune(lines[1]), 0, -1, -1
	for i := 0; i < len(cells); x++ {
		if cells[i] != kitty.Placeholder {
			i++
			continue
		}
		if cells[i+2] != kitty.Diacritic(x-left) {
			t.Fatalf("band column %d does not address image column %d", x, x-left)
		}
		if first < 0 {
			first = x
		}
		last = x
		i += 3
	}
	if first != left || last != left+img.Columns-1 {
		t.Fatalf("image spans %d..%d, want aligned at %d..%d", first, last, left, left+img.Columns-1)
	}

	// A painted widget with its own chrome omits Bits's header, and the
	// transcript, not the card's surface, surrounds the picture.
	chromeless := renderWidgetView(WidgetView{Image: img}, renderContext{width: band, sty: sty})
	if lines := strings.Split(ansi.Strip(chromeless), "\n"); len(lines) != img.Rows {
		t.Fatalf("chromeless widget rendered %d lines, want the image's %d", len(lines), img.Rows)
	}
	if surface := sty.WidgetBox.Render(" "); strings.Contains(chromeless, surface) {
		t.Fatalf("a painted image keeps the card's surface around it: %q", chromeless)
	}

	// An untitled loading view renders only a single spinner line, no placeholder box.
	loading := strings.Split(ansi.Strip(renderWidgetView(WidgetView{Loading: "Rendering"}, renderContext{width: band, sty: sty})), "\n")
	if len(loading) != 1 || !strings.Contains(loading[0], "Rendering") || strings.Contains(loading[0], "Datadog view") {
		t.Fatalf("untitled loading view = %q, want one spinner line", loading)
	}

	// A long title gives way before the action does.
	title := strings.Split(ansi.Strip(renderWidgetView(WidgetView{Title: strings.Repeat("CPU ", 30), Action: WidgetConversation}, renderContext{width: 40, sty: sty})), "\n")[0]
	if !strings.HasSuffix(strings.TrimRight(title, " "), "… · Open conversation ↗") || ansi.StringWidth(title) > 40 {
		t.Fatalf("title %q lost its action or overflowed", title)
	}
}

// Until the widgets component gives an app a view, as after a logout, the
// transcript still names it.
func TestAppWithoutViewShowsItsTitle(t *testing.T) {
	result := json.RawMessage(`{"structuredContent":{"widget_definition":{"type":"timeseries","title":"CPU"}}}`)
	for name, tc := range map[string]struct {
		app  assistant.AppPayload
		want string
	}{
		"titled": {assistant.AppPayload{Result: result}, "[view: CPU]"},
		"saved":  {assistant.AppPayload{Restorable: true}, "[view]"},
	} {
		t.Run(name, func(t *testing.T) {
			list := NewList()
			list.SetStyles(DefaultStyles(true))
			list.SetWidth(60)
			list.SetHeight(10)
			list.SetItems([]agent.Block{{ID: agent.BlockID{Key: "w"}, Kind: assistant.KindApp, Complete: true, App: &tc.app}})
			if doc := ansi.Strip(list.Document()); !strings.Contains(doc, tc.want) {
				t.Fatalf("document:\n%s", doc)
			}
		})
	}
}

// Status lines under the card line up with its title.
func TestWidgetStatusLinesAlignWithTitle(t *testing.T) {
	for name, view := range map[string]WidgetView{
		"note":    {Title: "CPU", Note: "Invalid query"},
		"loading": {Title: "CPU", Loading: "Opening"},
	} {
		t.Run(name, func(t *testing.T) {
			lines := strings.Split(ansi.Strip(renderWidgetView(view, renderContext{width: 60, sty: DefaultStyles(true)})), "\n")
			if last := lines[len(lines)-1]; !strings.HasPrefix(last, widgetTitlePad) || last[len(widgetTitlePad)] == ' ' {
				t.Fatalf("status line %q is not aligned with the title", last)
			}
		})
	}
}
