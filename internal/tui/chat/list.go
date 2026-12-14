package chat

import (
	"cmp"
	"encoding/binary"
	"hash/fnv"
	"slices"
	"strconv"
	"strings"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/browser"
	"github.com/datadog-labs/bits-cli/internal/tui/cards"
	"github.com/datadog-labs/bits-cli/internal/tui/components"
	"github.com/datadog-labs/bits-cli/internal/tui/escape"
	"github.com/datadog-labs/bits-cli/internal/tui/textwrap"
)

// List is a lazily-rendered, vertically-stacked view of transcript items with an
// owned scroll position. Only items in the visible window are rendered per
// frame.
type List struct {
	width, height int

	// offsetIdx is the first (partially) visible item; offsetLine is how many of
	// its lines (plus the gap after it) are scrolled above the top (>= 0).
	offsetIdx  int
	offsetLine int

	// gap is the number of blank rows between adjacent items.
	gap int

	// follow keeps the view pinned to the tail. Tracked explicitly rather than
	// derived from AtBottom(): the transcript mutates items in place before the
	// list re-syncs, so AtBottom() would already see the grown content.
	follow bool

	items []agent.Block
	// classified are the items' calls' presentations. The transcript
	// replaces a call's ToolBlock rather than change it, so each is decoded
	// once, not on every streamed event and relayout.
	classified map[*agent.ToolBlock]toolPresentation
	notices    []NoticeItem
	// status is the live row drawn after everything else, if any.
	status *NoticeItem
	view   []presentationItem
	sty    Styles

	// header is pre-rendered content occupying the document's first rows. It
	// becomes a synthetic presentation item so the scroll, document-coordinate
	// and selection paths need no knowledge of it.
	header string

	// frame is the animation step handed to in-flight status indicators. Animated
	// cache entries include it in their identity, while settled entries ignore it.
	frame int

	// running is whether a run is active. Without one, a block left running by
	// an ended or restored turn is stale, not progressing.
	running bool

	// widgets overrides how widget blocks render; see WidgetView.
	widgets map[agent.BlockID]WidgetView

	cache    map[agent.BlockID]*listLineEntry
	renderer blockRenderer
	// links is how root-relative links resolve; pinned keeps, for the blocks
	// already listed when the workspace changed and for their fork copies,
	// the links they had, so a reply's file links still open the files the
	// agent worked on.
	links   browser.Links
	pinned  map[agent.BlockID]browser.Links
	linkBuf uv.ScreenBuffer

	// gutterWidth is the accordion control's width, fixed per style set; 0
	// (before the first SetStyles) disables the gutter.
	gutterWidth int

	// expandAll is the ctrl+o default for every guttered block; toggled holds
	// per-block clicks that invert it. ctrl+o clears toggled, so the default
	// applies uniformly, including to blocks that arrive later. Blocks start
	// collapsed: a tool shows its compact view until expanded.
	expandAll bool
	toggled   map[agent.BlockID]bool

	// The pointer position is in viewport cells. Hover is derived from it so
	// scrolling or streaming can change the target beneath a stationary pointer.
	pointerX, pointerY int
}

// Surface is the visible transcript and its row offset in the full document.
type Surface struct {
	Content string
	Top     int
}

// LinkHit identifies a hyperlink a block's rendered markdown shows.
type LinkHit struct {
	// Action is set on a widget, URL on a markdown link, Ref on an entity
	// tag.
	URL     string
	Ref     cards.Ref
	Action  WidgetAction
	BlockID agent.BlockID
	Rev     uint64
	Row     int
}

// presentationItem points into List.items. It never copies or rewrites source
// blocks; it only records the deterministic presentation grouping.
type presentationItem struct {
	id            agent.BlockID
	rev           uint64
	kind          itemKind
	start, end    int
	presentations []toolPresentation
	group         *toolGroup // itemToolGroup only
	memory        int        // itemMemory only: index into the block's memories
	notice        *NoticeItem
	indent        int // group children retain their normal rendering and disclosure
	// live marks the run's newest reasoning: it shows its text as the model's
	// intent, and stays visible in a closed group.
	live bool
}

// itemKind is the shape of a presentation item, decided once when the
// presentation is built.
type itemKind uint8

const (
	itemBlock itemKind = iota
	itemNotice
	// itemTool is one tool call, including an inspection call with no
	// adjacent peers. Its presentations hold exactly that call.
	itemTool
	itemReasoning
	// itemToolGroup is a fixed header followed by ordinary indented children.
	itemToolGroup
	// itemMemories heads a memory block; each memory follows it as an
	// indented itemMemory, shown once the header is opened.
	itemMemories
	itemMemory
	// itemHeader is the synthetic header. Its start/end are headerSentinel:
	// it has no backing block, and every reader of start must tolerate that.
	itemHeader
)

const headerSentinel = -1

// headerBlockID keys the header's cache entry. The NUL-prefixed key cannot
// collide with a client-minted or wire id, which keeps this a view-layer
// concern rather than a new BlockScope in the agent package.
var headerBlockID = agent.BlockID{Scope: agent.ScopeLocal, Key: "\x00header"}

type linkSpan struct {
	start, end int
	url        string
	ref        cards.Ref
}

// listLineEntry memoizes one block's rendered lines (height is len(lines)),
// including the accordion gutter and disclosure mode. An animated entry holds
// the frame its lines show: a call's or group's moves to a later frame by its
// spinner alone, any other renders again. A settled entry remains valid
// as the global animation frame advances.
type listLineEntry struct {
	rev        uint64
	width      int
	indent     int
	animated   bool
	frame      int
	disclosure disclosure
	live       bool
	lines      []string
	rowLinks   map[int][]linkSpan
}

// NewList returns an empty list with a one-row gap between blocks.
func NewList() *List {
	return &List{gap: 1, follow: true, cache: map[agent.BlockID]*listLineEntry{}, toggled: map[agent.BlockID]bool{}, pointerX: -1, pointerY: -1}
}

// Following reports whether the view is pinned to the tail.
func (l *List) Following() bool { return l.follow }

// SetWidth sets the viewport width, invalidating the cache since wrapping
// depends on width.
func (l *List) SetWidth(w int) {
	if w != l.width {
		l.invalidateAll()
	}
	l.width = w
	l.normalizeOffset()
}

// SetLinks sets how root-relative markdown links resolve and rerenders with
// it.
// Blocks listed before a workspace change keep resolving against the
// workspace they were written in.
func (l *List) SetLinks(links browser.Links) {
	if l.links.Workspace != "" && links.Workspace != l.links.Workspace {
		if l.pinned == nil {
			l.pinned = make(map[agent.BlockID]browser.Links)
		}
		for _, block := range l.items {
			if _, ok := l.pinned[block.ID]; !ok {
				l.pinned[block.ID] = l.links
			}
		}
	}
	l.links = links
	if l.setRendererLinks(links) {
		l.invalidateAll()
	}
}

