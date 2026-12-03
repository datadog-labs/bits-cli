package tui

import (
	"context"
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/datadog-labs/bits-cli/internal/tui/cards"
	"github.com/datadog-labs/bits-cli/internal/tui/editor"
)

const (
	// entityPreviewRest is how long the highlight rests on an item before its
	// card is looked up, so arrowing through the menu costs no requests.
	entityPreviewRest = 180 * time.Millisecond
	entityPreviewTTL  = time.Minute
	entityPreviewMax  = 32
	// entityPreviewWidth is the cells the card takes beside the menu's rows.
	entityPreviewWidth = 44
)

// entityPreview is the card of the entity the @ menu highlights, drawn
// beside the menu's rows. It is read-only: Enter still picks the item.
type entityPreview struct {
	ref  cards.Ref // the highlighted entity; zero when it has no card
	name string    // its search label, its title until looked up
	// task waits for the highlight to rest, then looks ref up.
	task task
	// failed is ref's failed lookup. It is not kept, so the highlight
	// resting on ref again retries.
	failed error
	found  expiringCache[cards.Ref, cards.Card]
}

type entityPreviewRestMsg struct{ gen uint64 }

type entityPreviewMsg struct {
	gen  uint64
	ref  cards.Ref
	card cards.Card
	err  error
}

// syncEntityPreview follows the menu's highlight, and once it rests on an
// entity whose card is not kept, looks it up.
func (m *Model) syncEntityPreview() tea.Cmd {
	p := &m.preview
	// Only an entity with a card the menu has room to draw is looked up; the
	// sync runs on resize too, so widening the terminal looks it up then.
	var ref cards.Ref
	a, ok := m.editor.SelectedAttachment()
	if r, card := entityWithCard(a); ok && card && m.editor.ShowsMenuSide() {
		ref = r
	}
	if ref == p.ref {
		return nil
	}
	p.task.stop()
	p.ref, p.name, p.failed = ref, a.Label, nil
	if ref == (cards.Ref{}) || m.engine == nil || m.searchesBlocked() {
		return nil
	}
	if _, ok := p.found.get(ref, time.Now()); ok {
		return nil
	}
	gen := p.task.gen
	return tea.Tick(entityPreviewRest, func(time.Time) tea.Msg { return entityPreviewRestMsg{gen: gen} })
}

// entityWithCard is the entity a attaches, if it has a card.
func entityWithCard(a editor.Attachment) (cards.Ref, bool) {
	ref, ok := cards.SearchRef(a.Type, a.ID)
	return ref, ok && ref.HasCard()
}

// lookUpEntityPreview looks up the entity the highlight rested on.
func (m *Model) lookUpEntityPreview(msg entityPreviewRestMsg) tea.Cmd {
	p := &m.preview
	if msg.gen != p.task.gen || p.ref == (cards.Ref{}) {
		return nil
	}
	ctx, gen := p.task.start(context.Background(), entityLookupTimeout)
	engine, ref := m.engine, p.ref
	return func() tea.Msg {
		card, err := cards.Lookup(ctx, engine, ref)
		return entityPreviewMsg{gen: gen, ref: ref, card: card, err: err}
	}
}

// apply keeps the current lookup's card, or shows its failure. Moving the
// highlight cancels a lookup, so its reply carries nothing to keep.
func (p *entityPreview) apply(msg entityPreviewMsg) {
	if msg.gen != p.task.gen {
		return
	}
	p.task.done()
	if p.failed = msg.err; msg.err == nil {
		p.found.put(msg.ref, msg.card, time.Now())
	}
}

// stop drops the lookup and the highlighted item.
func (p *entityPreview) stop() {
	p.task.stop()
	p.ref, p.name, p.failed = cards.Ref{}, "", nil
}

// shown is the card the preview shows: the one found, one that says the
// lookup runs or failed, or, while the highlight has yet to rest, the item's
// title alone.
// NOTE: a card kept past its time while the highlight rests on it falls back
// to the title until the highlight moves.
func (p *entityPreview) shown(now time.Time) (cards.Card, bool) {
	if p.ref == (cards.Ref{}) {
		return cards.Card{}, false
	}
	if card, ok := p.found.peek(p.ref, now); ok {
		return card, true
	}
	card := cards.Card{Ref: p.ref}
	switch {
	case p.failed != nil:
		card = cards.Failed(p.ref, p.failed)
	case p.task.running():
		card = cards.Pending(p.ref)
	}
	// A service's label is its name, which its tag already shows.
	if p.name != p.ref.Key {
		card.Name = p.name
	}
	return card, true
}

// entityPreviewShows reports whether a menu of items gives the preview its
// room: any item with a card does, so the list keeps its width as the
// highlight moves to one without.
func entityPreviewShows(items []editor.Candidate) bool {
	return slices.ContainsFunc(items, func(c editor.Candidate) bool {
		if c.Attachment == nil {
			return false
		}
		_, ok := entityWithCard(*c.Attachment)
		return ok
	})
}

// drawEntityPreview draws the highlighted entity's card in width cells and at
// most height rows: its title, then its body when it fits, as the dock drops
// a body that does not.
func (m *Model) drawEntityPreview(width, height int) string {
	card, ok := m.preview.shown(time.Now())
	if !ok {
		return ""
	}
	card.Prompts = nil
	sty := m.styles.Card
	title := cards.Title(card, width, sty)
	body, _ := cards.Render(card, cards.Options{Width: width, Height: height - 1}, sty)
	if body == "" || lipgloss.Height(body) > height-1 {
		return title
	}
	return title + "\n" + body
}
