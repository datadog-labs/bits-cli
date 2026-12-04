package components

import (
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/datadog-labs/bits-cli/internal/tui/styles"
)

// maxKindWidth is as wide as a selector's kind column grows.
const maxKindWidth = 12

// Choice is one selector row. Label is primary; Detail and Kind, drawn at
// the row's right edge, are subordinate context, such as an entity's author
// and its type.
type Choice struct {
	Label  string
	Detail string
	Kind   string
}

// Selector owns static-list navigation and bounded two-column rendering.
type Selector struct {
	choices          []Choice
	selected         int
	styles           styles.Selector
	compactDetail    bool
	alignDetailRight bool
	fillWidth        bool
	maxLabelWidth    int
	blurred          bool
}

// SelectionWindow describes the visible slice of a selector.
type SelectionWindow struct {
	Start, End               int
	HiddenAbove, HiddenBelow int
}

// NewSelector creates a selector and copies choices so callers cannot mutate
// its rows behind the component.
func NewSelector(choices []Choice, sty styles.Selector) *Selector {
	return &Selector{choices: append([]Choice(nil), choices...), styles: sty}
}

// SetStyles replaces the selector's theme-derived styles.
func (s *Selector) SetStyles(sty styles.Selector) { s.styles = sty }

// SetCompactDetail renders detail immediately after each label instead of
// aligning it to the longest label. This is useful for autocomplete menus,
// where column padding looks like an empty selectable area.
func (s *Selector) SetCompactDetail(compact bool) { s.compactDetail = compact }

// SetAlignDetailRight anchors detail text to the right edge of the row. This
// is useful for metadata such as timestamps, where every row should share the
// same endpoint regardless of label length.
func (s *Selector) SetAlignDetailRight(align bool) { s.alignDetailRight = align }

// SetFillWidth pads each row to the requested view width using its active item
// style. Popup callers use this to prevent the underlying view from showing
// through between or after styled spans.
func (s *Selector) SetFillWidth(fill bool) { s.fillWidth = fill }

func (s *Selector) SetMaxLabelWidth(cells int) { s.maxLabelWidth = max(0, cells) }

// SetFocused shows the selection only while focused, so a list that does not
// hold the keyboard does not suggest that Enter would pick a row.
func (s *Selector) SetFocused(focused bool) { s.blurred = !focused }

// SetIndex selects index, clamped to the available rows.
func (s *Selector) SetIndex(index int) {
	if len(s.choices) == 0 {
		s.selected = 0
		return
	}
	s.selected = max(0, min(index, len(s.choices)-1))
}

// Index returns the selected row index.
func (s *Selector) Index() int { return s.selected }

// Selected returns the selected choice, when one exists.
func (s *Selector) Selected() (Choice, bool) {
	if len(s.choices) == 0 || s.selected < 0 || s.selected >= len(s.choices) {
		return Choice{}, false
	}
	return s.choices[s.selected], true
}

// UpdateKey applies selector navigation and reports whether it consumed key.
func (s *Selector) UpdateKey(key string) bool {
	if len(s.choices) == 0 {
		return false
	}
	switch key {
	case "up", "k", "ctrl+p":
		s.selected = (s.selected - 1 + len(s.choices)) % len(s.choices)
		return true
	case "down", "j", "ctrl+n":
		s.selected = (s.selected + 1) % len(s.choices)
		return true
	default:
		return false
	}
}

// View renders all choices within width. Detail truncates before labels and is
// omitted when the terminal cannot fit both columns.
func (s *Selector) View(width int) string {
	view, _ := s.ViewWindow(width, len(s.choices))
	return view
}