// setRendererLinks points both markdown renderers at links, reporting
// whether that changed either.
func (l *List) setRendererLinks(links browser.Links) bool {
	changed := l.renderer.markdown.SetLinks(links)
	return l.renderer.nested.SetLinks(links) || changed
}

// SetHeight sets the visible height. It does not affect wrapping, so the cache
// stays valid.
func (l *List) SetHeight(h int) { l.height = h }

// Width returns the viewport width.
func (l *List) Width() int { return l.width }

// Height returns the visible height.
func (l *List) Height() int { return l.height }

// SetStyles swaps the render styles and invalidates the cache (old palette).
func (l *List) SetStyles(sty Styles) {
	l.sty = sty
	l.gutterWidth = components.AccordionWidth(sty.Accordion)
	l.invalidateAll()
}

// SetItems replaces the block slice, preserving the scroll offset but clamping
// it so it never points past the end.
//
// TODO: Revisit the cost of rebuilding presentation data on UI-only updates if
// large transcripts become common.
func (l *List) SetItems(items []agent.Block) {
	l.SetTranscript(items, nil, nil)
}

// SetTranscript combines the conversation's blocks with its background tasks'
// and with session-only UI messages, without changing the source blocks or
// their backend-facing transcript.
func (l *List) SetTranscript(blocks []agent.Block, tasks []agent.Task, notices []NoticeItem) {
	l.items = agent.BlocksWithTasks(blocks, tasks)
	if slices.ContainsFunc(l.items, unlisted) {
		l.items, notices = unlist(l.items, notices)
	}
	l.classified = classifyCalls(l.items, l.classified)
	l.notices = notices
	l.relayout()
}

// unlist drops the blocks the transcript leaves out, without changing the
// caller's slices. A notice after a dropped block moves after the block
// before it, so it keeps its place instead of reading as orphaned.
func unlist(items []agent.Block, notices []NoticeItem) ([]agent.Block, []NoticeItem) {
	kept := make([]agent.Block, 0, len(items))
	before := make(map[agent.BlockID]agent.BlockID)
	var last agent.BlockID
	for _, block := range items {
		if unlisted(block) {
			before[block.ID] = last
			continue
		}
		kept, last = append(kept, block), block.ID
	}
	notices = slices.Clone(notices)
	for i := range notices {
		if to, ok := before[notices[i].After]; ok {
			notices[i].After = to
		}
	}
	return kept, notices
}

// relayout rebuilds the view and keeps a scrolled viewport on the item it
// showed. Besides the transcript, the view depends on the run state and on
// which groups are open.
func (l *List) relayout() {
	var anchor agent.BlockID
	anchored := !l.follow && l.offsetIdx < len(l.view)
	if anchored {
		anchor = l.view[l.offsetIdx].id
	}
	l.view = l.present()
	// A new group header can shift a previously visible call down one item.
	if anchored {
		for i, it := range l.view {
			if it.id == anchor {
				l.offsetIdx = i
				break
			}
		}
	}
	if l.offsetIdx >= len(l.view) {
		l.offsetIdx = max(0, len(l.view)-1)
		l.offsetLine = 0
	}
	l.clampOffset()
}

// SetHeader replaces the document's leading content. Passing "" removes it.
//
// Adding or removing the header renumbers every presentation item, and
// normalizeOffset carries an offset only through a changed height, not a
// shifted index, so a scrolled offset is rebased here.
func (l *List) SetHeader(header string) {
	if header == l.header {
		return
	}
	had, has := l.header != "", header != ""
	l.header = header
	l.view = l.present()
	switch {
	case had == has:
	case has:
		// Every item moved down one, so an offset into content follows it. One
		// resting at the very top stays, or the new header is scrolled past.
		if l.offsetIdx > 0 || l.offsetLine > 0 {
			l.offsetIdx++
		}
	case l.offsetIdx > 0:
		l.offsetIdx--
	default:
		// The offset pointed inside the header, which is gone, so there is no
		// row to carry.
		l.offsetLine = 0
	}
	l.normalizeOffset()
}

func headerRevision(header string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(header))
	return h.Sum64()
}

// Reset clears items, scroll state, and rendered-block cache. Conversation
// resets need the cache clear because a new Transcript may reuse synthetic
// block IDs and revisions from the previous conversation.
func (l *List) Reset() {
	l.items, l.classified = nil, nil
	clear(l.widgets)
	l.notices = nil
	l.view = buildPresentation(l.header, nil)
	l.offsetIdx = 0
	l.offsetLine = 0
	l.follow = true
	l.expandAll = false
	clear(l.toggled)
	l.invalidateAll()
}

// pinCopies pins each copied turn of a fork to the links of the listed turn
// it copies. The server gives the copies new message IDs, so turns are matched
// in order by their prompt, among the listed turns the server answered; a
// prompt edited on the way to the server matches nothing and resolves in the
// current workspace. /cd runs only between turns, so any pinned reply carries
// its turn's workspace.
func (l *List) pinCopies(blocks []agent.Block) {
	type turn struct {
		prompt   string
		answered bool           // the server sent a block, so it holds the prompt
		links    *browser.Links // nil when the turn is not pinned
	}
	var turns []turn
	for _, block := range l.items {
		if prompt, ok := promptText(block); ok {
			turns = append(turns, turn{prompt: prompt})
			continue
		}
		if len(turns) == 0 || block.ID.Scope == agent.ScopeLocal {
			continue
		}
		t := &turns[len(turns)-1]
		t.answered = true
		if links, ok := l.pinned[block.ID]; ok && t.links == nil {
			t.links = &links
		}
	}
	turns = slices.DeleteFunc(turns, func(t turn) bool { return !t.answered })
	var links *browser.Links // of the copied turn being walked
	for _, block := range blocks {
		if block.ID.Scope != agent.ScopeCopied {
			continue
		}
		if prompt, ok := promptText(block); ok {
			links = nil
			if i := slices.IndexFunc(turns, func(t turn) bool { return t.prompt == prompt }); i >= 0 {
				links, turns = turns[i].links, turns[i+1:]
			}
		}
		if links != nil {
			l.pinned[block.ID] = *links
		}
	}
}

