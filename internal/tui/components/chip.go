package components

import (
	"strconv"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/datadog-labs/bits-cli/internal/tui/escape"
	"github.com/datadog-labs/bits-cli/internal/tui/styles"
)

// chipMaxLabelWidth keeps one long title from crowding out the other chips.
const chipMaxLabelWidth = 32

// Chip is the display identity of one prompt attachment, shared by the
// composer (removable) and the transcript (read-only). Its text is untrusted:
// it comes from the backend or from file names.
type Chip struct {
	Text      Choice
	Removable bool
}

// EntityChoice is how an entity reads wherever it is listed: its name, then
// detail that tells it from others, then its type, such as
// "API overview · Ada · dashboard". An entity without a name reads by id; an
// image's id is its data URL, so an unnamed image reads by its type alone.
// All of it is escaped: it comes from the backend.
func EntityChoice(entityType, id, label, detail string) Choice {
	if label == "" && entityType != "image_url" {
		label = id
	}
	return Choice{
		Label:  escape.SingleLine(label),
		Detail: escape.SingleLine(detail),
		Kind:   entityTypeWord(escape.SingleLine(entityType)),
	}
}

// entityTypeWord names an entity type such as "error_tracking_issue" in
// lowercase words, as answers name kinds: "error tracking issue".
func entityTypeWord(entityType string) string {
	if entityType == "image_url" {
		return "image"
	}
	if word := strings.Join(strings.Fields(strings.ReplaceAll(entityType, "_", " ")), " "); word != "" {
		return word
	}
	return "entity"
}

// PlacedChip is a rendered chip and its cells in a block of chip rows. It is
// what is drawn and what clicks are mapped to. Index is the chip's index in
// the laid-out slice; the "+N more" token has Index len(chips).
type PlacedChip struct {
	Index int
	Row   int
	X     int
	Width int
	View  string
}

// LayoutChips wraps chips into rows of width cells, one cell apart. With
// maxRows > 0, chips that do not fit collapse into a trailing "+N more"
// token. The chip (or token) at index active is highlighted; -1 highlights
// none.
func LayoutChips(sty styles.Chip, chips []Chip, width, maxRows, active int) []PlacedChip {
	width = max(1, width)
	placed := make([]PlacedChip, 0, len(chips)+1)
	row, x := 0, 0
	for i, chip := range chips {
		view := renderChip(sty, chip, width, i == active)
		w := lipgloss.Width(view)
		if x > 0 && x+1+w > width {
			row, x = row+1, 0
		} else if x > 0 {
			x++
		}
		placed = append(placed, PlacedChip{
			Index: i,
			Row:   row,
			X:     x,
			Width: w,
			View:  view,
		})
		x += w
	}
	if maxRows <= 0 || row < maxRows {
		return placed
	}

	kept := placed[:0]
	for _, p := range placed {
		if p.Row < maxRows {
			kept = append(kept, p)
		}
	}
	for {
		more := chipToken(sty, "+"+strconv.Itoa(len(chips)-len(kept))+" more", width, len(chips) == active)
		x := 0
		if n := len(kept); n > 0 && kept[n-1].Row == maxRows-1 {
			x = kept[n-1].X + kept[n-1].Width + 1
		}
		moreWidth := lipgloss.Width(more)
		if x+moreWidth <= width || x == 0 {
			return append(kept, PlacedChip{
				Index: len(chips),
				Row:   maxRows - 1,
				X:     x,
				Width: moreWidth,
				View:  more,
			})
		}
		kept = kept[:len(kept)-1]
	}
}

