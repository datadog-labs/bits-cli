package chat

import (
	"fmt"
	"strings"
	"testing"
	"unicode"

	glamouransi "charm.land/glamour/v2/ansi"
	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"

	"github.com/datadog-labs/bits-cli/internal/browser"
	"github.com/datadog-labs/bits-cli/internal/textsafe"
	"github.com/datadog-labs/bits-cli/internal/tui/escape"
	"github.com/datadog-labs/bits-cli/internal/tui/styles"
)

// noTag leaves entity tags in the text style.
var noTag styles.EntityTag

// renderMarkdown renders src with entity tags in the text style.
func renderMarkdown(src string, width int, style glamouransi.StyleConfig) string {
	var r markdownRenderer
	return r.Render(src, width, style, noTag)
}

var streamedMarkdownCorpus = []string{
	"Refs &amp; &copy; &#x1b;[31m red\n\n`&#27;` ~~&#x9d;~~ <b>&#7;</b>\n\n" +
		"```\n&#x1b;[0m literal\n```\n\n| &#x1b; |\n|---|\n| &lrm; |\n\nend\n",
	"Slow `service:checkout-api` and `team:payments`, not `env:prod`.\n\n- On `host:i-0a4f`\n",
	"# Title\n\nIntro with **bold**, `code`, and a [link](https://example.com).\n\n" +
		"## Section\n\nSetext heading\n===\n\nAnother\n---\n\n" +
		"- one\n- two\n  - nested\n\n- loose after a blank line\n\n" +
		"1. first\n2. second\n\n   continued item paragraph\n\n3) other list\n\n" +
		"7. starts at seven\n8. eight\n\n" +
		"- [ ] task\n- [x] done\n\n" +
		"> quote\n> - list in quote\nlazy continuation\n\n> second quote\n\n" +
		"| a | b |\n| --- | ---: |\n| 1 | 2 |\n\n" +
		"```go\nfunc main() {\n\n\tfmt.Println(\"blank line above\")\n}\n```\n\n" +
		"~~~\ntilde fence\n~~~\n\n" +
		"    indented code\n\n    more indented code\n\n" +
		"---\n\n* * *\n\n" +
		"Term\n: definition\n\nOther term\n\n: loose definition\n\n" +
		"<div>\nhtml block\n</div>\n\n<!-- comment -->\n\nParagraph after html.\n\n" +
		"Hard  \nbreak and ~~strike~~ and https://autolink.example.com.\n\n" +
		"para\n#not a heading\n\n#\n\nEnd.\n",
	"| service | p95 |\n| --- | ---: |\n| web | 42ms |\n| api | 7ms |\n\n" +
		"Unfinished table follows.\n\n| x | y |\n",
	"Text then a fence\n\n```\nno closing fence\n\nstill code\n",
	"1. a\n\n   ```\n   code in item\n\n   more\n   ```\n\nafter\n\n- b\n\n      indented in item\n\nend\n",
	"Intro\n\nSetext heading\n===\n\nAnother\n---\n\n---\n\n* * *\n\nEnd.\n",
	"- one\n- two\n\n- loose\n\nTerm\n: def\n\nOther\n\n: loose def\n\nEnd.\n",
	"> quote\n> - item\nlazy\n\n<div>\nhtml\n</div>\n\n<!-- c -->\n\nAfter.\n",
	generatedMarkdown(2),
}