// promptText returns the text of a user prompt, trimmed as the server
// stores it.
func promptText(b agent.Block) (string, bool) {
	if b.Role != assistant.RoleUser || b.Kind != assistant.KindText || b.Markdown == nil {
		return "", false
	}
	return strings.TrimSpace(b.Markdown.Content), true
}

// clampOffset pulls the offset back so the view never scrolls past the last
// content line.
func (l *List) clampOffset() {
	if len(l.view) == 0 || l.height <= 0 {
		l.offsetIdx, l.offsetLine = 0, 0
		return
	}
	lastIdx, lastLine := l.lastOffsetItem()
	if l.offsetIdx > lastIdx || (l.offsetIdx == lastIdx && l.offsetLine > lastLine) {
		l.offsetIdx, l.offsetLine = lastIdx, lastLine
	}
}

// normalizeOffset carries an offset past items whose rendered height changed.
// This can happen after a resize changes wrapping while the list is scrolled.
// Keep offsets inside an item or its following gap so rendering and document
// coordinates continue to describe the same row.
func (l *List) normalizeOffset() {
	if len(l.view) == 0 {
		l.offsetIdx, l.offsetLine = 0, 0
		return
	}
	l.offsetLine = max(l.offsetLine, 0)
	for l.offsetIdx < len(l.view) {
		h := l.itemHeight(l.offsetIdx)
		span := h + l.gapAfter(l.offsetIdx)
		if l.offsetLine < span {
			return
		}
		l.offsetLine -= span
		l.offsetIdx++
	}
	l.clampOffset()
}

func (l *List) invalidateAll() {
	clear(l.cache)
}

// gapAfter keeps adjacent agent-activity rows together while preserving the
// normal conversation spacing at either edge, including around tool groups.
func (l *List) gapAfter(idx int) int {
	if idx < 0 || idx >= len(l.view) {
		return max(l.gap, 0)
	}

	left := l.view[idx]
	base := max(l.gap, 0)
	if idx+1 < len(l.view) {
		right := l.view[idx+1]
		if l.stacksTight(left) && l.stacksTight(right) {
			base = 0
		}
		return max(base, left.spacing().after, right.spacing().before)
	}
	return max(base, left.spacing().after)
}

func (it presentationItem) spacing() itemSpacing {
	if it.kind == itemToolGroup {
		return itemSpacing{before: 1}
	}
	if it.indent > 0 || it.kind != itemTool {
		return itemSpacing{}
	}
	return it.presentations[0].renderSpec.spacing
}

func (l *List) stacksTight(it presentationItem) bool {
	if it.start < 0 || it.start >= len(l.items) {
		return false
	}
	switch l.items[it.start].Kind {
	case assistant.KindReasoning, assistant.KindToolCall, assistant.KindToolResult, assistant.KindMemory:
		return true
	default:
		return false
	}
}

func (l *List) itemIndent(it presentationItem) int {
	return min(it.indent, max(0, l.width-1))
}

// gutter returns the accordion gutter width it reserves: the control's width
// for an expandable item when the viewport has room left for content, 0
// otherwise.
func (l *List) gutter(it presentationItem) int {
	if l.gutterWidth == 0 || l.width-l.itemIndent(it) <= l.gutterWidth || !l.expandable(it) {
		return 0
	}
	return l.gutterWidth
}

// expandable reports whether an item has a full view to disclose. Every single
// tool does, unless its renderer is static; a reasoning group does when it has
// text; memories open to their steps, and a step to its text. Tool group headers have no disclosure control.
func (l *List) expandable(it presentationItem) bool {
	switch it.kind {
	case itemTool:
		return !it.presentations[0].renderSpec.static
	case itemReasoning:
		return hasReasoningText(l.items[it.start:it.end])
	case itemToolGroup:
		return it.group.closed
	case itemMemories:
		return true
	case itemMemory:
		return hasMemoryText(l.items[it.start].Memory.Memories[it.memory])
	case itemBlock, itemNotice, itemHeader:
	}
	return false
}

func (l *List) expanded(id agent.BlockID) bool { return l.expandAll != l.toggled[id] }

// ToggleDisclosure flips one block between its compact and full view.
func (l *List) ToggleDisclosure(id agent.BlockID) {
	l.toggled[id] = !l.toggled[id]
	l.relayout() // a group's children appear or disappear
	l.anchorOffset()
}

// ToggleAllDisclosure expands every guttered block, or collapses them all if
// they were expanded, discarding individual toggles.
func (l *List) ToggleAllDisclosure() {
	l.expandAll = !l.expandAll
	clear(l.toggled)
	l.relayout()
	l.anchorOffset()
}

// anchorOffset keeps the viewport on the current item when its height shrinks.
func (l *List) anchorOffset() {
	if l.offsetIdx < len(l.view) {
		l.offsetLine = min(l.offsetLine, max(l.itemHeight(l.offsetIdx)-1, 0))
	}
}

// SetPointerRow records the viewport row under the mouse; any row outside the
// viewport clears hover.
func (l *List) SetPointerRow(y int) { l.pointerY = y }

// SetPointer records the viewport cell under the mouse.
func (l *List) SetPointer(x, y int) { l.pointerX, l.pointerY = x, y }

// Hovered reports whether the pointer sits over a clickable accordion zone.
func (l *List) Hovered() bool {
	_, ok := l.AccordionAt(l.pointerY)
	return ok
}

// HoveredLink returns the rendered link beneath the stationary pointer.
func (l *List) HoveredLink() (LinkHit, bool) { return l.LinkAt(l.pointerX, l.pointerY) }

// AccordionAt returns the block whose clickable accordion zone sits on
// viewport row y: every row an expandable block renders, whether collapsed
// (header plus any compact preview) or expanded.
func (l *List) AccordionAt(y int) (agent.BlockID, bool) {
	idx, _, ok := l.accordionAtRow(y)
	if !ok {
		return agent.BlockID{}, false
	}
	return l.view[idx].id, true
}

// accordionAtRow maps a viewport row to the guttered item it targets and the
// row's line within it; line 0 is the header.
func (l *List) accordionAtRow(y int) (idx, line int, ok bool) {
	idx, line, ok = l.itemAtRow(y)
	if !ok || l.gutter(l.view[idx]) == 0 {
		return 0, 0, false
	}
	return idx, line, true
}

// hoverFill is the row span an accordion hover paints. header is unclamped
// and may be negative once the header scrolls above the viewport; start and
// end are clamped to [0, height].
type hoverFill struct {
	header, start, end int
}

