package tui

import (
	"cmp"
	"context"
	"errors"
	"image"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tui/cards"
	"github.com/datadog-labs/bits-cli/internal/tui/chat"
	"github.com/datadog-labs/bits-cli/internal/tui/components"
	"github.com/datadog-labs/bits-cli/internal/tui/editor"
	"github.com/datadog-labs/bits-cli/internal/tui/styles"
)

const entityLookupTimeout = 15 * time.Second

var errEntityLookupUnavailable = errors.New("entity details are unavailable")

// entityCard shows what Datadog knows about the entity tag the user clicked.
// It docks above the composer like follow-up suggestions, and over a waiting
// ask, which it neither answers nor dismisses: the ask shows again once the
// card closes.
type entityCard struct {
	page   *entityPage  // nil while closed
	anchor chat.LinkHit // the tag that opened the card
	task   task         // the page's lookup
	// detailsTask reads the open list of monitors or incident messages.
	detailsTask task
	// controls selects among the parts of the card the last layout placed.
	controls components.ButtonRow[cards.Control]
	// pressed holds the control the user pressed until the host carries it
	// out.
	pressed *cards.Control
	// sendable shows the card's prompts: only while a message would start a
	// turn.
	sendable bool
	// focused, drawn, and dismiss are as last laid out: whether the card held
	// the keyboard and showed at all, and the cells of "ESC x".
	focused  bool
	drawn    bool
	dismiss  image.Rectangle
	panel    components.Panel
	markdown chat.NestedMarkdown
	theme    styles.Theme
	chat     chat.Styles
}

var _ components.Prompt = (*entityCard)(nil)

type entityPage struct {
	ref  cards.Ref
	card *cards.Card // nil while looking up or failed
	err  error
	// messages show in place of the card; nil shows the card.
	messages *incidentMessages
	monitors *cards.MonitorList
	// notice is shown on the card when an in-card action cannot complete.
	notice string
}

// shown is the card the page shows: the looked-up one, or a card that says
// the lookup is running or failed.
func (p *entityPage) shown() cards.Card {
	switch {
	case p.card != nil:
		return *p.card
	case p.err != nil:
		return cards.Failed(p.ref, p.err)
	}
	return cards.Pending(p.ref)
}

// entityAction is a host button. Actions take no letter keys, so typing
// always writes a message.
type entityAction uint8

const (
	entityAddToPrompt entityAction = iota
	entityOpenPage
	entityShowMessages
	entityBack
)

var entityActionLabels = [...]string{
	entityAddToPrompt:  "Add to prompt",
	entityOpenPage:     "Open in browser",
	entityShowMessages: "Show messages",
	entityBack:         "Back",
}

// actions lists the buttons the page offers, in order. While the lookup is
// still pending, no button is offered so pressing Enter immediately never
// activates Open in browser before Add to prompt lands; on failure, Open in
// browser remains available.
func (p *entityPage) actions() []entityAction {
	if p.messages != nil {
		return []entityAction{entityBack}
	}
	if p.card == nil && p.err == nil {
		return nil
	}
	var out []entityAction
	if p.card != nil {
		out = append(out, entityAddToPrompt)
	}
	if p.shown().Page != "" {
		out = append(out, entityOpenPage)
	}
	if p.card != nil && p.card.Ref.Kind == cards.Incident {
		out = append(out, entityShowMessages)
	}
	return out
}

type entityCardMsg struct {
	gen  uint64
	card cards.Card
	err  error
}

func (c *entityCard) open() bool { return c.page != nil }

func (c *entityCard) close() {
	c.task.stop()
	c.detailsTask.stop()
	c.page, c.pressed = nil, nil
}

// apply shows a lookup's result on the page that asked for it.
func (c *entityCard) apply(msg entityCardMsg) {
	if msg.gen != c.task.gen || !c.open() {
		return
	}
	c.task.done()
	if msg.err != nil {
		c.page.err = msg.err
	} else {
		c.page.card = &msg.card
	}
}

// openEntityCard opens the card on the clicked tag and gives it the
// keyboard, or closes it when it already shows that tag's entity.
func (m *Model) openEntityCard(hit chat.LinkHit) tea.Cmd {
	c := &m.entityCard
	if c.open() && c.page.ref == hit.Ref {
		m.closeEntityCard()
		return nil
	}
	c.anchor = hit
	m.promptFocused = true
	m.editor.CloseMenu()
	return m.showEntity(hit.Ref)
}

// closeEntityCard closes the card and gives the keyboard back to the
// composer, so the keys typed next cannot answer an ask the card covered.
func (m *Model) closeEntityCard() {
	if m.entityCard.open() {
		m.entityCard.close()
		m.promptFocused = false
	}
}