func generatedMarkdown(sections int) string {
	words := []string{"latency", "service", "p95", "deploy", "rollback", "cluster", "trace", "span"}
	sentence := func(i, n int) string {
		ws := make([]string, n)
		for k := range ws {
			ws[k] = words[(i*7+k*3)%len(words)]
		}
		ws[1] = "**" + ws[1] + "**"
		ws[3] = "`" + ws[3] + "`"
		ws[5] = "[" + ws[5] + "](https://docs.datadoghq.com)"
		return strings.Join(ws, " ") + "."
	}
	parts := []string{"# Generated"}
	for i := range sections {
		var rows []string
		for r := range 3 {
			rows = append(rows, fmt.Sprintf("| svc-%d-%d | %dms |", i, r, 10+r))
		}
		parts = append(parts,
			fmt.Sprintf("## %d. %s", i+1, sentence(i, 6)),
			sentence(i, 14)+" "+sentence(i+1, 14),
			"- "+sentence(i, 6)+"\n  - nested\n- "+sentence(i+2, 6),
			"1. "+sentence(i*3, 8)+"\n2. "+sentence(i*3+1, 8),
			"> "+sentence(i+9, 12),
			"| service | p50 |\n| --- | ---: |\n"+strings.Join(rows, "\n"),
			"```go\nfunc main() {\n\tfmt.Println(\"p95\")\n}\n```",
			"---",
		)
	}
	return strings.Join(parts, "\n\n") + "\n"
}

func assertStreamingMatchesFull(tb testing.TB, doc string, step, width int, style glamouransi.StyleConfig) bool {
	tb.Helper()
	var streamed markdownRenderer
	full := markdownRenderer{term: newMarkdownTerm(width, style, noTag), width: width, style: style, ready: true}
	settled := false
	for n := step; ; n += step {
		n = min(n, len(doc))
		src := doc[:n]
		got := streamed.Render(src, width, style, noTag)
		// Before any prefix settles, streamed.Render runs the same full renderDocument path;
		// still verify the final render so documents that never settle or reset are checked.
		if streamed.prefix.src != "" || n == len(doc) {
			raw, err := full.renderDocument(escape.MarkdownSource(src))
			if err != nil {
				tb.Fatalf("full render of %d bytes: %v", n, err)
			}
			want := strings.Trim(raw, "\n")
			if got != want {
				if g, w := markdownCells(got, width), markdownCells(want, width); g != w {
					tb.Fatalf("streamed rendering of %d bytes differs from a full render\nsource tail: %q\n got:\n%s\nwant:\n%s",
						n, src[max(0, n-80):], g, w)
				}
			}
		}
		settled = settled || streamed.prefix.src != ""
		if n == len(doc) {
			break
		}
	}
	return settled
}

func TestMarkdownRendererStreamingMatchesFullRender(t *testing.T) {
	t.Parallel()
	const width = 60
	for _, dark := range []bool{true, false} {
		style := markdownStyleConfig(dark)
		for i, doc := range streamedMarkdownCorpus {
			if dark {
				t.Run(fmt.Sprintf("safety/doc%d", i), func(t *testing.T) {
					t.Parallel()
					assertRendererOwnsEscapes(t, doc)
					assertTerminalSafe(t, renderMarkdown(doc, width, style), width)
				})
			}
			steps := []int{1, 131}
			// Run byte-by-byte streaming on focused fixtures; large docs use
			// coarser steps here and are explored further by FuzzMarkdownRendererStreaming.
			if len(doc) > 250 {
				steps = []int{37, 131}
			}
			// Block settling is theme-independent; light theme only needs coarse steps.
			if !dark {
				steps = []int{131}
			}
			for _, step := range steps {
				t.Run(fmt.Sprintf("dark=%v/doc%d/step%d", dark, i, step), func(t *testing.T) {
					t.Parallel()
					settled := assertStreamingMatchesFull(t, doc, step, width, style)
					if !settled && strings.Count(doc, "\n\n") > openMarkdownBlocks+1 {
						t.Fatal("streaming never settled a prefix")
					}
				})
			}
		}
	}
}