// hoverFillRows returns the rows the pointer's accordion hover should paint,
// clamped to the viewport.
func (l *List) hoverFillRows() (hoverFill, bool) {
	idx, line, ok := l.accordionAtRow(l.pointerY)
	if !ok {
		idx, line, ok = l.widgetAtRow(l.pointerY)
	}
	if !ok {
		return hoverFill{}, false
	}
	header := l.pointerY - line
	end := header + len(l.entry(idx).lines)
	return hoverFill{header: header, start: max(header, 0), end: min(end, l.height)}, true
}

// widgetAtRow maps a viewport row to a clickable widget item, which hovers
// like an accordion.
func (l *List) widgetAtRow(y int) (idx, line int, ok bool) {
	idx, line, ok = l.itemAtRow(y)
	if !ok || l.view[idx].kind != itemBlock {
		return 0, 0, false
	}
	v, has := l.widgets[l.view[idx].id]
	return idx, line, has && v.actionAt(line, l.itemHeight(idx)) != WidgetNone
}

// ClearWidgetViews drops every widget view, so blocks render as before and
// take no clicks; the caller's widgets are gone.
func (l *List) ClearWidgetViews() {
	l.SetWidgetViews(nil)
}

// itemAtRow maps a viewport row to a rendered presentation item. Gaps and
// viewport padding do not belong to an item.
func (l *List) itemAtRow(y int) (int, int, bool) {
	if y < 0 || y >= l.height {
		return 0, 0, false
	}
	l.settle()
	row := -l.offsetLine
	for idx := l.offsetIdx; idx < len(l.view) && row <= y; idx++ {
		height := len(l.entry(idx).lines)
		if y < row+height {
			return idx, y - row, true
		}
		row += height + l.gapAfter(idx)
	}
	return 0, 0, false
}

// LinkAt returns the link under a transcript viewport cell. Parsing the visible
// ANSI surface keeps hit testing aligned with Markdown wrapping and scrolling.
func (l *List) LinkAt(x, y int) (LinkHit, bool) {
	if x < 0 || x >= l.width {
		return LinkHit{}, false
	}
	idx, row, ok := l.itemAtRow(y)
	if !ok {
		return LinkHit{}, false
	}
	item := l.view[idx]
	// NOTE: a memory step's markdown keeps its hyperlinks for the terminal,
	// but a plain click toggles the step, as on every accordion row.
	if item.kind != itemBlock || item.start < 0 {
		return LinkHit{}, false
	}
	hit := LinkHit{BlockID: item.id, Rev: item.rev, Row: row}
	if v, ok := l.widgets[item.id]; ok {
		hit.Action = v.actionAt(row, l.itemHeight(idx))
		return hit, hit.Action != WidgetNone
	}
	// Only the markdown renderer emits hyperlinks: every other renderer
	// escapes what it shows, so a cell's link is one a block's markdown had.
	// Glamour closes and reopens OSC 8 on every wrapped line, so each row is
	// self-contained.
	e := l.entry(idx)
	spans, ok := e.rowLinks[row]
	if !ok {
		spans = l.parseRowLinks(e.lines[row])
		if e.rowLinks == nil {
			e.rowLinks = make(map[int][]linkSpan)
		}
		e.rowLinks[row] = spans
	}
	for _, span := range spans {
		if x >= span.start && x < span.end {
			hit.URL, hit.Ref = span.url, span.ref
			return hit, true
		}
	}
	return LinkHit{}, false
}

func (l *List) parseRowLinks(text string) []linkSpan {
	if !strings.Contains(text, "\x1b]8;") {
		return nil
	}
	if l.linkBuf.RenderBuffer == nil || l.linkBuf.Width() != l.width {
		l.linkBuf = uv.NewScreenBuffer(l.width, 1)
		l.linkBuf.Method = ansi.GraphemeWidth
	} else {
		l.linkBuf.Clear()
	}
	uv.NewStyledString(text).Draw(&l.linkBuf, l.linkBuf.Bounds())
	line := l.linkBuf.Line(0)
	var spans []linkSpan
	for col := 0; col < len(line); {
		w := line[col].Width
		if w <= 0 {
			col++
			continue
		}
		link := line[col].Link
		if url, ref := link.URL, refFromParams(link.Params); url != "" || ref != (cards.Ref{}) {
			if n := len(spans); n > 0 && spans[n-1].url == url && spans[n-1].ref == ref && spans[n-1].end == col {
				spans[n-1].end = col + w
			} else {
				spans = append(spans, linkSpan{start: col, end: col + w, url: url, ref: ref})
			}
		}
		col += w
	}
	return spans
}

// renderItem returns the item's cached lines, valid until the frame changes:
// a later frame can rewrite them in place.
func (l *List) renderItem(idx int) []string { return l.entry(idx).lines }

// entry returns the block's rendered lines, cached by revision, width and
// disclosure state. Animated entries additionally key on frame, so unrelated
// model updates at the same frame do not render them again; a call or group
// moves to a new frame by its spinner alone. Settled entries remain cached as
// the global animation frame advances.
func (l *List) entry(idx int) *listLineEntry {
	it := l.view[idx]
	gutter := l.gutter(it)
	indent := l.itemIndent(it)
	width := l.width - indent - gutter
	animated := l.itemAnimated(it)
	d := compactView
	if gutter > 0 && l.expanded(it.id) {
		d = fullView
	}
	if e, ok := l.cache[it.id]; ok &&
		e.rev == it.rev && e.width == width && e.indent == indent && e.animated == animated && e.disclosure == d && e.live == it.live {
		if !animated || e.frame == l.frame {
			return e
		}
		if l.respin(it, e) {
			return e
		}
	}
	content := l.renderPresentationItem(it, renderContext{width: width, sty: l.sty, frame: l.frame, disclosure: d, live: it.live})
	e := &listLineEntry{
		rev:        it.rev,
		width:      width,
		indent:     indent,
		animated:   animated,
		frame:      l.frame,
		disclosure: d,
		live:       it.live,
		lines:      strings.Split(content, "\n"),
	}
	if gutter > 0 {
		e.lines = l.addGutter(e.lines, d == fullView)
	}
	if indent > 0 {
		for i := range e.lines {
			e.lines[i] = strings.Repeat(" ", indent) + e.lines[i]
		}
	}
	l.cache[it.id] = e
	return e
}

// respin moves a cached call's or group's spinner to the current frame, the
// only part of their rendering the frame changes, so a running call's diff,
// script or output is not laid out again each frame. It reports false for a
// row that does not lead with a spinner, such as one awaiting an answer.
// Reasoning animates its label too, so it always renders again.
func (l *List) respin(it presentationItem, e *listLineEntry) bool {
	if it.kind != itemTool && it.kind != itemToolGroup {
		return false
	}
	pad := strings.Repeat(" ", e.indent)
	spinner := func(frame int) string {
		return pad + headerGlyph(agent.ToolRunning, renderContext{sty: l.sty, frame: frame})
	}
	rest, ok := strings.CutPrefix(e.lines[0], spinner(e.frame))
	if !ok {
		return false
	}
	e.lines[0], e.frame = spinner(l.frame)+rest, l.frame
	return true
}

