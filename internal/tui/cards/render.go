package cards

import (
	"cmp"
	"fmt"
	"image"
	"math"
	"slices"
	"strconv"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tui/components"
	"github.com/datadog-labs/bits-cli/internal/tui/escape"
	"github.com/datadog-labs/bits-cli/internal/tui/styles"
	"github.com/datadog-labs/bits-cli/internal/tui/textwrap"
)

// tones is indexed by Tone. A status in a state shows a dot, so it reads
// without color.
var tones = [...]struct {
	style func(styles.Card) lipgloss.Style
	dot   string
}{
	Plain:   {style: func(s styles.Card) lipgloss.Style { return s.Plain }},
	Muted:   {style: func(s styles.Card) lipgloss.Style { return s.Muted }},
	Running: {style: func(s styles.Card) lipgloss.Style { return s.Running }, dot: "● "},
	OK:      {style: func(s styles.Card) lipgloss.Style { return s.OK }, dot: "● "},
	Warn:    {style: func(s styles.Card) lipgloss.Style { return s.Warn }, dot: "● "},
	Alert:   {style: func(s styles.Card) lipgloss.Style { return s.Alert }, dot: "● "},
}

// Title draws the card's identity once, then its status, in width cells:
// "service:checkout-api  ● critical", "Payments team:payments". When that
// does not fit, it drops the tag after a name, then cuts the identity: the
// status is what a narrow title is read for.
func Title(c Card, width int, sty styles.Card) string {
	var status string
	if st := c.Status; st != nil {
		t := tones[st.Tone]
		status = t.style(sty).Render(t.dot + escape.SingleLine(st.Text))
	}
	identity := renderTag(c.Ref, sty)
	cut := textwrap.CutRight
	if c.Name != "" {
		name := sty.Plain.Bold(true).Render(escape.SingleLine(c.Name))
		identity = name + " " + sty.Muted.Render(tagText(c.Ref))
		// The name says who it is; the tag after it goes first.
		cut = func(_ string, width int) string { return textwrap.CutRight(name, width) }
	}
	return textwrap.Fit(width, identity, "  ", status, cut)
}

// Options sizes a card's body and says what the host draws in it.
type Options struct {
	Width, Height int
	// The selected monitor stays in view while the composer has focus.
	Selected Control
	Focused  bool
	// Buttons are the host's action labels: the last row, never dropped nor
	// cut, so the host gives the body at least their width.
	Buttons []string
	// Monitors is the expanded alert count; nil keeps it collapsed.
	Monitors *MonitorList
}

// MonitorList holds the search result or the notice shown while loading,
// after an error, or when all monitors have recovered.
type MonitorList struct {
	assistant.MonitorMatches
	Notice string
}

// blocks group the roles a blank row separates, in reading order.
var blocks = [...][]Role{{Signals, Metrics}, {Context, About}, {Links}, {Investigations}, {Prompts}, {Buttons}}

type fitStep struct {
	role Role
	keep int
	air  bool
}

// fitSteps say what a card gives up, in order, when it is taller than its
// room: each keeps at most that many rows of its role, or drops the blank
// rows between blocks. The blank rows go only once the card has given up
// its extras, so a card that fits reads in blocks. Signals then shrink down
// to one, and buttons stay.
var fitSteps = []fitStep{
	{role: Links},
	{role: About},
	{role: Prompts, keep: 1},
	{air: true},
	{role: Context, keep: 1},
	{role: Metrics, keep: 1},
	{role: Context},
	{role: Metrics},
	{role: Investigations},
	{role: Prompts},
}

// proseFitSteps is the fit order for cards whose main content is taller prose
// (c.aboutRows > 0), such as an investigation's conclusion: it trims prose
// down to aboutRows, then reclaims blank rows, extra prompts, and metadata
// before dropping the conclusion headline.
var proseFitSteps = []fitStep{
	{role: Links},
	{role: About, keep: aboutRows},
	{air: true},
	{role: Prompts, keep: 1},
	{role: About, keep: 1},
	{role: Context, keep: 1},
	{role: Metrics, keep: 1},
	{role: Context},
	{role: Metrics},
	{role: Investigations},
	{role: Signals, keep: 1},
	{role: Prompts},
	{role: About},
	{role: Signals},
}

// linkRows is as many rows of links as a card shows: the web page lists
// them all.
const linkRows = 1