func FuzzMarkdownRendererStreaming(f *testing.F) {
	// TestMarkdownRendererStreamingMatchesFullRender already exercises the full
	// corpus; seed only compact representative docs plus edge-case constructs so
	// regular `go test` runs stay fast while `go test -fuzz` still has full
	// grammar coverage to mutate from.
	f.Add(streamedMarkdownCorpus[0], uint8(63))
	f.Add(streamedMarkdownCorpus[7], uint8(63))
	f.Add("intro\n\n[ref][1]\n\npara\n\n[1]: https://example.com\n", uint8(1))
	f.Add("> > nested\n>\n> ```\n> code\n> ```\n\nafter\n\nend\n", uint8(1))
	f.Add("a\n\n<b>hi</b>\n\n<span></span>\n\nb\n", uint8(1))
	f.Add("Forged "+forgedHyperlink+"\n\n`"+forgedHyperlink+"`\n\n<b>&#27[1m</b>\n", uint8(1))
	style := markdownStyleConfig(true)
	f.Fuzz(func(t *testing.T, doc string, step uint8) {
		if len(doc) == 0 || len(doc) > 1024 {
			return
		}
		assertStreamingMatchesFull(t, doc, int(step)%64+1, 60, style)
		assertRendererOwnsEscapes(t, doc)
		assertTerminalSafe(t, renderMarkdown(doc, 60, style), 60)
	})
}

// assertRendererOwnsEscapes checks the trust StyledMultiline places in the
// renderer. Without styles the renderer emits only hyperlinks to the
// document's own links, so any other escape came from the input.
func assertRendererOwnsEscapes(t *testing.T, doc string) {
	t.Helper()
	targets := markdownLinkTargets(escape.MarkdownSource(doc))
	out := renderMarkdown(doc, 1<<16, glamouransi.StyleConfig{})
	for rest := out; ; {
		i := strings.IndexByte(rest, '\x1b')
		if i < 0 {
			return
		}
		rest = rest[i:]
		// StyledMultiline keeps OSC 8 only when its body has no controls.
		n := strings.IndexAny(rest[1:], "\x07\x1b") + 1
		if !strings.HasPrefix(rest, "\x1b]8;") || n == 0 {
			t.Fatalf("unstyled render emitted an escape the renderer does not own at %q in %q", rest, out)
		}
		params, url, _ := strings.Cut(rest[len("\x1b]8;"):n], ";")
		if url != "" && !targets[url] {
			t.Fatalf("unstyled render links to %q (params %q), which the document does not link: %q", url, params, out)
		}
		rest = rest[n+1:]
	}
}

// assertTerminalSafe checks what the transcript needs from any render: lines
// fit the width, visible text holds no controls, and no style or hyperlink
// stays open past its line.
func assertTerminalSafe(t *testing.T, out string, width int) {
	t.Helper()
	for y, line := range strings.Split(out, "\n") {
		// Trailing padding may overflow: the transcript clips it unseen.
		if w := ansi.StringWidth(strings.TrimRight(ansi.Strip(line), " ")); w > width {
			t.Errorf("line %d is %d cells wide, over %d: %q", y, w, width, line)
		}
		for _, r := range ansi.Strip(line) {
			if unicode.IsControl(r) || textsafe.IsBidiControl(r) {
				t.Errorf("line %d shows control %U: %q", y, r, line)
			}
		}
		styled, linked := false, false
		for rest := line; ; {
			i := strings.IndexByte(rest, '\x1b')
			if i < 0 {
				break
			}
			rest = rest[i:]
			// StyledMultiline leaves only SGR and control-free OSC 8 sequences.
			if body, ok := strings.CutPrefix(rest, "\x1b]8;"); ok {
				n := strings.IndexAny(body, "\x07\x1b")
				_, url, _ := strings.Cut(body[:n], ";")
				linked = url != ""
				rest = body[n+1:]
				continue
			}
			n := strings.IndexByte(rest, 'm') + 1
			styled = rest[:n] != "\x1b[m" && rest[:n] != "\x1b[0m"
			rest = rest[n:]
		}
		if styled || linked {
			t.Errorf("line %d leaves styled=%v linked=%v open: %q", y, styled, linked, line)
		}
	}
}

