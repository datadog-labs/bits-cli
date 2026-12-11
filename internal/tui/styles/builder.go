package styles

import (
	"runtime"

	"charm.land/bubbles/v2/textinput"
	glamouransi "charm.land/glamour/v2/ansi"
	glamourstyles "charm.land/glamour/v2/styles"
	"charm.land/lipgloss/v2"
)

// inputRule draws the composer edges. The default uses eighth-block glyphs so
// the ink sits at the edge of each row. Windows uses wider half-block glyphs
// aligned to the respective edges.
var (
	terminalGlyphs = glyphsForOS(runtime.GOOS)
	inputRule      = terminalGlyphs.inputRule
)

type glyphSet struct {
	inputRule           lipgloss.Border
	expanded, collapsed string
}

func glyphsForOS(goos string) glyphSet {
	if goos == "windows" {
		// Some Windows console fonts lack the eighth-block and triangle glyphs.
		return glyphSet{lipgloss.Border{Top: "▀", Bottom: "▄"}, "v", ">"}
	}
	return glyphSet{lipgloss.Border{Top: "▔", Bottom: "▁"}, "▼", "▶"}
}

// build turns semantic palette roles into the concrete styles components use.
func build(isDark bool, p palette) Theme {
	activitySpinner := Spinner{frames: brailleFrames, stepsPerFrame: spinnerStepsPerFrame}
	input := Input{
		Prompt:     prompt,
		Background: lipgloss.Color(p.surface),
		Cursor:     lipgloss.Color(p.textPrimary),
		Block: lipgloss.NewStyle().Background(lipgloss.Color(p.surface)).
			Border(inputRule, true, false, true, false).
			BorderForeground(lipgloss.Color(p.inputRule)).
			BorderBackground(lipgloss.Color(p.surface)),
		Marker: lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color(p.interactive)).Background(lipgloss.Color(p.surface)),
		// Foreground is explicit: the textarea's default Text is empty, which
		// would leave typed input on the terminal's foreground over our painted
		// surface.
		Text: lipgloss.NewStyle().
			Background(lipgloss.Color(p.surface)).
			Foreground(lipgloss.Color(p.textPrimary)),
		// Set explicitly: the textarea hardcodes ANSI 240 for the placeholder,
		// ignoring theme colors. Secondary rather than tertiary since it's the
		// only instruction the empty composer gives.
		Placeholder: lipgloss.NewStyle().
			Background(lipgloss.Color(p.surface)).
			Foreground(lipgloss.Color(p.textSecondary)),
		SweepDim:    lipgloss.Color(p.inputRule),
		SweepHot:    lipgloss.Color(p.sweepHot),
		SweepMotion: true,
		Pending:     pulse(pendingGlyph+" ", lipgloss.Color(p.interactive), lipgloss.Color(p.surface)),
		Chip:        chip(p),
	}

	text := Text{
		Primary:   lipgloss.NewStyle().Foreground(lipgloss.Color(p.textPrimary)),
		Secondary: lipgloss.NewStyle().Foreground(lipgloss.Color(p.textSecondary)),
		Tertiary:  lipgloss.NewStyle().Foreground(lipgloss.Color(p.textTertiary)),
		Link:      lipgloss.NewStyle().Foreground(lipgloss.Color(p.link)).Underline(true),
	}
	feedback := Feedback{
		Progress: lipgloss.NewStyle().Foreground(lipgloss.Color(p.interactive)),
		Error:    lipgloss.NewStyle().Foreground(lipgloss.Color(p.feedbackError)),
		Success:  lipgloss.NewStyle().Foreground(lipgloss.Color(p.feedbackSuccess)),
	}
	panel := Panel{
		Frame: lipgloss.NewStyle().
			Foreground(lipgloss.Color(p.textPrimary)).
			Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.Color(p.borderSubtle)).
			Padding(1, 2),
		Title:   text.Primary.Bold(true),
		Dismiss: text.Primary,
		Compact: text.Primary,
		// Help renders the footer hints ("↑/↓ navigate", "enter to continue"):
		// present but not something the reader has to read, so it takes the
		// tertiary level rather than secondary.
		Help:             text.Tertiary,
		MaxWidth:         112,
		HorizontalMargin: 2,
		CompactMaxWidth:  34,
		SectionGap:       1,
	}
	approvalSurface := lipgloss.Color(p.approvalSurface)
	approvalPanel := panel
	// Cleared MaxWidth spans the terminal like the splash banner rather than
	// capping like a centered dialog.
	approvalPanel.MaxWidth = 0
	// Bottom padding dropped to 0, approval only: the full-access disclaimer
	// (approval.go's actions) fills that row instead, so the panel's height is
	// unchanged. The shared Panel default is untouched.
	approvalPanel.Frame = approvalPanel.Frame.Padding(1, 2, 0, 2)
	approval := Approval{
		Panel:  approvalPanel,
		Text:   text.Secondary,
		Detail: text.Tertiary,
		Action: lipgloss.NewStyle().
			Foreground(lipgloss.Color(p.textSecondary)).
			Background(approvalSurface).
			Padding(0, 1),
		Selected: lipgloss.NewStyle().Bold(true).
			Foreground(lipgloss.Color(p.onAccent)).
			Background(lipgloss.Color(p.interactive)).
			Padding(0, 1),
		// textPrimary, not onAccent: onAccent is #FFFFFF in both palettes and
		// unreadable on light mode's #EC93A0. Bold is left off here so chip
		// can bold only the emphasis segment.
		FullAccess: lipgloss.NewStyle().
			Foreground(lipgloss.Color(p.textPrimary)).
			Background(lipgloss.Color(p.fullAccessSurface)).
			Padding(0, 1),
		// error, not the mockup's literal #EB364B, which is only ~3.3:1 on
		// light mode's background.
		Disclaimer: lipgloss.NewStyle().Foreground(lipgloss.Color(p.error)),
	}
	exitCardPanel := panel
	exitCardPanel.MaxWidth = 80
	exitCardPanel.Frame = exitCardPanel.Frame.Padding(0, 1)
	exitCard := ExitCard{
		Panel:    exitCardPanel,
		Body:     text.Secondary,
		Action:   approval.Action,
		Selected: approval.Selected,
		Text:     lipgloss.Color(p.textPrimary),
	}
	// The control is a background fill on its cells rather than a drawn
	// border, so the one-cell padding is what gives the chevron its box. It's
	// always drawn as a fixed fill, rather than blending into the row until
	// hovered.
	accordion := Accordion{
		Expanded:  terminalGlyphs.expanded,
		Collapsed: terminalGlyphs.collapsed,
		Resting: lipgloss.NewStyle().
			Foreground(lipgloss.Color(p.textSecondary)).
			Background(lipgloss.Color(p.accordionBackground)).
			Padding(0, 1),
		HoverBackground:       lipgloss.Color(p.accordionHover),
		DetailHoverBackground: lipgloss.Color(p.accordionDetailHover),
	}
	selector := Selector{
		Item:           text.Primary,
		Selected:       lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color(p.interactive)),
		Detail:         text.Secondary,
		SelectedDetail: text.Primary,
		Marker:         "  ",
		SelectedMarker: "› ",
		ColumnGap:      2,
	}
	// The dev style catalog still illustrates the earlier label-sweep options,
	// so it receives the palette without affecting compact tool rendering.
	busy := shimmerPalette{
		fg:  lipgloss.Color(p.busy),
		bg:  lipgloss.Color(p.busySurface),
		dim: lipgloss.Color(p.busyDim),
		hot: lipgloss.Color(p.busyHot),
	}

	textInput := textinput.DefaultStyles(isDark)
	textInput.Focused.Text = text.Primary
	textInput.Focused.Placeholder = text.Secondary
	textInput.Focused.Suggestion = text.Secondary
	textInput.Focused.Prompt = lipgloss.NewStyle().Foreground(lipgloss.Color(p.interactive))
	textInput.Blurred.Text = text.Primary
	textInput.Blurred.Placeholder = text.Secondary
	textInput.Blurred.Suggestion = text.Secondary
	textInput.Blurred.Prompt = text.Secondary
	textInput.Cursor.Color = lipgloss.Color(p.interactive)

	return Theme{
		IsDark:     isDark,
		Background: lipgloss.Color(p.background),

		Logo: lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color(p.interactive)),

		Input:    input,
		Text:     text,
		Feedback: feedback,
		Panel:    panel,
		Approval: approval,
		Card: Card{
			Key:            text.Secondary,
			Value:          lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color(p.interactive)),
			Plain:          text.Primary,
			Muted:          text.Secondary,
			Running:        lipgloss.NewStyle().Foreground(lipgloss.Color(p.busy)),
			OK:             feedback.Success,
			Warn:           lipgloss.NewStyle().Foreground(lipgloss.Color(p.warning)),
			Alert:          feedback.Error,
			AlertPill:      lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color(p.onAccent)).Background(lipgloss.Color(p.error)).Padding(0, 1),
			WarnPill:       lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color(p.onWarning)).Background(lipgloss.Color(p.warning)).Padding(0, 1),
			CPU:            lipgloss.NewStyle().Foreground(lipgloss.Color(p.link)),
			IOWait:         lipgloss.NewStyle().Foreground(lipgloss.Color(p.hostIOWait)),
			Load:           lipgloss.NewStyle().Foreground(lipgloss.Color(p.hostLoad)),
			Control:        lipgloss.NewStyle().Foreground(lipgloss.Color(p.link)),
			Selected:       lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color(p.onAccent)).Background(lipgloss.Color(p.interactive)),
			Button:         approval.Action,
			ButtonSelected: approval.Selected,
		},
		ExitCard:     exitCard,
		Accordion:    accordion,
		Selector:     selector,
		FollowBorder: lipgloss.Color(p.followBorder),
		Selection: Selection{
			Foreground: lipgloss.Color(p.onSelection),
			Background: lipgloss.Color(p.selectionSurface),
		},
		TextInput: textInput,
		Tabs: Tabs{
			Item: text.Primary.Padding(0, 1),
			Active: lipgloss.NewStyle().Bold(true).
				Foreground(lipgloss.Color(p.onAccent)).
				Background(lipgloss.Color(p.interactive)).
				Padding(0, 1),
		},
		Chat: Chat{
			Markdown:       markdown(isDark, p),
			MarkdownNested: nestedMarkdown(markdown(isDark, p)),
			EntityTag: EntityTag{
				Key:   glamouransi.StylePrimitive{Color: new(p.textSecondary)},
				Value: glamouransi.StylePrimitive{Color: new(p.interactive), Bold: new(true)},
			},
			MarkdownHeading: lipgloss.Color(p.secondary),
			MarkdownLink:    lipgloss.Color(p.link),
			MarkdownCodeFg:  lipgloss.Color(p.codeText),
			MarkdownCodeBg:  lipgloss.Color(p.codeSurface),
			AssistantText:   lipgloss.NewStyle().Foreground(lipgloss.Color(p.textSecondary)),
			Reasoning:       lipgloss.NewStyle().Italic(true).Foreground(lipgloss.Color(p.textSecondary)),
			ToolName:        lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color(p.interactive)),
			ToolArgument:    text.Primary,
			ToolDetail:      lipgloss.NewStyle().Foreground(lipgloss.Color(p.textTertiary)),
			// The status glyph carries the failure signal; diagnostic text is
			// readable secondary copy rather than a wall of red.
			ToolError: text.Secondary,
			Diff: Diff{
				Add:        lipgloss.NewStyle().Foreground(lipgloss.Color(p.textPrimary)).Background(lipgloss.Color(p.successSurface)),
				Del:        lipgloss.NewStyle().Foreground(lipgloss.Color(p.textPrimary)).Background(lipgloss.Color(p.errorSurface)),
				Context:    lipgloss.NewStyle().Foreground(lipgloss.Color(p.textPrimary)),
				Gutter:     lipgloss.NewStyle().Foreground(lipgloss.Color(p.textTertiary)),
				Meta:       lipgloss.NewStyle().Foreground(lipgloss.Color(p.textTertiary)),
				SyntaxDark: isDark,
			},
			// The busy surface is what makes pill() draw caps for an in-flight
			// chip; without a background it skips them and renders bare text.
			StatusRunning: lipgloss.NewStyle().Foreground(lipgloss.Color(p.busy)).Background(lipgloss.Color(p.busySurface)),
			// A succeeded tool renders as a bare glyph, so this style needs no
			// surface; giving it one would leave a chip nothing ever draws.
			StatusSuccess:       lipgloss.NewStyle().Foreground(lipgloss.Color(p.success)),
			StatusError:         lipgloss.NewStyle().Foreground(lipgloss.Color(p.error)).Background(lipgloss.Color(p.errorSurface)),
			StatusRunningLabel:  busy.shimmer("running"),
			StatusAwaitingLabel: busy.shimmer("awaiting approval"),
			StatusSweepDim:      busy.dim,
			StatusSweepHot:      busy.hot,
			Motion:              true,
			StatusSpinner:       activitySpinner,
			WidgetBox:           lipgloss.NewStyle().Background(lipgloss.Color(p.surface)),
			// Transcript labels, progress lines and the idle dot: present so nothing
			// is silently dropped, but not competing with the conversation.
			Meta:        lipgloss.NewStyle().Foreground(lipgloss.Color(p.textTertiary)),
			NoticeInfo:  lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color(p.info)),
			NoticeWarn:  lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color(p.warning)),
			NoticeError: lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color(p.critical)),
			// The marker carries the level; the message itself is ordinary prose.
			NoticeText: lipgloss.NewStyle().Foreground(lipgloss.Color(p.textSecondary)),
		},
		Editor: Editor{
			MenuFrame: lipgloss.NewStyle().
				Background(lipgloss.Color(p.background)).
				Border(lipgloss.RoundedBorder()).
				BorderForeground(lipgloss.Color(p.borderSubtle)).
				BorderBackground(lipgloss.Color(p.background)),
			MenuItem: lipgloss.NewStyle().
				Foreground(lipgloss.Color(p.textSecondary)).
				Background(lipgloss.Color(p.background)),
			MenuDetail: lipgloss.NewStyle().
				Foreground(lipgloss.Color(p.textTertiary)).
				Background(lipgloss.Color(p.background)),
			MenuSelected: lipgloss.NewStyle().Bold(true).
				Foreground(lipgloss.Color(p.interactive)).
				Background(lipgloss.Color(p.background)),
			MenuSelectedDetail: lipgloss.NewStyle().Bold(true).
				Foreground(lipgloss.Color(p.interactive)).
				Background(lipgloss.Color(p.background)),
			MenuHelp: lipgloss.NewStyle().
				Foreground(lipgloss.Color(p.textPrimary)).
				Background(lipgloss.Color(p.background)),
		},
	}
}