// Render draws the body of c in o.Width cells and at most o.Height rows when
// it can, and reports where its controls landed, relative to the body. It
// follows fitSteps; a card
// that still does not fit is returned at its minimum, taller than o.Height,
// for the host to fall back from.
func Render(c Card, o Options, sty styles.Card) (string, []components.PlacedButton[Control]) {
	d := drawer{sty: sty, width: max(1, o.Width)}
	if o.Focused {
		d.selected = &o.Selected
	}
	rows := [roles][]line{
		Signals:        d.signals(c.Signals, o),
		Metrics:        d.metrics(c, false),
		Context:        d.context(c.Context),
		About:          d.about(c.AboutTitle, c.About, max(c.aboutRows, aboutRows)),
		Links:          d.links(c.Links),
		Investigations: d.investigation(c.Investigation, o),
		Prompts:        d.prompts(c.Prompts),
		Buttons:        d.buttons(o.Buttons),
	}
	aboutGap := c.AboutTitle != ""
	var keep [roles]int
	for role := range rows {
		keep[role] = len(rows[role])
	}
	if c.metricWindow != "" && keep[Metrics] == 1 {
		// Only spend rows on meters if the card can still show its other details.
		compact := rows[Metrics]
		rows[Metrics] = d.metrics(c, true)
		keep[Metrics] = len(rows[Metrics])
		if len(stack(rows, keep, true, aboutGap)) > o.Height {
			rows[Metrics], keep[Metrics] = compact, len(compact)
		}
	}
	air := true
	alert := slices.IndexFunc(c.Signals, func(s Span) bool { return s.AlertingMonitors })
	var list []line
	if alert >= 0 && o.Monitors != nil {
		list = d.monitorRows(o.Monitors)
	}
	fits := func() bool { return len(stack(rows, keep, air, aboutGap))+len(list) <= o.Height }
	steps := fitSteps
	if c.aboutRows > 0 {
		steps = proseFitSteps
	}
	for _, step := range steps {
		if fits() {
			break
		}
		if step.air {
			air = false
			// Reclaiming blank separators can free rows for prose that the
			// preceding step trimmed down to aboutRows.
			if c.aboutRows > 0 && keep[About] > 0 && keep[About] < len(rows[About]) {
				if slack := o.Height - len(stack(rows, keep, air, aboutGap)) - len(list); slack > 0 {
					keep[About] = min(len(rows[About]), keep[About]+slack)
				}
			}
			continue
		}
		if cur := keep[step.role]; cur > step.keep {
			if step.keep > 0 {
				// Trim by just the overflow when lowering a non-zero cap so
				// available dock rows stay filled instead of overshooting.
				overflow := len(stack(rows, keep, air, aboutGap)) + len(list) - o.Height
				keep[step.role] = max(step.keep, cur-overflow)
			} else {
				keep[step.role] = 0
			}
		}
	}
	if keep[About] > 0 && keep[About] < len(rows[About]) {
		rows[About] = d.about(c.AboutTitle, c.About, keep[About])
		keep[About] = len(rows[About])
	}
	for !fits() && keep[Signals] > 1 {
		keep[Signals]--
		if len(list) > 0 && keep[Signals] == alert {
			// The open count stays beside its rows as other signals fall away.
			alert--
			rows[Signals][alert] = rows[Signals][alert+1]
		}
	}
	if len(list) > 0 {
		// If even one entry cannot fit, let the host try the unframed card.
		room := max(1, o.Height-len(stack(rows, keep, air, aboutGap)))
		visible := min(len(list), room)
		start := 0
		if o.Selected.Role == Monitors {
			start = max(0, min(o.Selected.Index-visible+1, len(list)-visible))
		}
		rows[Signals] = slices.Insert(rows[Signals][:keep[Signals]], alert+1, list[start:start+visible]...)
		keep[Signals] += visible
	}
	lines := stack(rows, keep, air, aboutGap)
	text := make([]string, len(lines))
	var placed []components.PlacedButton[Control]
	for y, l := range lines {
		text[y] = l.text
		for _, h := range l.hits {
			placed = append(placed, components.PlacedButton[Control]{Key: h.ctl, At: image.Rect(h.from, y, h.to, y+1)})
		}
	}
	return strings.Join(text, "\n"), placed
}