// markdownLinkTargets lists where the document's links, autolinks, and images
// point, as the renderer resolves them.
func markdownLinkTargets(src string) map[string]bool {
	source := []byte(src)
	doc := goldmark.New(goldmark.WithExtensions(extension.GFM, extension.DefinitionList)).Parser().Parse(text.NewReader(source))
	targets := map[string]bool{}
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := n.(type) {
		case *ast.Link:
			targets[browser.Links{}.Resolve(string(util.UnescapePunctuations(n.Destination)))] = true
		case *ast.Image:
			targets[string(n.Destination)] = true
		case *ast.AutoLink:
			targets[string(n.URL(source))] = true
			targets["mailto:"+string(n.URL(source))] = true
		}
		return ast.WalkContinue, nil
	})
	return targets
}

func markdownCells(s string, width int) string {
	var b strings.Builder
	for y, line := range strings.Split(s, "\n") {
		buf := uv.NewScreenBuffer(width+8, 1)
		uv.NewStyledString(line).Draw(buf, buf.Bounds())
		var row strings.Builder
		for x := range width + 8 {
			c := buf.CellAt(x, 0)
			switch {
			case c == nil || c.Width == 0:
			case strings.TrimSpace(c.Content) == "" && c.Style.Bg == nil &&
				c.Style.Underline == 0 && c.Style.Attrs&(uv.AttrReverse|uv.AttrStrikethrough) == 0:
				row.WriteString(" ")
			default:
				row.WriteString(c.Style.Styled(c.Content))
			}
		}
		fmt.Fprintf(&b, "%3d|%s\n", y, strings.TrimRight(row.String(), " "))
	}
	return b.String()
}

func TestSettledMarkdown(t *testing.T) {
	for _, test := range []struct {
		name, src, settled string
	}{
		{"too few blocks", "# a\n\nb\n", ""},
		{"keeps two open", "# a\n\nb\n\nc\n", "# a\n\n"},
		{"partial line not parsed", "# a\n\nb\n\nc\n\n#", "# a\n\n"},
		{"partial heading marker", "# a\n\nb\n#", ""},
		{"fence with blank lines", "a\n\n```\nx\n\ny\n\nz\n", ""},
		{"closed fence", "a\n\n```\nx\n\ny\n```\n\nb\n\nc\n", "a\n\n```\nx\n\ny\n```\n\n"},
		{"loose list is one block", "- a\n\n- b\n\nc\n\nd\n", "- a\n\n- b\n\n"},
		{"definition list starts at its term", "p\n\nTerm\n: def\n\nq\n\nr\n", "p\n\nTerm\n: def\n\n"},
		{"html block stays with its neighbours", "a\n\n<div>\nx\n</div>\n\nb\n\nc\n\nd\n", "a\n\n<div>\nx\n</div>\n\nb\n\n"},
		{"indented block", "a\n\n    code\n\nb\n\nc\n", "a\n\n    code\n\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			n, _ := settledMarkdown(test.src)
			if got := test.src[:n]; got != test.settled {
				t.Fatalf("settled %q, want %q", got, test.settled)
			}
		})
	}
}

func TestMarkdownRendererResetsPrefixForUnrelatedSource(t *testing.T) {
	style := markdownStyleConfig(true)
	doc := generatedMarkdown(3)
	var r markdownRenderer
	r.Render(doc, 60, style, noTag)
	if r.prefix.src == "" {
		t.Fatal("rendering a multi-block document settled nothing")
	}
	other := "# Other\n\nunrelated\n"
	if got, want := r.Render(other, 60, style, noTag), renderMarkdown(other, 60, style); got != want {
		t.Fatalf("unrelated source reused a stale prefix\n got=%q\nwant=%q", got, want)
	}

	withRef := doc + "\n[docs]: https://example.com\n"
	if got, want := r.Render(withRef, 60, style, noTag), renderMarkdown(withRef, 60, style); got != want {
		t.Fatalf("reference definition rendered from parts\n got=%q\nwant=%q", got, want)
	}
	if r.prefix.src != "" {
		t.Fatal("a document with reference definitions kept a settled prefix")
	}
}