// addGutter splices the accordion control into a tool's header and indents
// its detail rows. The renderer already chose the compact or full view, so the
// gutter only reflects that state. The status glyph stays the leftmost cell,
// so the control goes right after it.
func (l *List) addGutter(lines []string, expanded bool) []string {
	blank := strings.Repeat(" ", l.gutterWidth)
	control := components.Accordion(l.sty.Accordion, expanded)
	out := make([]string, len(lines))
	out[0] = ansi.Cut(lines[0], 0, statusGlyphWidth) + control + ansi.TruncateLeft(lines[0], statusGlyphWidth, "")
	for i := 1; i < len(lines); i++ {
		out[i] = blank + lines[i]
	}
	return out
}

func (l *List) renderPresentationItem(it presentationItem, c renderContext) string {
	// The header and notices have no backing block, so only other items
	// index l.items. A block pinned to an earlier workspace renders with its
	// links.
	if it.kind != itemHeader && it.kind != itemNotice {
		if links, ok := l.pinned[l.items[it.start].ID]; ok {
			l.setRendererLinks(links)
			defer l.setRendererLinks(l.links)
		}
	}
	switch it.kind {
	case itemHeader:
		return l.header
	case itemNotice:
		return renderNotice(it.notice.Notice, c.width, c.sty)
	case itemReasoning:
		return renderReasoningGroup(l.items[it.start:it.end], c)
	case itemToolGroup:
		return renderToolGroupHeader(it.group, l.items[it.start:it.end], it.presentations, c)
	case itemTool:
		return renderPresentedTool(l.items[it.start].Tool, it.presentations[0], c)
	case itemMemories:
		return renderMemoryGroup(l.items[it.start], c)
	case itemMemory:
		return l.renderer.renderMemory(l.items[it.start].Memory.Memories[it.memory], c)
	case itemBlock:
		if v, ok := l.widgets[it.id]; ok {
			return renderWidgetView(v, c)
		}
	}
	return l.renderer.RenderBlock(l.items[it.start], c.width, c.sty, c.frame)
}

// itemAnimated reports whether rendering depends on the frame counter. Waiting
// for approval is deliberately static because no work is progressing.
func (l *List) itemAnimated(it presentationItem) bool {
	if it.kind == itemNotice || it.kind == itemHeader || !l.sty.Motion {
		return false
	}
	// A widget's own operations progress after the turn that produced it.
	if v, ok := l.widgets[it.id]; ok && it.kind == itemBlock {
		return v.animated()
	}
	return l.itemWorking(it)
}

// itemWorking reports whether the agent's own work progresses in the item: a
// running tool or unfinished reasoning, during a run.
func (l *List) itemWorking(it presentationItem) bool {
	if !l.running || it.start < 0 {
		return false
	}
	if slices.ContainsFunc(it.presentations, func(p toolPresentation) bool { return p.status == agent.ToolRunning }) {
		return true
	}
	return slices.ContainsFunc(l.items[it.start:it.end], func(block agent.Block) bool {
		return block.Kind == assistant.KindReasoning && !block.Complete
	})
}

// Working reports whether the agent's own work is progressing, as opposed to
// a widget loading on its own.
func (l *List) Working() bool {
	return slices.ContainsFunc(l.view, l.itemWorking)
}

// HasAnimated reports whether any block currently needs the frame counter to
// advance. The tui uses it to arm and disarm the animation tick, so an idle
// transcript costs nothing.
func (l *List) HasAnimated() bool {
	for _, it := range l.view {
		if l.itemAnimated(it) {
			return true
		}
	}
	return false
}

// SetWidgetViews installs the widgets' current presentation. Batch visibility
// changes so dropping several cards only rebuilds the presentation once.
func (l *List) SetWidgetViews(views map[agent.BlockID]WidgetView) bool {
	changed, relayout := false, false
	for id, view := range views {
		if old, ok := l.widgets[id]; !ok || old != view {
			delete(l.cache, id)
			changed = true
			relayout = relayout || old.Hidden != view.Hidden
		}
	}
	for id, old := range l.widgets {
		if _, ok := views[id]; !ok {
			delete(l.cache, id)
			changed = true
			relayout = relayout || old.Hidden
		}
	}
	l.widgets = views
	if relayout {
		l.relayout()
	}
	return changed
}

// SetRunning reports whether a run is active, so the list alone decides
// whether the transcript animates.
func (l *List) SetRunning(running bool) {
	// Called after every message; only a change affects the view.
	if l.running == running {
		return
	}
	l.running = running
	l.relayout()
}

// SetFrame sets the animation step used by in-flight indicators. Cache entries
// invalidate lazily: animated entries compare frames, and a call or group
// moves its spinner; settled entries do not.
func (l *List) SetFrame(frame int) { l.frame = frame }

func (l *List) itemHeight(idx int) int { return len(l.renderItem(idx)) }

// AtBottom reports whether the last item's bottom is visible. It stops once the
// content exceeds one viewport, so it is O(viewport).
func (l *List) AtBottom() bool {
	if len(l.view) == 0 {
		return true
	}
	// Start at the viewport's first row, which may be deep inside a tall
	// item (notably the splash). Checking an item's full height before
	// subtracting offsetLine would report false even with the tail visible.
	total := -l.offsetLine
	for idx := l.offsetIdx; idx < len(l.view); idx++ {
		h := l.itemHeight(idx)
		if idx > l.offsetIdx {
			h += l.gapAfter(idx - 1)
		}
		total += h
		if total > l.height {
			return false
		}
	}
	return true
}

// lastOffsetItem returns the (index, intra-item line offset) that places the
// last content line at the bottom of the viewport.
func (l *List) lastOffsetItem() (int, int) {
	total := 0
	idx := len(l.view) - 1
	for ; idx >= 0; idx-- {
		h := l.itemHeight(idx)
		if idx < len(l.view)-1 {
			h += l.gapAfter(idx)
		}
		total += h
		if total > l.height {
			break
		}
	}
	return max(idx, 0), max(total-l.height, 0)
}

// ScrollToTop pins the view to the first item and stops following the tail.
func (l *List) ScrollToTop() {
	l.offsetIdx = 0
	l.offsetLine = 0
	l.follow = false
}