// stack lays the kept rows of each role out in blocks, with a blank row
// between blocks when air is set.
func stack(rows [roles][]line, keep [roles]int, air, aboutGap bool) []line {
	var out []line
	for _, block := range blocks {
		var lines []line
		for _, role := range block {
			if role == About && aboutGap && air && len(lines) > 0 && keep[About] > 0 {
				lines = append(lines, line{})
			}
			lines = append(lines, rows[role][:keep[role]]...)
		}
		if len(lines) > 0 && len(out) > 0 && air {
			out = append(out, line{})
		}
		out = append(out, lines...)
	}
	return out
}

// line is one row of the body and the controls on it.
type line struct {
	text string
	hits []hit
}

// hit is the cells [from, to) a control covers on its row.
type hit struct {
	ctl      Control
	from, to int
}

// fit cuts l to width, and its controls with it.
func (l line) fit(width int) line {
	if ansi.StringWidth(l.text) <= width {
		return l
	}
	out := line{text: ansi.Truncate(l.text, width, "…")}
	for _, h := range l.hits {
		if h.from < width {
			h.to = min(h.to, width)
			out.hits = append(out.hits, h)
		}
	}
	return out
}

// drawer draws the roles of a card. Every server string is escaped here, so
// builders never have to.
type drawer struct {
	sty      styles.Card
	width    int
	selected *Control
}

func (d drawer) isSelected(ctl Control) bool { return d.selected != nil && *d.selected == ctl }

// pressable draws text in style, or as selected.
func (d drawer) pressable(ctl Control, text string, style lipgloss.Style) string {
	if d.isSelected(ctl) {
		return d.sty.Selected.Render(text)
	}
	return style.Render(text)
}

// tagText is the entity's tag, or its kind alone when its key is unknown
// (such as a team search named by its UUID) or opaque (such as an investigation
// UUID).
func tagText(r Ref) string {
	if r.Key == "" || kinds[r.Kind].uuid {
		return r.Kind.Key()
	}
	return r.Kind.Key() + ":" + escape.SingleLine(r.Key)
}

// renderTag styles r's tag, or its kind alone when its key is empty or opaque.
func renderTag(r Ref, sty styles.Card) string {
	if r.Key == "" || kinds[r.Kind].uuid {
		return sty.Key.Render(tagText(r))
	}
	return sty.Key.Render(r.Kind.Key()+":") + sty.Value.Render(escape.SingleLine(r.Key))
}

// span draws s: its text, then its entity's tag.
func (d drawer) span(s Span) string {
	style := tones[s.Tone].style(d.sty)
	text := style.Render(escape.SingleLine(s.Text))
	if s.Ref == (Ref{}) {
		return text
	}
	tag := renderTag(s.Ref, d.sty)
	if s.Text == "" {
		return tag
	}
	return text + " " + tag
}

func spanText(s Span) string {
	switch {
	case s.Ref == (Ref{}):
		return escape.SingleLine(s.Text)
	case s.Text == "":
		return tagText(s.Ref)
	}
	return escape.SingleLine(s.Text) + " " + tagText(s.Ref)
}

func (d drawer) signals(signals []Span, o Options) []line {
	lines := make([]line, len(signals))
	for i, s := range signals {
		bang := tones[s.Tone].style(d.sty).Render("! ")
		l := line{text: bang + d.span(s)}
		if s.AlertingMonitors && (len(o.Buttons) > 0 || o.Monitors != nil) {
			ctl := Control{Signals, i}
			label := "! " + escape.SingleLine(s.Text) + " ▸"
			if v := o.Monitors; v != nil {
				label = "Alerting monitors ▾"
				if n := len(v.Monitors); n > 0 {
					label += "  ↑↓"
					if n < v.Total {
						label += fmt.Sprintf("  showing %d of %d", n, v.Total)
					}
				}
			}
			l.text = d.pressable(ctl, label, tones[s.Tone].style(d.sty))
			l.hits = []hit{{ctl: ctl, to: ansi.StringWidth(l.text)}}
		}
		lines[i] = l.fit(d.width)
	}
	return lines
}

func (d drawer) monitorRows(list *MonitorList) []line {
	if list.Notice != "" {
		return []line{{text: d.sty.Muted.Render(textwrap.CutRight("  "+list.Notice, d.width))}}
	}
	rows := make([]line, len(list.Monitors))
	for i, monitor := range list.Monitors {
		ctl := Control{Monitors, i}
		label := cmp.Or(escape.SingleLine(monitor.Name), "monitor:"+strconv.FormatInt(monitor.ID, 10)) + " ›"
		text := "  " + d.pressable(ctl, label, d.sty.Control)
		rows[i] = line{text: text, hits: []hit{{ctl: ctl, from: 2, to: ansi.StringWidth(text)}}}.fit(d.width)
	}
	return rows
}