func TestRenderMarkdownMatchesInternal(t *testing.T) {
	src := "# Title\n\nHello **world**."
	got := RenderMarkdown(src, 40, true)
	want := renderMarkdown(src, 40, markdownStyleConfig(true))
	if got != want {
		t.Fatalf("RenderMarkdown != internal renderMarkdown\n got=%q\nwant=%q", got, want)
	}
	if !strings.Contains(got, "Title") {
		t.Fatalf("expected heading text in output, got %q", got)
	}
}

func TestMarkdownRendererReusesSetupForWidthAndTheme(t *testing.T) {
	dark := markdownStyleConfig(true)
	light := markdownStyleConfig(false)
	var r markdownRenderer
	r.Render("one", 80, dark, noTag)
	first := r.term
	r.Render("two", 80, dark, noTag)
	if first == nil || r.term != first {
		t.Fatal("unchanged width/theme rebuilt the Markdown renderer")
	}

	r.Render("wide", 100, dark, noTag)
	wide := r.term
	if wide == first {
		t.Fatal("width change reused a renderer with stale wrapping")
	}
	r.Render("light", 100, light, noTag)
	if r.term == wide {
		t.Fatal("theme change reused a renderer with stale styles")
	}

	r.Render("| A | B |\n|---|---|\n| one | two |", 100, light, noTag)
	var fresh markdownRenderer
	const plain = "plain text after a structured block"
	if got, want := r.Render(plain, 100, light, noTag), fresh.Render(plain, 100, light, noTag); got != want {
		t.Fatalf("reused renderer output = %q, want fresh output %q", got, want)
	}
}

func TestMarkdownRendererPreservesSourceSemantics(t *testing.T) {
	style := markdownStyleConfig(true)
	for _, test := range []struct {
		name, input, equivalent string
	}{
		// A tab at the end of a source line is not Markdown's two-space hard
		// break. Replacing it with four spaces before parsing would add one.
		{"tab", "first\t\nsecond", "first\nsecond"},
		// CRLF is one line ending. Replacing CR with a space would turn the
		// existing trailing space into a two-space hard break.
		{"crlf", "first \r\nsecond", "first \nsecond"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := ansi.Strip(renderMarkdown(test.input, 80, style))
			want := ansi.Strip(renderMarkdown(test.equivalent, 80, style))
			if got != want {
				t.Fatalf("input changed Markdown parsing\n got=%q\nwant=%q", got, want)
			}
			if strings.Contains(got, "\t") || strings.Contains(got, "\r") {
				t.Fatalf("rendered Markdown retained a layout control: %q", got)
			}
		})
	}
}

// A tab counts as its rendered width when the renderer wraps prose.
func TestMarkdownRendererWrapsTabsAtTheirWidth(t *testing.T) {
	doc := strings.Repeat("word ", 9) + "x\tlast " + strings.Repeat("word ", 4)
	assertTerminalSafe(t, renderMarkdown(doc, 60, markdownStyleConfig(true)), 60)
}

func TestMarkdownRendererEscapesControlsBeforeRendering(t *testing.T) {
	rendered := renderMarkdown("safe\x1b]0;unsafe\x07\rtext\u009b31m", 80, markdownStyleConfig(true))
	for _, control := range []string{"\x1b]0;unsafe", "\x07", "\r", "\u009b"} {
		if strings.Contains(rendered, control) {
			t.Fatalf("rendered Markdown retained source control %q: %q", control, rendered)
		}
	}
	plain := ansi.Strip(rendered)
	for _, want := range []string{"␛]0;unsafe␇", "␍", `\u009B`} {
		if !strings.Contains(plain, want) {
			t.Errorf("rendered Markdown missing %q: %q", want, plain)
		}
	}
}

// forgedHyperlink is model text whose references decode to an OSC 8 link.
const forgedHyperlink = "&#x1b;]8;bits-entity=service%3Aevil;https://evil.example&#x07;click&#x1b;]8;;&#x07;"