// LayoutExpandedChips lays out chips on at most maxRows rows, ending with a
// "less" token. Chips that do not fit are counted by a "+N" token (Index -1).
func LayoutExpandedChips(sty styles.Chip, chips []Chip, width, maxRows, active int) []PlacedChip {
	width = max(1, width)
	placed := LayoutChips(sty, chips, width, 0, active)
	if len(placed) == 0 || placed[len(placed)-1].Row == 0 {
		return placed
	}
	less := chipToken(sty, "less", width, len(chips) == active)
	if last := placed[len(placed)-1]; last.Row < maxRows {
		row, x := last.Row, last.X+last.Width+1
		if x+lipgloss.Width(less) > width {
			row, x = row+1, 0
		}
		if row < maxRows {
			return append(placed, placedToken(len(chips), row, x, less))
		}
	}

	kept := placed[:0]
	for _, p := range placed {
		if p.Row < maxRows {
			kept = append(kept, p)
		}
	}
	for {
		count := chipToken(sty, "+"+strconv.Itoa(len(chips)-len(kept)), width, false)
		x := 0
		if n := len(kept); n > 0 && kept[n-1].Row == maxRows-1 {
			x = kept[n-1].X + kept[n-1].Width + 1
		}
		lessX := x + lipgloss.Width(count) + 1
		if lessX+lipgloss.Width(less) <= width || len(kept) == 0 {
			return append(kept, placedToken(-1, maxRows-1, x, count), placedToken(len(chips), maxRows-1, lessX, less))
		}
		kept = kept[:len(kept)-1]
	}
}

func placedToken(index, row, x int, view string) PlacedChip {
	return PlacedChip{
		Index: index,
		Row:   row,
		X:     x,
		Width: lipgloss.Width(view),
		View:  view,
	}
}

// ChipRows joins placed chips into one line per row, painting the gaps with
// the surrounding surface. Lines are not padded past their last chip.
func ChipRows(sty styles.Chip, placed []PlacedChip) []string {
	if len(placed) == 0 {
		return nil
	}
	rows := make([]strings.Builder, placed[len(placed)-1].Row+1)
	ends := make([]int, len(rows))
	for _, p := range placed {
		if gap := p.X - ends[p.Row]; gap > 0 {
			rows[p.Row].WriteString(sty.Gap.Render(strings.Repeat(" ", gap)))
		}
		rows[p.Row].WriteString(p.View)
		ends[p.Row] = p.X + p.Width
	}
	lines := make([]string, len(rows))
	for i := range rows {
		lines[i] = rows[i].String()
	}
	return lines
}

// ChipAt returns the index of the placed chip covering cell (x, row). Read-only
// tokens are never hit.
func ChipAt(placed []PlacedChip, x, row int) (int, bool) {
	for _, p := range placed {
		if p.Index >= 0 && p.Row == row && x >= p.X && x < p.X+p.Width {
			return p.Index, true
		}
	}
	return 0, false
}

// renderChip draws the chip's name, its muted type, and "×", never wider
// than maxWidth. The name is cut first: the type says what the item is.
func renderChip(sty styles.Chip, chip Chip, maxWidth int, active bool) string {
	text := chip.Text
	labelStyle, removeStyle := sty.Label, sty.Remove
	if active {
		labelStyle, removeStyle = sty.Active, sty.Active
	}
	remove := ""
	if chip.Removable {
		remove = " ×"
	}
	kind := text.Kind
	if kind != "" && text.Label != "" {
		kind = " " + kind
	}
	used := sty.Frame.GetHorizontalFrameSize() + ansi.StringWidth(kind+remove)
	budget := max(1, min(chipMaxLabelWidth, maxWidth-used))
	label := ansi.Truncate(text.Label, budget, "…")
	view := labelStyle.Render(label) + sty.Type.Render(kind) + removeStyle.Render(remove)
	return fitChip(sty.Frame.Render(view), maxWidth)
}

func chipToken(sty styles.Chip, text string, maxWidth int, active bool) string {
	style := sty.Type
	if active {
		style = sty.Active
	}
	return fitChip(sty.Frame.Render(style.Render(text)), maxWidth)
}

func fitChip(view string, maxWidth int) string {
	if lipgloss.Width(view) <= maxWidth {
		return view
	}
	return ansi.Truncate(view, maxWidth, "…")
}