var readings = [...]struct {
	label   string
	percent bool
	style   func(styles.Card) lipgloss.Style
}{
	cpuUsage:    {"CPU", true, func(s styles.Card) lipgloss.Style { return s.CPU }},
	ioWait:      {"I/O wait", true, func(s styles.Card) lipgloss.Style { return s.IOWait }},
	loadAverage: {"Load", false, func(s styles.Card) lipgloss.Style { return s.Load }},
}

func (d drawer) metrics(c Card, meters bool) []line {
	items := make([]item, 0, len(c.Metrics))
	for i, m := range c.Metrics {
		if m.reading == nil {
			items = append(items, item{text: d.sty.Plain.Bold(true).Render(escape.SingleLine(m.Value)) + " " + d.sty.Muted.Render(escape.SingleLine(m.Unit))})
			continue
		}
		r := *m.reading
		spec := readings[r.kind]
		style := spec.style(d.sty)
		value := strconv.FormatFloat(r.value, 'f', 2, 64)
		if spec.percent {
			value = formatPercent(r.value)
		}
		text := style.Render(spec.label) + " " + d.sty.Plain.Bold(true).Render(value)
		if i == 0 && c.metricWindow != "" {
			// A short card can keep just the first row. Keep a value on that row.
			window := c.metricWindow + "  "
			if ansi.StringWidth(window)+ansi.StringWidth(text) <= d.width {
				text = d.sty.Muted.Render(window) + text
			}
		}
		const cells = 10
		if meters && spec.percent && ansi.StringWidth(text)+cells+3 <= d.width {
			filled := int(math.Round(cells * min(100, max(0, r.value)) / 100))
			text += " " + d.sty.Muted.Render("[") + style.Render(strings.Repeat("#", filled)) +
				d.sty.Muted.Render(strings.Repeat(".", cells-filled)+"]")
		}
		items = append(items, item{text: text})
	}
	return d.flow(items, "   ")
}

// context draws the context as a flow; an entity in it opens its card.
func (d drawer) context(context []Span) []line {
	items := make([]item, len(context))
	for i, s := range context {
		if s.Ref == (Ref{}) {
			items[i] = item{text: d.span(s)}
			continue
		}
		ctl := Control{Context, i}
		text := d.span(s) + d.sty.Muted.Render(" ›")
		if d.isSelected(ctl) {
			text = d.sty.Selected.Render(spanText(s) + " ›")
		}
		items[i] = item{text: text, ctl: &ctl}
	}
	return d.flow(items, " · ")
}

// aboutRows is as much prose as a card shows by default.
const aboutRows = 2

func (d drawer) wrapCapped(text string, style lipgloss.Style, limit int) ([]string, bool) {
	if limit <= 0 {
		return nil, text != ""
	}
	wrapped := textwrap.WrapProse(d.width, escape.SingleLine(text), style)
	if len(wrapped) <= limit {
		return wrapped, false
	}
	wrapped = wrapped[:limit]
	wrapped[limit-1] = ansi.Truncate(wrapped[limit-1], d.width-1, "") + style.Render("…")
	return wrapped, true
}

func (d drawer) about(title, about string, maxRows int) []line {
	if title == "" && about == "" {
		return nil
	}
	var rows []string
	var titleTruncated bool
	if title != "" {
		rows, titleTruncated = d.wrapCapped(title, d.sty.Plain.Bold(true), min(aboutRows, maxRows))
	}
	if about != "" && about != title {
		if rem := maxRows - len(rows); rem > 0 {
			body, _ := d.wrapCapped(about, d.sty.Plain, rem)
			rows = append(rows, body...)
		} else if !titleTruncated && len(rows) > 0 {
			last := len(rows) - 1
			rows[last] = ansi.Truncate(rows[last], d.width-1, "") + d.sty.Plain.Bold(true).Render("…")
		}
	}
	lines := make([]line, len(rows))
	for i, r := range rows {
		lines[i] = line{text: r}
	}
	return lines
}