// ScrollToBottom pins the view to the last content line and resumes following.
func (l *List) ScrollToBottom() {
	l.follow = true
	if len(l.view) == 0 {
		l.offsetIdx = 0
		l.offsetLine = 0
		return
	}
	l.offsetIdx, l.offsetLine = l.lastOffsetItem()
}

// ScrollBy scrolls by the given number of lines (positive is down), rendering
// only the items it crosses.
func (l *List) ScrollBy(lines int) {
	if len(l.view) == 0 || lines == 0 {
		return
	}
	l.settle()
	// A manual scroll re-derives follow: at the bottom we follow, otherwise not.
	defer func() { l.follow = l.AtBottom() }()

	if lines > 0 {
		if l.AtBottom() {
			return
		}
		l.offsetLine += lines
		for l.offsetIdx < len(l.view)-1 && l.offsetLine >= l.itemHeight(l.offsetIdx)+l.gapAfter(l.offsetIdx) {
			l.offsetLine -= l.itemHeight(l.offsetIdx) + l.gapAfter(l.offsetIdx)
			l.offsetIdx++
		}
		lastIdx, lastLine := l.lastOffsetItem()
		if l.offsetIdx > lastIdx || (l.offsetIdx == lastIdx && l.offsetLine > lastLine) {
			l.offsetIdx, l.offsetLine = lastIdx, lastLine
		}
		return
	}

	l.offsetLine += lines // negative
	for l.offsetLine < 0 {
		l.offsetIdx--
		if l.offsetIdx < 0 {
			l.ScrollToTop()
			return
		}
		h := l.itemHeight(l.offsetIdx) + l.gapAfter(l.offsetIdx)
		l.offsetLine += h
	}
}

// PageUp scrolls up by one viewport height.
func (l *List) PageUp() { l.ScrollBy(-l.height) }

// PageDown scrolls down by one viewport height.
func (l *List) PageDown() { l.ScrollBy(l.height) }

// Render returns exactly Height() lines: the visible slice of the transcript,
// padded with blank lines so content stays top-aligned and the footer stays
// pinned to the bottom.
func (l *List) Render() string {
	return l.renderSurface(false).Content
}

// VisibleSurface returns exactly Height() visible transcript lines, padded
// with blank lines so content stays top-aligned and the footer stays pinned to
// the bottom. Top is the full rendered transcript row represented by the
// viewport's first row.
func (l *List) VisibleSurface() Surface {
	return l.renderSurface(true)
}

// settle self-heals the tail pin: streaming growth or a resize can leave the
// offset above the true bottom, and a taller viewport can leave it past the
// end. Rendering, hit-testing, and scrolling all call it, so each sees the rows
// render will draw.
func (l *List) settle() {
	l.normalizeOffset()
	switch {
	case l.follow:
		l.ScrollToBottom()
	case l.height > 0:
		l.clampOffset()
	}
}

func (l *List) renderSurface(withPosition bool) Surface {
	l.settle()

	budget := max(l.height, 0)
	lines := make([]string, 0, budget)
	idx := l.offsetIdx
	off := l.offsetLine
	for idx < len(l.view) && len(lines) < budget {
		itemLines := l.renderItem(idx)
		h := len(itemLines)
		gap := l.gapAfter(idx)

		if off >= 0 && off < h {
			visible := itemLines[off:]
			if rem := budget - len(lines); len(visible) > rem {
				visible = visible[:rem]
			}
			lines = append(lines, visible...)
			if gap > 0 {
				for range min(budget-len(lines), gap) {
					lines = append(lines, "")
				}
			}
		} else {
			// The offset starts inside the gap after this item.
			gapRemaining := gap - (off - h)
			if gapRemaining > 0 {
				for range min(budget-len(lines), gapRemaining) {
					lines = append(lines, "")
				}
			}
		}

		idx++
		off = 0
	}

	for len(lines) < budget {
		lines = append(lines, "")
	}
	if fill, ok := l.hoverFillRows(); ok {
		for row := fill.start; row < fill.end; row++ {
			bg := l.sty.Accordion.DetailHoverBackground
			if row == fill.header {
				bg = l.sty.Accordion.HoverBackground
			}
			lines[row] = components.ShadeRow(lines[row], l.width, l.sty.Background, bg)
		}
	}
	top := 0
	if withPosition {
		top = l.offsetRow()
	}
	return Surface{Content: strings.Join(lines, "\n"), Top: top}
}

// HeaderRows is how many document rows the header owns, including the gap
// after it, and 0 when there is no header. Callers that read meaning from
// document rows — text selection — need it to tell decoration from transcript.
// It follows Document's item-plus-gap accounting.
func (l *List) HeaderRows() int {
	if l.header == "" || len(l.view) == 0 {
		return 0
	}
	return len(l.renderItem(0)) + max(l.gapAfter(0), 0)
}

// NoticeRows measures rendered notices and the gap before each, including the
// first notice's separation from a header. Welcome offers reserve this space
// before sizing their rows. Use the presentation so omitted notices, wrapping,
// and spacing agree with the transcript.
func (l *List) NoticeRows() int {
	rows := 0
	for idx, item := range l.view {
		if item.kind == itemNotice {
			rows += l.itemHeight(idx) + l.gapAfter(idx-1)
		}
	}
	return rows
}

// Document renders the complete transcript without viewport fill rows or
// changing the current scroll position.
func (l *List) Document() string {
	lines := make([]string, 0)
	for idx := range l.view {
		lines = append(lines, l.renderItem(idx)...)
		for range max(l.gapAfter(idx), 0) {
			lines = append(lines, "")
		}
	}
	return strings.Join(lines, "\n")
}

// offsetRow converts the list's item/intra-item scroll state into the row
// coordinate used by Document. It intentionally follows the same
// item-plus-gap accounting as Render and AtBottom.
func (l *List) offsetRow() int {
	row := 0
	for idx := 0; idx < l.offsetIdx && idx < len(l.view); idx++ {
		row += l.itemHeight(idx) + l.gapAfter(idx)
	}
	return row + max(l.offsetLine, 0)
}

// Shows reports whether row of block id's item is in the viewport.
func (l *List) Shows(id agent.BlockID, row int) bool {
	target, ok := l.documentRow(id, row)
	first := l.offsetRow()
	return ok && target >= first && target < first+l.height
}

// Reveal scrolls down the least that shows row of block id's item, such as
// the line a click landed on once a docked surface shrinks the viewport from
// below. It never scrolls up: a row above the viewport is one the user
// scrolled away from, or the tail the list follows moved past.
func (l *List) Reveal(id agent.BlockID, row int) {
	target, ok := l.documentRow(id, row)
	if last := l.offsetRow() + l.height - 1; ok && target > last {
		l.ScrollBy(target - last)
	}
}