// showEntity shows ref on the card, in place of what it showed, and looks it
// up.
func (m *Model) showEntity(ref cards.Ref) tea.Cmd {
	c := &m.entityCard
	c.close()
	c.page = &entityPage{ref: ref}
	c.controls.Selected = cards.Control{Role: cards.Buttons}
	if ref == (cards.Ref{}) || m.catalog == nil || m.searchesBlocked() {
		c.page.err = errEntityLookupUnavailable
		return nil
	}
	ctx, gen := c.task.start(context.Background(), entityLookupTimeout)
	catalog := m.catalog
	return func() tea.Msg {
		card, err := cards.Lookup(ctx, catalog, ref)
		return entityCardMsg{gen: gen, card: card, err: err}
	}
}

// updateEntityCard applies msg to the card and carries out what the user
// pressed.
func (m *Model) updateEntityCard(msg tea.Msg) (tea.Cmd, bool) {
	c := &m.entityCard
	cmd, used := c.Update(msg)
	if ctl := c.pressed; ctl != nil {
		c.pressed = nil
		cmd = tea.Batch(cmd, m.pressEntityControl(*ctl))
	}
	// A key the card leaves unused while focused goes to the composer, which
	// takes the keyboard back, so pgup or ctrl+d still work.
	if _, key := msg.(tea.KeyPressMsg); (key && !used && c.focused) || !c.open() {
		m.promptFocused = false
	}
	return cmd, used
}

// shownCard returns the card as drawn, keeping only draft prompts while a new
// turn cannot start so control indices match what Layout placed.
func (c *entityCard) shownCard() cards.Card {
	card := c.page.shown()
	if !c.sendable {
		card.Prompts = slices.DeleteFunc(slices.Clone(card.Prompts), func(p cards.Prompt) bool { return !p.Draft })
	}
	return card
}

// pressEntityControl carries out a press on ctl of the shown card.
func (m *Model) pressEntityControl(ctl cards.Control) tea.Cmd {
	p := m.entityCard.page
	card := m.entityCard.shownCard()
	switch ctl.Role {
	case cards.Signals:
		return m.toggleAlertingMonitors()
	case cards.Monitors:
		id := p.monitors.Monitors[ctl.Index].ID
		return m.showEntity(cards.Ref{Kind: cards.Monitor, Key: strconv.FormatInt(id, 10)})
	case cards.Metrics, cards.About:
		// Not pressable.
	case cards.Context:
		return m.showEntity(card.Context[ctl.Index].Ref)
	case cards.Links:
		// The notice appends the URL, so the user sees where the link went.
		return m.openBrowser(card.Links[ctl.Index].URL, "Opened link in your browser")
	case cards.Investigations:
		if card.Investigation != nil {
			return m.showEntity(card.Investigation.Ref)
		}
	case cards.Prompts:
		if ctl.Index < 0 || ctl.Index >= len(card.Prompts) {
			return nil
		}
		prompt := card.Prompts[ctl.Index]
		if prompt.Draft {
			att := cardAttachment(card)
			attachments := append(m.editor.Attachments(), att)
			existing := m.editor.Value()
			candidate := strings.TrimSpace(prompt.Text)
			if strings.TrimSpace(existing) != "" {
				candidate = strings.TrimRight(existing, "\n") + "\n" + candidate
			}
			if isCommandDraft(candidate, attachments) {
				p.notice = "Cannot add this direction while the draft starts with a slash command."
				return nil
			}
			if !m.editor.AppendDraft(prompt.Text, att) {
				p.notice = "Draft is too long to add this direction."
				return nil
			}
			m.closeEntityCard()
			return nil
		}
		m.closeEntityCard()
		in := agent.TurnInput{
			Message: prompt.Text,
			Context: contextFromAttachments([]editor.Attachment{cardAttachment(card)}),
		}
		return m.startTurn(m.engine.StartTurn, in)
	case cards.Buttons:
		switch p.actions()[ctl.Index] {
		case entityAddToPrompt:
			// The chip shows what the next prompt is sent with; the
			// composer takes the keyboard for it.
			m.editor.AddAttachment(cardAttachment(card))
			m.closeEntityCard()
		case entityOpenPage:
			// The looked-up card names the entity by its tag even when the
			// request did not.
			tag := card.Ref.Tag()
			page := m.links().Resolve(card.Page)
			// A card opened from a link opens that link, which can name a
			// timeframe or a tab.
			if a := m.entityCard.anchor; a.URL != "" && a.Ref == p.ref {
				page = a.URL
			}
			return m.openBrowser(page, "Opened "+tag+" in your browser")
		case entityShowMessages:
			return m.showIncidentMessages()
		case entityBack:
			m.entityCard.closeMessages()
		}
	}
	return nil
}