// chip raises attachment chips one step above the input surface they sit on.
func chip(p palette) Chip {
	base := lipgloss.NewStyle().Background(lipgloss.Color(p.surfaceRaised))
	return Chip{
		Frame:  base.Padding(0, 1),
		Type:   base.Foreground(lipgloss.Color(p.textSecondary)),
		Label:  base.Foreground(lipgloss.Color(p.textPrimary)),
		Remove: base.Foreground(lipgloss.Color(p.textSecondary)),
		Active: base.Bold(true).Foreground(lipgloss.Color(p.interactive)),
		Gap:    lipgloss.NewStyle().Background(lipgloss.Color(p.surface)),
	}
}

// markdown adapts glamour's stock config to the palette.
func nestedMarkdown(cfg glamouransi.StyleConfig) glamouransi.StyleConfig {
	cfg.Document.Margin = new(uint(0))
	return cfg
}

func markdown(isDark bool, p palette) glamouransi.StyleConfig {
	cfg := glamourstyles.LightStyleConfig
	if isDark {
		cfg = glamourstyles.DarkStyleConfig
	}
	cfg.Heading.Color = new(p.secondary)
	cfg.H6.Color = new(p.secondary)
	cfg.H1.Color = new(p.onAccent)
	cfg.H1.BackgroundColor = new(p.primary)
	cfg.Link.Color = new(p.link)
	cfg.LinkText.Color = new(p.link)
	cfg.LinkText.Underline = new(true)
	cfg.Code.Color = new(p.codeText)
	cfg.Code.BackgroundColor = new(p.codeSurface)
	return cfg
}
