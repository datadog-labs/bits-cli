// Package styles owns the terminal UI's visual language.
package styles

import (
	"image/color"
	"sync"

	"charm.land/bubbles/v2/textinput"
	glamouransi "charm.land/glamour/v2/ansi"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

const prompt = "› "

// Input is the common visual contract for the active editor and submitted user
// messages.
type Input struct {
	Prompt     string
	Background color.Color
	Cursor     color.Color
	Block      lipgloss.Style
	Marker     lipgloss.Style
	// Text styles what the user wrote, shared by the live editor line and the
	// submitted transcript block so it doesn't change color past Enter.
	Text lipgloss.Style

	// Placeholder styles the hint shown while the composer is empty. It is a
	// theme role rather than the textarea's own default because that default is
	// a hardcoded ANSI index, identical in both modes.
	Placeholder lipgloss.Style
	// SweepDim and SweepHot are the border-sweep animation's resting and peak
	// colors, used by editor.Editor while Bits is generating a response.
	// SweepMotion lets reduced-motion themes keep the ordinary static border.
	SweepDim    color.Color
	SweepHot    color.Color
	SweepMotion bool
	// Pending is the queued prompts' marker, prompt-width and already styled.
	Pending Shimmer

	// Chip styles the attachment chips shown above the prompt, both in the
	// composer and in submitted user blocks.
	Chip Chip
}

// Chip styles one attachment chip. Every part carries the chip background
// because each is rendered separately and its reset would clear an outer one.
type Chip struct {
	Frame  lipgloss.Style
	Type   lipgloss.Style
	Label  lipgloss.Style
	Remove lipgloss.Style
	// Active replaces Label and Remove on a hovered or focused chip.
	Active lipgloss.Style
	// Gap paints the cells between chips with the surrounding surface.
	Gap lipgloss.Style
}

// PromptWidth returns the number of cells occupied by the input prompt.
func (s Input) PromptWidth() int { return ansi.StringWidth(s.Prompt) }

// ContentOffset returns the number of cells from the block's left edge to the
// first text cell. Overlay content uses it to align with typed input.
func (s Input) ContentOffset() int {
	return s.Block.GetPaddingLeft() + s.PromptWidth()
}

// EntityTag draws a tag's key and value apart, so the value, the name the
// reader looks for, stands out.
type EntityTag struct {
	Key, Value glamouransi.StylePrimitive
}

// Chat contains chat-specific styles derived from a Theme.
type Chat struct {
	Markdown glamouransi.StyleConfig
	// MarkdownNested is Markdown without the document margin, for text set
	// under a marker that already indents it.
	MarkdownNested glamouransi.StyleConfig
	// EntityTag draws an entity the assistant tagged, such as
	// service:checkout-api. It is not styled as a link: Bits handles its clicks.
	EntityTag       EntityTag
	MarkdownHeading color.Color
	MarkdownLink    color.Color
	MarkdownCodeFg  color.Color
	MarkdownCodeBg  color.Color
	AssistantText   lipgloss.Style
	Reasoning       lipgloss.Style
	ToolName        lipgloss.Style
	ToolArgument    lipgloss.Style
	ToolDetail      lipgloss.Style
	ToolError       lipgloss.Style
	Diff            Diff
	StatusRunning   lipgloss.Style
	StatusSuccess   lipgloss.Style
	StatusError     lipgloss.Style

	// StatusRunningLabel and StatusAwaitingLabel are retained for the dev-only
	// style catalog. Compact tool rendering uses StatusSpinner;
	// an approval wait is static.
	StatusRunningLabel  Shimmer
	StatusAwaitingLabel Shimmer

	// StatusSweepDim and StatusSweepHot are catalog-only sweep colors.
	StatusSweepDim color.Color
	StatusSweepHot color.Color

	// Motion is false in reduced-motion themes. Animated chat indicators check
	// it instead of inferring motion from their frame data.
	Motion bool

	// StatusSpinner is the shared glyph cycle shown in place of the static dot
	// while work is progressing (tools, thinking, or inspection groups). It is
	// deliberately not used for a tool awaiting approval, which is blocked
	// rather than busy.
	StatusSpinner Spinner

	// WidgetBox fills an inline widget's image area until its pixels arrive.
	WidgetBox lipgloss.Style

	Meta lipgloss.Style

	// NoticeInfo, NoticeWarn and NoticeError style a notice's leading marker;
	// NoticeText styles the message beside it, which carries no level of its own.
	NoticeInfo  lipgloss.Style
	NoticeWarn  lipgloss.Style
	NoticeError lipgloss.Style
	NoticeText  lipgloss.Style
}

type Diff struct {
	Add        lipgloss.Style
	Del        lipgloss.Style
	Context    lipgloss.Style
	Gutter     lipgloss.Style
	Meta       lipgloss.Style
	SyntaxDark bool
}

// Editor contains editor-specific styles derived from a Theme.
type Editor struct {
	MenuFrame          lipgloss.Style
	MenuItem           lipgloss.Style
	MenuDetail         lipgloss.Style
	MenuSelected       lipgloss.Style
	MenuSelectedDetail lipgloss.Style
	MenuHelp           lipgloss.Style
}

// Text exposes the palette's foreground levels and link treatment to components
// outside the transcript. The levels are ordered by how much attention the
// text should draw; see the palette for what each one is for.
type Text struct {
	Primary   lipgloss.Style
	Secondary lipgloss.Style
	Tertiary  lipgloss.Style
	Link      lipgloss.Style
}

// Feedback contains shared progress and outcome roles.
type Feedback struct {
	Progress lipgloss.Style
	Error    lipgloss.Style
	Success  lipgloss.Style
}

// Panel styles the reusable understated bordered surface.
type Panel struct {
	Frame   lipgloss.Style
	Title   lipgloss.Style
	Dismiss lipgloss.Style
	Compact lipgloss.Style
	Help    lipgloss.Style

	MaxWidth         int
	HorizontalMargin int
	CompactMaxWidth  int
	SectionGap       int
}

// Approval styles the docked tool-approval panel and its horizontal actions.
type Approval struct {
	Panel    Panel
	Text     lipgloss.Style
	Detail   lipgloss.Style
	Action   lipgloss.Style
	Selected lipgloss.Style
	// FullAccess is the focused fill for the "Switch to full access" choice,
	// distinct from Selected so it reads as a different kind of commitment.
	FullAccess lipgloss.Style
	// Disclaimer styles the one-row warning shown while full access is
	// focused.
	Disclaimer lipgloss.Style
}

// Card styles an entity card. Its tag draws with the colors of a tag in the
// transcript, so an entity reads the same in both.
type Card struct {
	Key, Value lipgloss.Style
	// Plain, Muted, Running, OK, Warn, and Alert draw text by the state it reports.
	Plain, Muted, Running, OK, Warn, Alert lipgloss.Style
	// AlertPill and WarnPill draw compact filled status badges.
	AlertPill, WarnPill lipgloss.Style
	CPU, IOWait, Load   lipgloss.Style
	// Control and Selected draw inline pressables: links and prompts.
	Control, Selected lipgloss.Style
	// Button and ButtonSelected draw the host's actions.
	Button, ButtonSelected lipgloss.Style
}

// ExitCard styles the centered "Exit Bits?" confirmation card.
type ExitCard struct {
	Panel    Panel
	Body     lipgloss.Style
	Action   lipgloss.Style
	Selected lipgloss.Style
	// Text stands in for unstyled cells when the screen behind the card is
	// faded.
	Text color.Color
}

// Accordion styles the disclosure control that expands and collapses a
// transcript block's detail rows.
type Accordion struct {
	// Expanded and Collapsed are the disclosure glyphs. Both are one cell wide
	// under the grapheme width model the transcript measures with, so the
	// control keeps a fixed width across states and never reflows the header.
	Expanded  string
	Collapsed string

	// Resting draws the control: a fixed background fill whose padding gives
	// the chevron its box.
	Resting lipgloss.Style

	// HoverBackground is how a hovered header row looks over the page
	// background. Rows with their own background, such as diff lines, are
	// shifted by the same amount (see components.ShadeRow).
	HoverBackground color.Color

	// DetailHoverBackground is the same for the rows below the header. It is
	// softer, so the header stands out from its content.
	DetailHoverBackground color.Color
}

// Selector styles the reusable two-column keyboard selector.
type Selector struct {
	Item           lipgloss.Style
	Selected       lipgloss.Style
	Detail         lipgloss.Style
	SelectedDetail lipgloss.Style
	Marker         string
	SelectedMarker string
	ColumnGap      int
}

// Tabs styles compact navigation with a filled active item.
type Tabs struct {
	Item   lipgloss.Style
	Active lipgloss.Style
}

// Theme is the complete set of styles for one terminal background mode.
type Theme struct {
	IsDark bool

	// Background is painted across the whole alt-screen by the root views,
	// instead of inheriting the user's terminal theme. Unconditional for now;
	// revisit if bits-cli ever gets a settings layer to opt out of it.
	Background color.Color

	// FollowBorder is the resting border of the jump-to-latest control, derived
	// from the accent the control takes on hover rather than from the panel edge.
	FollowBorder color.Color

	// Logo is the brand accent for the startup wordmark: decorative, with no
	// state or interaction behind it.
	Logo lipgloss.Style

	Input     Input
	Chat      Chat
	Editor    Editor
	Text      Text
	Feedback  Feedback
	Panel     Panel
	Approval  Approval
	Card      Card
	ExitCard  ExitCard
	Accordion Accordion
	Selector  Selector
	TextInput textinput.Styles
	Tabs      Tabs
	Selection Selection
}

// Selection paints cells the pointer has dragged over. Both colors are stated
// so the selection renders from the theme rather than from terminal defaults.
type Selection struct {
	Foreground color.Color
	Background color.Color
}

var (
	defaultDark  = sync.OnceValue(func() Theme { return build(true, darkPalette()) })
	defaultLight = sync.OnceValue(func() Theme { return build(false, lightPalette()) })
)

// Default returns the complete UI theme for a terminal background mode.
func Default(isDark bool) Theme {
	if isDark {
		return defaultDark()
	}
	return defaultLight()
}