type alertingMonitorsMsg struct {
	gen     uint64
	matches assistant.MonitorMatches
	err     error
}

func (m *Model) toggleAlertingMonitors() tea.Cmd {
	c := &m.entityCard
	if c.page.monitors != nil {
		c.detailsTask.stop()
		c.page.monitors = nil
		return nil
	}
	c.page.monitors = &cards.MonitorList{Notice: "Loading alerting monitors…"}
	ctx, gen := c.detailsTask.start(context.Background(), entityLookupTimeout)
	catalog, tag := m.catalog, c.page.card.Ref.Tag()
	return func() tea.Msg {
		matches, err := catalog.AlertingMonitors(ctx, tag)
		return alertingMonitorsMsg{gen: gen, matches: matches, err: err}
	}
}

func (c *entityCard) applyMonitors(msg alertingMonitorsMsg) {
	if msg.gen != c.detailsTask.gen || !c.open() || c.page.monitors == nil {
		return
	}
	c.detailsTask.done()
	v := c.page.monitors
	v.MonitorMatches, v.Notice = msg.matches, ""
	switch {
	case msg.err != nil:
		v.Notice = "Could not load monitors. Collapse and reopen to retry."
	case len(v.Monitors) == 0:
		v.Notice = "No monitors are currently alerting."
	}
}

// cardAttachment is the entity a card's prompts are sent with, as @ search
// would attach it.
func cardAttachment(card cards.Card) editor.Attachment {
	a := editor.Attachment{Type: card.Ref.Kind.Key(), ID: cmp.Or(card.Ref.ID, card.Ref.Key), Label: cmp.Or(card.Name, card.Ref.Key)}
	// Search knows a service by its name, not its display name: the chip
	// reads as the same service picked with @ does.
	if card.Ref.Kind == cards.Service {
		a.Label = card.Ref.Key
	}
	return a
}

func (c *entityCard) SetStyles(theme styles.Theme) {
	c.theme, c.chat = theme, chat.StylesFor(theme)
	c.panel.SetStyles(theme.Approval.Panel)
	if c.open() && c.page.messages != nil {
		c.page.messages.body = "" // drawn in the old theme
	}
}

// Placement docks the card so the composer stays in reach.
func (c *entityCard) Placement() components.Placement { return components.Docked }

// Update presses the card's controls, scrolls its messages, and closes it,
// or its messages first. A click presses at once: unlike an approval's
// buttons, none commits to anything. Text is left to the composer, so typing
// writes a message.
func (c *entityCard) Update(msg tea.Msg) (tea.Cmd, bool) {
	if !c.drawn {
		return nil, false
	}
	click, isClick := msg.(tea.MouseClickMsg)
	if isClick && click.Button == tea.MouseLeft && image.Pt(click.X, click.Y).In(c.dismiss) {
		c.close()
		return nil, true
	}
	key, isKey := msg.(tea.KeyPressMsg)
	if isKey && key.String() == "esc" && c.focused {
		if c.page.messages != nil {
			c.closeMessages()
		} else {
			c.close()
		}
		return nil, true
	}
	if v := c.page.messages; v != nil {
		if rows, ok := messagesScroll(msg, v.window); ok {
			v.window = v.window.Scrolled(rows)
			return nil, true
		}
	}
	if list := c.page.monitors; list != nil && len(list.Monitors) > 0 {
		selected := c.controls.Selected
		var delta int
		switch msg := msg.(type) {
		case tea.KeyPressMsg:
			if c.focused && (selected.Role == cards.Monitors || selected.Role == cards.Signals) {
				switch msg.String() {
				case "down":
					delta = 1
				case "up":
					delta = -1
				}
			}
		case tea.MouseWheelMsg:
			delta = wheelDirection(msg.Button)
		}
		if delta != 0 {
			index := 0
			if selected.Role == cards.Monitors {
				index = max(0, min(selected.Index+delta, len(list.Monitors)-1))
			}
			c.controls.Selected = cards.Control{Role: cards.Monitors, Index: index}
			return nil, true
		}
	}
	pressed, used := c.controls.Update(msg)
	if pressed || (isClick && used) {
		ctl := c.controls.Selected
		c.pressed = &ctl
	}
	// A focused card whose lookup runs or failed, such as a team's, has
	// nothing to press, yet the user aims Enter at it, not at the draft.
	if isKey && key.String() == "enter" && c.focused && c.page.card == nil {
		used = true
	}
	return nil, used
}

// PressableAt reports whether a click at p presses a control or closes the
// card.
func (c *entityCard) PressableAt(p image.Point) bool {
	return c.drawn && (p.In(c.dismiss) || c.controls.Covers(p))
}