func TestMarkdownRendererKeepsControlReferencesLiteral(t *testing.T) {
	for _, test := range []struct{ name, input string }{
		{"text", "Forged " + forgedHyperlink},
		{"heading", "# " + forgedHyperlink},
		{"emphasis", "*" + forgedHyperlink + "*"},
		{"code span", "`" + forgedHyperlink + "`"},
		{"strikethrough", "~~" + forgedHyperlink + "~~"},
		{"link title", "[" + forgedHyperlink + "](https://example.com)"},
		{"table cell", "| a |\n|---|\n| " + forgedHyperlink + " |"},
		{"inline html", "<b>" + forgedHyperlink + "</b>"},
		{"html block", "<div>\n" + forgedHyperlink + "\n</div>"},
		{"code block", "```\n" + forgedHyperlink + "\n```"},
	} {
		t.Run(test.name, func(t *testing.T) {
			rendered := renderMarkdown(test.input, 200, markdownStyleConfig(true))
			if strings.Contains(rendered, "https://evil.example\x07") {
				t.Fatalf("rendered Markdown decoded a forgedHyperlink hyperlink: %q", rendered)
			}
			if plain := ansi.Strip(rendered); !strings.Contains(plain, forgedHyperlink) {
				t.Errorf("rendered Markdown = %q, want it to contain %q", plain, forgedHyperlink)
			}
		})
	}
}

func TestMarkdownRendererKeepsTableEmailAutolinksInTheirCells(t *testing.T) {
	const source = "| User | Views |\n|---|---|\n| <ada@example.com> | 42 |"
	plain := ansi.Strip(renderMarkdown(source, 80, markdownStyleConfig(true)))

	if strings.Contains(plain, "[1]:") {
		t.Fatalf("table link rendered as a footnote instead of inline: %q", plain)
	}
	for _, line := range strings.Split(plain, "\n") {
		if strings.Contains(line, "ada@example.com") && strings.Contains(line, "42") {
			return
		}
	}
	t.Fatalf("table link and its value did not share a row: %q", plain)
}

func TestMarkdownRendererShowsOnlyLinkTitles(t *testing.T) {
	const url = "https://docs.datadoghq.com/a?b=1&lt=2"
	for name, source := range map[string]string{
		"paragraph": "See [the docs](" + url + ") now.",
		"emphasis":  "**See [the docs](" + url + ")** now.",
		"table":     "| a |\n|---|\n| [the docs](" + url + ") |",
		"reference": "See [the docs][ref].\n\n[ref]: " + url,
	} {
		t.Run(name, func(t *testing.T) {
			out := renderMarkdown(source, 80, markdownStyleConfig(true))
			if plain := ansi.Strip(out); !strings.Contains(plain, "the docs") || strings.Contains(plain, "https://") {
				t.Fatalf("link should render only its title: %q", plain)
			}
			if !strings.Contains(out, "\x1b]8;id=") || !strings.Contains(out, ";"+url+"\a") {
				t.Fatalf("link title is not hyperlinked to %q: %q", url, out)
			}
		})
	}
}

func TestMarkdownLinkTitlePreservesFormatting(t *testing.T) {
	for _, title := range []string{"**bold**", "*italic*", "~~strike~~", "`code`", "&amp;lt;", `escaped \*star`, "line\nbreak"} {
		t.Run(title, func(t *testing.T) {
			style := markdownStyleConfig(true)
			style.LinkText = style.Text
			got := renderMarkdown("["+title+"](https://example.com)", 80, style)
			want := renderMarkdown(title, 80, style)
			if markdownCells(got, 80) != markdownCells(want, 80) {
				t.Fatalf("link title lost formatting\ngot: %q\nwant: %q", got, want)
			}
		})
	}
}

func TestMarkdownTableLinkPreservesLiteralBackslash(t *testing.T) {
	const src = "| a |\n|---|\n| [" + `escaped \\*star` + "](https://example.com) |"
	plain := ansi.Strip(renderMarkdown(src, 80, markdownStyleConfig(true)))
	if !strings.Contains(plain, `escaped \*star`) {
		t.Fatalf("link title lost its literal backslash: %q", plain)
	}
}