// documentRow is where row of block id's item sits from the top of the
// list, or false when the list has no such item.
func (l *List) documentRow(id agent.BlockID, row int) (int, bool) {
	l.settle()
	top := 0
	for idx, item := range l.view {
		if item.id == id && item.kind == itemBlock {
			return top + row, true
		}
		top += l.itemHeight(idx) + l.gapAfter(idx)
	}
	return 0, false
}

// ScrollByChanged scrolls by lines and reports whether the viewport position
// (or its follow state) changed. The existing ScrollBy remains the mutating
// primitive for callers that do not need the result.
func (l *List) ScrollByChanged(lines int) bool {
	l.settle()
	idx, line, follow := l.offsetIdx, l.offsetLine, l.follow
	l.ScrollBy(lines)
	return idx != l.offsetIdx || line != l.offsetLine || follow != l.follow
}

// SetStatus shows n as the transcript's last row, below every block and
// notice, or removes the row when n is empty.
func (l *List) SetStatus(n Notice) {
	if n.Empty() == (l.status == nil) && (l.status == nil || l.status.Notice.Level == n.Level && l.status.Notice.Text == n.Text) {
		return
	}
	l.status = nil
	if !n.Empty() {
		l.status = &NoticeItem{Notice: n}
	}
	l.relayout()
}

// present is the view: the transcript's presentation, less the children of
// closed groups that are no longer working.
func (l *List) present() []presentationItem {
	items := buildPresentationWithNotices(l.header, l.items, l.presentation, l.notices)
	if l.status != nil {
		items = append(items, presentationItem{
			id:   agent.BlockID{Scope: agent.ScopeLocal, Key: "\x00status"},
			rev:  uint64(l.status.Notice.Level) + headerRevision(l.status.Notice.Text),
			kind: itemNotice, start: headerSentinel, end: headerSentinel, notice: l.status,
		})
	}
	if live := l.liveReasoning(items); live >= 0 {
		items[live].live = true
	}
	view := items[:0]
	closed := false
	for _, it := range items {
		if it.kind == itemBlock && l.widgets[it.id].Hidden {
			continue
		}
		switch it.kind {
		case itemToolGroup:
			closed = it.group.closed && !l.expanded(it.id)
		case itemMemories:
			closed = !l.expanded(it.id)
		case itemBlock, itemNotice, itemTool, itemReasoning, itemMemory, itemHeader:
		}
		// Children follow their header, so closed only ever applies to them.
		if it.indent > 0 && closed && !it.live && !l.itemWorking(it) {
			continue
		}
		view = append(view, it)
	}
	return view
}

// liveReasoning returns the index of the run's newest reasoning, or -1 when
// it has no text to show. Any block after it, such as the answer, means the
// model moved on; calls do not, since they are the work it leads to.
func (l *List) liveReasoning(items []presentationItem) int {
	if !l.running {
		return -1
	}
	live := -1
	for i, it := range items {
		switch it.kind {
		case itemReasoning:
			live = i
		case itemBlock:
			live = -1
		case itemTool, itemToolGroup, itemNotice, itemHeader, itemMemories, itemMemory:
			// The backend adds memories while the model works; they do not
			// mean it moved on.
		}
	}
	// Redacted thinking has no text; an older note would be stale.
	if live >= 0 && !hasReasoningText(l.items[items[live].start:items[live].end]) {
		return -1
	}
	return live
}

func buildPresentation(header string, blocks []agent.Block) []presentationItem {
	return buildPresentationWithNotices(header, blocks, func(block agent.Block) toolPresentation { return classifyTool(block.Tool) }, nil)
}

// classifyCalls presents the blocks' tool calls, as previous did when it has
// the call's ToolBlock.
func classifyCalls(blocks []agent.Block, previous map[*agent.ToolBlock]toolPresentation) map[*agent.ToolBlock]toolPresentation {
	classified := make(map[*agent.ToolBlock]toolPresentation, len(previous))
	for _, block := range blocks {
		if block.Tool == nil {
			continue
		}
		p, ok := previous[block.Tool]
		if !ok {
			p = classifyTool(block.Tool)
		}
		classified[block.Tool] = p
	}
	return classified
}

// presentation is how the list shows a tool call.
func (l *List) presentation(block agent.Block) toolPresentation {
	return l.classified[block.Tool]
}

// buildPresentationWithNotices lays out blocks, each call as present shows
// it.
func buildPresentationWithNotices(header string, blocks []agent.Block, present func(agent.Block) toolPresentation, notices []NoticeItem) []presentationItem {
	items := make([]presentationItem, 0, len(blocks)+len(notices)+1)
	if header != "" {
		items = append(items, presentationItem{
			id:    headerBlockID,
			rev:   headerRevision(header),
			kind:  itemHeader,
			start: headerSentinel,
			end:   headerSentinel,
		})
	}
	if len(notices) == 0 {
		return appendBlockPresentations(items, blocks, present, 0, len(blocks))
	}
	// Resolve each notice's anchor on its own so an earlier notice whose block
	// disappeared goes last without displacing later notices with valid anchors.
	index := make(map[agent.BlockID]int, len(blocks))
	for i, b := range blocks {
		if _, seen := index[b.ID]; !seen {
			index[b.ID] = i + 1
		}
	}
	type placed struct {
		at    int
		entry *NoticeItem
	}
	ordered := make([]placed, 0, len(notices))
	for i := range notices {
		at := 0
		if after := notices[i].After; after != (agent.BlockID{}) {
			pos, ok := index[after]
			if !ok {
				if notices[i].Notice.Level == NoticeFork {
					continue
				}
				// Sort missing anchors after valid anchors on the last block.
				pos = len(blocks) + 1
			}
			at = pos
		}
		ordered = append(ordered, placed{at: at, entry: &notices[i]})
	}
	slices.SortStableFunc(ordered, func(a, b placed) int { return cmp.Compare(a.at, b.at) })
	// A local message divides presentation groups, so streamed reasoning or
	// adjacent tools cannot later absorb a message posted between them.
	previous := 0
	for _, n := range ordered {
		end := min(n.at, len(blocks))
		items = appendBlockPresentations(items, blocks, present, previous, end)
		items = append(items, presentationItem{
			id:   agent.BlockID{Scope: agent.ScopeLocal, Key: "\x00notice:" + strconv.FormatUint(n.entry.ID, 10)},
			rev:  uint64(n.entry.Notice.Level) + headerRevision(n.entry.Notice.Text),
			kind: itemNotice, start: headerSentinel, end: headerSentinel, notice: n.entry,
		})
		previous = end
	}
	return appendBlockPresentations(items, blocks, present, previous, len(blocks))
}