// investigation draws the linked Bits AI investigation on its own row,
// pressable on docked cards and plain status text in read-only previews.
func (d drawer) investigation(inv *LinkedInvestigation, o Options) []line {
	if inv == nil {
		return nil
	}
	ctl := Control{Investigations, 0}
	interactive := len(o.Buttons) > 0
	type segment struct {
		text  string
		style lipgloss.Style
	}
	labelStyle := d.sty.Plain
	if interactive {
		labelStyle = d.sty.Control
	}
	segs := []segment{{"Bits investigation", labelStyle}}
	if inv.Status != "" {
		segs = append(segs, segment{tones[inv.Tone].dot + escape.SingleLine(inv.Status), tones[inv.Tone].style(d.sty)})
	}
	if inv.Count > 1 {
		segs = append(segs, segment{fmt.Sprintf("(+%d)", inv.Count-1), d.sty.Muted})
	}
	selected := interactive && d.isSelected(ctl)
	rendered := make([]string, len(segs))
	for i, s := range segs {
		if selected {
			rendered[i] = s.text
		} else {
			rendered[i] = s.style.Render(s.text)
		}
	}
	text := strings.Join(rendered, "  ")
	switch {
	case selected:
		text = d.sty.Selected.Render(text + " ›")
	case interactive:
		text += d.sty.Muted.Render(" ›")
	}
	l := line{text: text}
	if interactive {
		l.hits = []hit{{ctl: ctl, from: 0, to: ansi.StringWidth(text)}}
	}
	return []line{l.fit(d.width)}
}

// links draws links as a flow. Only https links press: others name what the
// catalog holds but are no page to open.
func (d drawer) links(links []assistant.Link) []line {
	items := make([]item, len(links))
	for i, l := range links {
		name := escape.SingleLine(cmp.Or(l.Name, l.URL)) + " ↗"
		if !strings.HasPrefix(l.URL, "https://") {
			items[i] = item{text: d.sty.Muted.Render(name)}
			continue
		}
		ctl := Control{Links, i}
		items[i] = item{text: d.pressable(ctl, name, d.sty.Control), ctl: &ctl}
	}
	lines := d.flow(items, " · ")
	return lines[:min(len(lines), linkRows)]
}

func (d drawer) prompts(prompts []Prompt) []line {
	lines := make([]line, len(prompts))
	for i, p := range prompts {
		ctl := Control{Prompts, i}
		text := d.pressable(ctl, "› "+escape.SingleLine(cmp.Or(p.Label, p.Text)), d.sty.Control)
		lines[i] = line{text: text, hits: []hit{{ctl: ctl, from: 0, to: ansi.StringWidth(text)}}}.fit(d.width)
	}
	return lines
}

// ButtonsWidth is the width of the button row Render draws for labels: the
// least body width a host gives a card.
func ButtonsWidth(labels []string, sty styles.Card) int {
	row := drawer{sty: sty}.buttons(labels)
	if len(row) == 0 {
		return 0
	}
	return ansi.StringWidth(row[0].text)
}

func (d drawer) buttons(labels []string) []line {
	if len(labels) == 0 {
		return nil
	}
	styled := make([]string, len(labels))
	for i, label := range labels {
		style := d.sty.Button
		if d.isSelected(Control{Buttons, i}) {
			style = d.sty.ButtonSelected
		}
		styled[i] = style.Render(label)
	}
	row, rects := components.JoinButtons(styled)
	l := line{text: row}
	for i, r := range rects {
		l.hits = append(l.hits, hit{ctl: Control{Buttons, i}, from: r.Min.X, to: r.Max.X})
	}
	return []line{l}
}

// item is a part of a flow, pressable when ctl is set.
type item struct {
	text string
	ctl  *Control
}

// flow lays items out in rows of d.width, sep apart, starting a row when the
// next item does not fit; an item wider than a row is cut.
func (d drawer) flow(items []item, sep string) []line {
	sepWidth := ansi.StringWidth(sep)
	var lines []line
	var cur line
	x := 0
	for _, it := range items {
		w := ansi.StringWidth(it.text)
		if x > 0 && x+sepWidth+w > d.width {
			lines = append(lines, cur)
			cur, x = line{}, 0
		}
		if x > 0 {
			cur.text += d.sty.Muted.Render(sep)
			x += sepWidth
		}
		if it.ctl != nil {
			cur.hits = append(cur.hits, hit{ctl: *it.ctl, from: x, to: x + w})
		}
		cur.text += it.text
		x += w
	}
	if x > 0 {
		lines = append(lines, cur)
	}
	for i := range lines {
		lines[i] = lines[i].fit(d.width)
	}
	return lines
}