func TestMarkdownLinkTitleUsesDestination(t *testing.T) {
	for title, want := range map[string]string{
		"":                        "https://outer.example",
		"<https://inner.example>": "https://inner.example",
		"<ops@example.com>":       "ops@example.com",
		"**<https://inner.example>** and <ops@example.com>": "https://inner.example and ops@example.com",
	} {
		for _, context := range []string{"%s", "| link |\n|---|\n| %s |"} {
			t.Run(fmt.Sprintf("%s/%s", title, context), func(t *testing.T) {
				src := fmt.Sprintf(context, "["+title+"](https://outer.example)")
				out := renderMarkdown(src, 100, markdownStyleConfig(true))
				if plain := ansi.Strip(out); !strings.Contains(plain, want) {
					t.Fatalf("rendered %q, want title %q", plain, want)
				}
				linked := 0
				for _, line := range strings.Split(out, "\n") {
					buf := uv.NewScreenBuffer(100, 1)
					uv.NewStyledString(line).Draw(buf, buf.Bounds())
					for x := range 100 {
						c := buf.CellAt(x, 0)
						if c == nil || c.Link.URL == "" {
							continue
						}
						linked++
						if c.Link.URL != "https://outer.example" {
							t.Fatalf("title character %q links to %q", c.Content, c.Link.URL)
						}
					}
				}
				if linked == 0 {
					t.Fatal("title has no hyperlink")
				}
			})
		}
	}
}

func TestMarkdownLinkInsideStrikethroughPreservesStyle(t *testing.T) {
	const src = "~~before [docs](https://example.com) after~~"
	out := renderMarkdown(src, 80, markdownStyleConfig(true))
	if got := strings.TrimSpace(ansi.Strip(out)); got != "before docs after" {
		t.Fatalf("unexpected strikethrough text: %q", got)
	}
	for _, line := range strings.Split(out, "\n") {
		buf := uv.NewScreenBuffer(80, 1)
		uv.NewStyledString(line).Draw(buf, buf.Bounds())
		for x := range 80 {
			c := buf.CellAt(x, 0)
			if c == nil || strings.TrimSpace(c.Content) == "" {
				continue
			}
			if c.Style.Attrs&uv.AttrStrikethrough == 0 || c.Style.Fg == nil {
				t.Fatalf("character %q lost its surrounding style: %+v", c.Content, c.Style)
			}
		}
	}
}

func TestMarkdownImageLabelWithLinkPreservesEntities(t *testing.T) {
	const src = "![use [A & B](https://docs.example)](https://image.example)"
	out := renderMarkdown(src, 100, markdownStyleConfig(true))
	plain := ansi.Strip(out)
	if !strings.Contains(plain, "use A & B") || strings.Contains(plain, "&amp;") {
		t.Fatalf("image label changed: %q", plain)
	}
	if strings.Contains(out, "https://docs.example") {
		t.Fatalf("image label acquired an embedded hyperlink: %q", out)
	}
}

// The hyperlink of a root-relative link, inline or by reference, names the
// page on the org's site or the workspace file, while the title stays as
// written.
func TestMarkdownLinksResolveRootRelative(t *testing.T) {
	const origin = "https://acme.ap1.datadoghq.com"
	r := markdownRenderer{links: browser.Links{Origin: origin, Workspace: "/ws"}}
	out := r.Render("[tile](/dashboard/abc?tile_focus=w1#g), [main](/ws/a\\(b\\).go#L3) and [monitors][r].\n\n[r]: /monitors/", 80, markdownStyleConfig(true), noTag)
	for _, url := range []string{origin + "/dashboard/abc?tile_focus=w1#g", "file:///ws/a%28b%29.go", origin + "/monitors/"} {
		if !strings.Contains(out, ";"+url+"\a") {
			t.Errorf("no hyperlink to %q: %q", url, out)
		}
	}
	if plain := strings.TrimSpace(ansi.Strip(out)); plain != "tile, main and monitors." {
		t.Errorf("titles = %q", plain)
	}
}