func appendBlockPresentations(items []presentationItem, blocks []agent.Block, present func(agent.Block) toolPresentation, from, to int) []presentationItem {
	for i := from; i < to; {
		start := i
		for i < to && blocks[i].Kind == assistant.KindReasoning {
			i++
		}
		var p toolPresentation
		isTool := i < to && blocks[i].Tool != nil
		if isTool {
			p = present(blocks[i])
		}
		group := p.group
		// Reasoning opens the group of the call it leads to, so a burst of
		// thinking and calls is one group; otherwise it stands alone.
		if i > start && group == nil {
			items = append(items, newPresentationItem(blocks, itemReasoning, start, i, nil))
			continue
		}
		if !isTool && blocks[i].Kind == assistant.KindMemory {
			header := newPresentationItem(blocks, itemMemories, i, i+1, nil)
			items = append(items, header)
			for k := range blocks[i].Memory.Memories {
				child := newPresentationItem(blocks, itemMemory, i, i+1, nil)
				child.id = agent.BlockID{Scope: agent.ScopeLocal, Key: "\x00memory:" + header.id.String() + ":" + strconv.Itoa(k)}
				child.memory, child.indent = k, 2
				items = append(items, child)
			}
			i++
			continue
		}
		if !isTool {
			items = append(items, newPresentationItem(blocks, itemBlock, i, i+1, nil))
			i++
			continue
		}

		presentations := append(make([]toolPresentation, i-start, i-start+1), p)
		j := i + 1
		for group != nil && j < to {
			if blocks[j].Kind == assistant.KindReasoning {
				presentations = append(presentations, toolPresentation{})
				j++
				continue
			}
			if blocks[j].Tool == nil {
				break
			}
			next := present(blocks[j])
			nextGroup := next.group
			if nextGroup == nil || (nextGroup != group && nextGroup != skillGroup && group != skillGroup) {
				break
			}
			// Skill loads are neutral: leading loads adopt the first tool family,
			// while loads inside a group do not split or change that family.
			if group == skillGroup {
				group = nextGroup
			}
			presentations = append(presentations, next)
			j++
		}
		if j == start+1 {
			items = append(items, newPresentationItem(blocks, itemTool, start, j, presentations))
		} else {
			header := newPresentationItem(blocks, itemToolGroup, start, j, presentations)
			header.group = group
			items = append(items, header)
			for k := start; k < j; {
				end, kind := k+1, itemTool
				childPresentations := presentations[k-start : k-start+1]
				if blocks[k].Kind == assistant.KindReasoning {
					kind, childPresentations = itemReasoning, nil
					for end < j && blocks[end].Kind == assistant.KindReasoning {
						end++
					}
				}
				child := newPresentationItem(blocks, kind, k, end, childPresentations)
				child.indent = 2
				items = append(items, child)
				k = end
			}
		}
		i = j
	}
	return items
}

func renderNotice(n Notice, width int, sty Styles) string {
	marker := ""
	switch n.Level {
	case NoticeFork:
		marker = "⑂"
	case NoticeInfo:
		marker = "✓"
	case NoticeWarn:
		marker = "!"
	case NoticeError:
		marker = "×"
	}
	// Escape untrusted text before wrapping it into selectable document rows.
	text := escape.Multiline(n.Text)
	lines := textwrap.WrapProse(width-3, text, sty.NoticeText)
	for i, line := range lines {
		prefix := "   "
		if i == 0 {
			prefix = sty.Notice(n.Level).Render(marker) + "  "
		}
		lines[i] = components.PaintRowBackground(prefix+line, width, sty.Input.Background)
	}
	return strings.Join(lines, "\n")
}

func newPresentationItem(blocks []agent.Block, kind itemKind, start, end int, presentations []toolPresentation) presentationItem {
	first := blocks[start].ID
	if kind == itemToolGroup {
		first = agent.BlockID{Scope: agent.ScopeLocal, Key: "\x00tool-group:" + strconv.Itoa(int(first.Scope)) + ":" + first.Key}
	}
	it := presentationItem{
		id:            first,
		kind:          kind,
		start:         start,
		end:           end,
		presentations: presentations,
		rev:           presentationRevision(blocks, start, end),
	}
	return it
}

// presentationRevision is FNV-1a over every member identity and revision. The
// stable first BlockID keys its cache entry, so appending to or updating a
// group invalidates its cached rendering without moving the item.
func presentationRevision(blocks []agent.Block, start, end int) uint64 {
	h := fnv.New64a()
	var bytes [8]byte
	mixUint := func(v uint64) {
		binary.LittleEndian.PutUint64(bytes[:], v)
		_, _ = h.Write(bytes[:])
	}
	mixString := func(s string) {
		_, _ = h.Write([]byte(s))
		_, _ = h.Write([]byte{0xff})
	}
	for i := start; i < end; i++ {
		block := blocks[i]
		mixUint(uint64(block.ID.Scope))
		mixString(block.ID.Key)
		mixUint(uint64(block.ID.Kind))
		mixUint(uint64(block.Rev))
	}
	return h.Sum64()
}

// ReplaceTranscript installs another conversation in place. Cached renders and
// expansion choices belong to the old identity; viewport and follow mode stay.
func (l *List) ReplaceTranscript(blocks []agent.Block, tasks []agent.Task, notices []NoticeItem) {
	l.invalidateAll()
	clear(l.toggled)
	clear(l.widgets)
	l.pinCopies(blocks)
	l.SetTranscript(blocks, tasks, notices)
}

// Widgets returns every visualization block, and which of them intersect the
// viewport, found in one walk of the visible items.
func (l *List) Widgets() (blocks []agent.Block, visible map[agent.BlockID]bool) {
	for _, b := range l.items {
		if b.Kind == assistant.KindApp || b.Kind == assistant.KindWidget {
			blocks = append(blocks, b)
		}
	}
	if len(blocks) == 0 {
		return nil, nil
	}
	l.settle()
	visible = make(map[agent.BlockID]bool)
	row := -l.offsetLine
	for idx := l.offsetIdx; idx < len(l.view) && row < l.height; idx++ {
		height := len(l.entry(idx).lines)
		if item := l.view[idx]; row+height > 0 && item.kind == itemBlock && item.start >= 0 {
			kind := l.items[item.start].Kind
			if kind == assistant.KindApp || kind == assistant.KindWidget {
				visible[item.id] = true
			}
		}
		row += height + l.gapAfter(idx)
	}
	return blocks, visible
}