// Layout draws the card in a panel, without the frame where the panel does
// not fit, or as its title alone where nothing else does. It is always
// answerable: the card never hides the chat.
func (c *entityCard) Layout(slot components.Slot) (string, bool) {
	selected := c.controls.Selected
	view, placed := c.draw(slot)
	c.controls.Place(placed, c.focused)
	// A refit that hid the selected control moved the selection: draw it
	// where it went. A selection changes no widths, so this settles.
	if c.focused && c.controls.Selected != selected {
		view, placed = c.draw(slot)
		c.controls.Place(placed, c.focused)
	}
	c.drawn = view != ""
	return view, true
}

// draw draws the card, or its messages, in slot with the current selection
// and reports where its controls landed.
func (c *entityCard) draw(slot components.Slot) (string, []components.PlacedButton[cards.Control]) {
	c.focused, c.dismiss = slot.Focused, image.Rectangle{}
	card := c.shownCard()
	o := cards.Options{Monitors: c.page.monitors, Selected: c.controls.Selected, Focused: c.focused}
	for _, a := range c.page.actions() {
		o.Buttons = append(o.Buttons, entityActionLabels[a])
	}
	sty := c.theme.Card
	const dismiss = "ESC x"
	bodyWidth, _ := c.panel.BodySize(slot.Width, slot.Height, false)
	buttonsWidth := cards.ButtonsWidth(o.Buttons, sty)
	var placed []components.PlacedButton[cards.Control]
	content := components.PanelContent{
		// The header keeps two cells between the title and "ESC x".
		Title:        cards.Title(card, max(1, bodyWidth-ansi.StringWidth(dismiss)-2), sty),
		Dismiss:      dismiss,
		FooterLeft:   c.page.notice,
		MinBodyWidth: buttonsWidth,
	}
	messages := c.page.messages
	if messages == nil {
		content.Body = func(width, height int) string {
			o.Width, o.Height = width, height
			var body string
			body, placed = cards.Render(card, o, sty)
			return body
		}
	} else {
		now := time.Now()
		content.ScrollableBody = func(width int) string { return c.messagesBody(messages, width, now) }
		content.ScrollOffset, content.ScrollHint = messages.window.Offset, "pgup/pgdown scroll"
		// The buttons end the body, as an approval's choices do.
		content.BodyFooter = func(width int) string {
			o.Width, o.Height = width, 1
			var row string
			row, placed = cards.Render(cards.Card{}, o, sty)
			return row
		}
		content.BodyFooterGap = 1
	}
	var view string
	var origin image.Point // where the controls' rows start
	width := slot.Width - 2*dockedListPadding
	if messages != nil {
		// Only the panel shows the messages; without it they do not scroll.
		messages.window.Page = 0
	}
	switch {
	case c.panel.Fits(slot.Width, slot.Height, content):
		layout := c.panel.Layout(slot.Width, slot.Height, content)
		// Centered by hand, as follow-ups are, so the hit areas are where it drew.
		offset := image.Pt((slot.Width-lipgloss.Width(layout.View))/2, 0)
		c.dismiss = layout.Dismiss.Add(offset)
		origin = layout.Body.Min.Add(offset)
		if messages != nil {
			messages.window = layout.Window
			origin.Y = layout.Body.Max.Y - 1 + offset.Y
		}
		view = lipgloss.PlaceHorizontal(slot.Width, lipgloss.Left, lipgloss.NewStyle().MarginLeft(offset.X).Render(layout.View))
	case messages == nil && slot.Height >= 2 && (width >= buttonsWidth || o.Monitors != nil):
		noticeRow := ""
		o.Width, o.Height = width, slot.Height-1
		if c.page.notice != "" && o.Height >= 2 {
			noticeRow = sty.Warn.Render(ansi.Truncate(c.page.notice, width, "…"))
			o.Height--
		}
		if o.Monitors != nil && (o.Height < 3 || width < buttonsWidth) {
			// Keep the open count and a monitor row reachable in a short dock.
			o.Buttons = nil
		}
		var body string
		body, placed = cards.Render(card, o, sty)
		lines := []string{cards.Title(card, width, sty)}
		if lipgloss.Height(body) <= o.Height {
			lines = append(lines, body)
		} else {
			placed = nil
		}
		if noticeRow != "" {
			lines = append(lines, noticeRow)
		}
		origin = image.Pt(dockedListPadding, 1)
		view = lipgloss.NewStyle().Padding(0, dockedListPadding).Render(strings.Join(lines, "\n"))
	case slot.Height >= 1 && width >= 1:
		placed = nil
		view = lipgloss.NewStyle().Padding(0, dockedListPadding).Render(cards.Title(card, width, sty))
	}
	for n := range placed {
		placed[n].At = placed[n].At.Add(origin)
	}
	return view, placed
}