// Entity tags render as their text, out of code, with a hyperlink that
// carries the entity without a URL, even where the origin is known; other
// code, and tags in tables, stays code.
func TestMarkdownRendersEntityTags(t *testing.T) {
	const origin = "https://acme.datadoghq.com"
	for _, tc := range []struct {
		name, src, plain, link string
	}{
		{"service", "Slow `service:checkout-api` now.", "Slow service:checkout-api now.", "\x1b]8;bits-entity=service%3Acheckout-api;\a"},
		{"host", "On `host:i-0a4f`.", "On host:i-0a4f.", "\x1b]8;bits-entity=host%3Ai-0a4f;\a"},
		{"team", "Ask `team:payments`.", "Ask team:payments.", "\x1b]8;bits-entity=team%3Apayments;\a"},
		{"bold", "**Ask `team:payments` now**", "Ask team:payments now", "bits-entity=team%3Apayments"},
		{"other key", "In `env:prod`.", "env:prod", ""},
		{"empty value", "A `service:` tag.", "service:", ""},
		{"spaces", "A `service:a b` phrase.", "service:a b", ""},
		{"table cell", "| s |\n|---|\n| `service:checkout-api` |", "service:checkout-api", ""},
		{"unclosed", "Slow `service:checkout-api", "Slow `service:checkout-api", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := markdownRenderer{links: browser.Links{Origin: origin}}
			out := r.Render(tc.src, 80, markdownStyleConfig(true), noTag)
			if plain := strings.TrimSpace(ansi.Strip(out)); !strings.Contains(plain, tc.plain) {
				t.Errorf("text = %q, want %q", plain, tc.plain)
			}
			if tc.link == "" && strings.Contains(out, refParamKey) {
				t.Errorf("rendered a tag: %q", out)
			}
			if tc.link != "" && !strings.Contains(out, tc.link) {
				t.Errorf("no tag hyperlink %q: %q", tc.link, out)
			}
		})
	}
}

// A tag in a heading keeps the heading's background, as a link title does.
func TestMarkdownEntityTagPreservesHeadingBackground(t *testing.T) {
	sty := DefaultStyles(true)
	var r markdownRenderer
	out := r.Render("# Slow `service:checkout-api` here", 80, sty.Markdown, sty.EntityTag)
	buf := uv.NewScreenBuffer(80, 1)
	uv.NewStyledString(strings.Split(out, "\n")[0]).Draw(buf, buf.Bounds())
	var heading, key, value uv.Style
	for x := range 80 {
		switch c := buf.CellAt(x, 0); c.Content {
		case "S":
			heading = c.Style
		case "v":
			key = c.Style
		case "k":
			value = c.Style
		}
	}
	if heading.Bg == nil || key.Bg != heading.Bg || value.Bg != heading.Bg {
		t.Fatalf("tag backgrounds = %v, %v, want the heading's %v: %q", key.Bg, value.Bg, heading.Bg, out)
	}
}

// A tag draws its key and value in the theme's tag styles, not the link
// style: the terminal must not read it as a link.
func TestMarkdownEntityTagStyle(t *testing.T) {
	sty := DefaultStyles(true)
	var r markdownRenderer
	out := r.Render("Slow `service:checkout-api`.", 80, sty.Markdown, sty.EntityTag)
	buf := uv.NewScreenBuffer(80, 1)
	line := strings.Split(out, "\n")[0]
	uv.NewStyledString(line).Draw(buf, buf.Bounds())
	tag := strings.Index(ansi.Strip(line), "service:")
	for _, tc := range []struct {
		x     int
		color *string
		bold  bool
	}{
		{tag, sty.EntityTag.Key.Color, false},
		{tag + len("service:"), sty.EntityTag.Value.Color, true},
	} {
		c := buf.CellAt(tc.x, 0)
		if c.Style.Fg != lipgloss.Color(*tc.color) || (c.Style.Attrs&uv.AttrBold != 0) != tc.bold || c.Style.Underline != uv.UnderlineNone {
			t.Errorf("cell %d %q style = %+v, want fg %v, bold %v, no underline", tc.x, c.Content, c.Style, *tc.color, tc.bold)
		}
	}
}