// ViewWindow renders at most rows choices and keeps the selection visible.
// The returned counts let a caller render its own overflow treatment.
func (s *Selector) ViewWindow(width, rows int) (string, SelectionWindow) {
	if width < 1 || len(s.choices) == 0 {
		return "", SelectionWindow{}
	}
	rows = max(1, min(rows, len(s.choices)))
	start := max(0, min(s.selected-rows+1, len(s.choices)-rows))
	end := min(len(s.choices), start+rows)
	window := SelectionWindow{Start: start, End: end, HiddenAbove: start, HiddenBelow: len(s.choices) - end}
	labelWidth := 0
	for _, choice := range s.choices {
		labelWidth = max(labelWidth, ansi.StringWidth(choice.Label))
	}
	markerWidth := max(ansi.StringWidth(s.styles.Marker), ansi.StringWidth(s.styles.SelectedMarker))
	gap := max(0, s.styles.ColumnGap)
	// Kinds share a column at the right edge; labels and details lay out in
	// body, the cells before it.
	kindWidth := 0
	for _, choice := range s.choices {
		kindWidth = max(kindWidth, ansi.StringWidth(choice.Kind))
	}
	// A long kind, such as "error tracking issue", is cut rather than
	// narrowing every row's name.
	kindWidth = min(kindWidth, maxKindWidth)
	body := width
	if kindWidth > 0 && width-gap-kindWidth >= markerWidth+8 {
		body = width - gap - kindWidth
	} else {
		kindWidth = 0
	}
	// A file's path detail matters as much as its name, so names take a
	// third of the row. A row with a kind names an entity, whose name
	// matters more: only the room reserved for detail bounds it.
	if s.maxLabelWidth > 0 && kindWidth == 0 {
		labelWidth = min(labelWidth, max(1, min(s.maxLabelWidth, width/3)))
	}
	hasDetail := false
	maxDetailWidth := 0
	for _, choice := range s.choices {
		if choice.Detail != "" {
			hasDetail = true
			maxDetailWidth = max(maxDetailWidth, ansi.StringWidth(choice.Detail))
		}
	}
	if hasDetail && body-markerWidth-gap >= 8 {
		// Reserve cells for type and metadata so one long label cannot erase
		// the detail column for every row.
		reservedDetail := min(maxDetailWidth, min(16, max(4, body/3)))
		labelWidth = min(labelWidth, max(1, body-markerWidth-gap-reservedDetail))
	}

	renderedRows := make([]string, 0, end-start)
	for i := start; i < end; i++ {
		choice := s.choices[i]
		selected := i == s.selected && !s.blurred
		marker := s.styles.Marker
		labelStyle, detailStyle := s.styles.Item, s.styles.Detail
		if selected {
			marker = s.styles.SelectedMarker
			labelStyle, detailStyle = s.styles.Selected, s.styles.SelectedDetail
		}
		marker = padRight(marker, markerWidth)

		availableAfterMarker := max(0, body-markerWidth)
		rowLabelWidth := min(labelWidth, availableAfterMarker)
		label := ansi.Truncate(choice.Label, rowLabelWidth, "…")
		if !s.compactDetail {
			label = padRight(label, rowLabelWidth)
		} else {
			rowLabelWidth = ansi.StringWidth(label)
		}
		prefix := labelStyle.Render(marker + label)

		detailWidth := body - markerWidth - rowLabelWidth - gap
		if choice.Detail != "" && detailWidth > 1 {
			detail := ansi.Truncate(choice.Detail, detailWidth, "…")
			detailGap := gap
			if s.alignDetailRight {
				detailGap = max(gap, body-ansi.StringWidth(prefix)-ansi.StringWidth(detail))
			}
			prefix += labelStyle.Render(strings.Repeat(" ", detailGap)) + detailStyle.Render(detail)
		}
		if kindWidth > 0 {
			pad := max(0, body-ansi.StringWidth(prefix)) + gap
			prefix += labelStyle.Render(strings.Repeat(" ", pad)) + detailStyle.Render(padRight(ansi.Truncate(choice.Kind, kindWidth, "…"), kindWidth))
		}
		if s.fillWidth {
			prefix += labelStyle.Render(strings.Repeat(" ", max(0, width-ansi.StringWidth(prefix))))
		}
		renderedRows = append(renderedRows, ansi.Truncate(prefix, width, "…"))
	}
	return strings.Join(renderedRows, "\n"), window
}

func padRight(value string, width int) string {
	return value + strings.Repeat(" ", max(0, width-lipgloss.Width(value)))
}
