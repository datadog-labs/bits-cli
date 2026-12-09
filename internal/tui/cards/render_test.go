package cards

import (
	"slices"
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tui/components"
	"github.com/datadog-labs/bits-cli/internal/tui/styles"
)

var sty = styles.Default(true).Card

// checkout fills every role, one row each at width 60 but signals and
// prompts (two): 9 rows tight, 13 with a blank row between its 5 blocks.
// Blank rows go after links, prose, and the second prompt.
var checkout = Card{
	Ref:     Ref{Kind: Service, Key: "checkout-api"},
	Status:  &Status{Text: "critical", Tone: Alert},
	Signals: []Span{{Text: "2 alerting service health monitors", Tone: Alert}, {Text: "3 new issues", Tone: Warn}},
	Metrics: []Metric{{Value: "42.5", Unit: "req/s"}, {Value: "1.8%", Unit: "errors"}, {Value: "812ms", Unit: "p95"}},
	Context: []Span{{Ref: Ref{Kind: Team, Key: "checkout"}}, {Text: "web", Tone: Muted}, {Text: "tier 1", Tone: Muted}},
	About:   "Checkout, carts, and payments.",
	Links:   []assistant.Link{{Name: "Runbook", URL: "https://wiki.example/run"}, {Name: "Repo", URL: "git@example:shop"}},
	Prompts: []Prompt{{Text: "Why is checkout-api critical?"}, {Text: "What changed in checkout-api?"}},
}

var buttons = []string{"Copy tag", "Open in browser"}

// roleText names one row of each role of checkout.
var roleText = map[Role]string{
	Signals: "! 2 alerting service health monitors",
	Metrics: "42.5 req/s   1.8% errors   812ms p95",
	Context: "team:checkout › · web · tier 1",
	About:   "Checkout, carts, and payments.",
	Links:   "Runbook ↗ · Repo ↗",
	Prompts: "› Why is checkout-api critical?",
	Buttons: " Copy tag ",
}

func TestRenderFitsByRole(t *testing.T) {
	for _, tc := range []struct {
		height int
		rows   int    // rows drawn
		gone   []Role // roles with no row left
		air    bool
		extra  string // a row that must be present
		absent string // a row that must be gone
	}{
		{height: 13, rows: 13, air: true, extra: "› What changed"},
		{height: 12, rows: 11, air: true, gone: []Role{Links}},
		{height: 10, rows: 10, air: true, gone: []Role{Links, About}},
		{height: 9, rows: 9, air: true, gone: []Role{Links, About}, absent: "› What changed"},
		{height: 8, rows: 6, gone: []Role{Links, About}, extra: "! 3 new issues"},
		{height: 5, rows: 5, gone: []Role{Links, About, Context}},
		{height: 4, rows: 4, gone: []Role{Links, About, Context, Metrics}},
		{height: 3, rows: 3, gone: []Role{Links, About, Context, Metrics, Prompts}, extra: "! 3 new issues"},
		{height: 2, rows: 2, gone: []Role{Links, About, Context, Metrics, Prompts}, absent: "! 3 new issues"},
		{height: 1, rows: 2, gone: []Role{Links, About, Context, Metrics, Prompts}, absent: "! 3 new issues"},
	} {
		out, _ := Render(checkout, Options{Width: 60, Height: tc.height, Buttons: buttons}, sty)
		lines := strings.Split(ansi.Strip(out), "\n")
		if len(lines) != tc.rows {
			t.Errorf("height %d: %d rows, want %d:\n%s", tc.height, len(lines), tc.rows, ansi.Strip(out))
			continue
		}
		if slices.Contains(lines, "") != tc.air {
			t.Errorf("height %d: blank rows %v, want %v:\n%s", tc.height, !tc.air, tc.air, ansi.Strip(out))
		}
		for role, prefix := range roleText {
			present := slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, prefix) })
			if present == slices.Contains(tc.gone, role) {
				t.Errorf("height %d: role %d present %v:\n%s", tc.height, role, present, ansi.Strip(out))
			}
		}
		if tc.extra != "" && !strings.Contains(ansi.Strip(out), tc.extra) {
			t.Errorf("height %d: no %q:\n%s", tc.height, tc.extra, ansi.Strip(out))
		}
		if tc.absent != "" && strings.Contains(ansi.Strip(out), tc.absent) {
			t.Errorf("height %d: has %q:\n%s", tc.height, tc.absent, ansi.Strip(out))
		}
	}
}

// At a narrow width the context wraps, prompts and long prose cut, and no
// row is wider than the body.
func TestRenderNarrow(t *testing.T) {
	c := checkout
	c.About = strings.Repeat("Checkout, carts, and payments. ", 4)
	c.Links = append(c.Links, assistant.Link{Name: "Dashboard", URL: "https://x/d"}, assistant.Link{Name: "Docs", URL: "https://x/docs"})
	out, _ := Render(c, Options{Width: 24, Height: 40, Buttons: buttons[:1]}, sty)
	plain := ansi.Strip(out)
	for _, row := range strings.Split(plain, "\n") {
		if ansi.StringWidth(row) > 24 {
			t.Errorf("row %q is wider than 24", row)
		}
	}
	for _, want := range []string{"team:checkout › · web\ntier 1\n", "› Why is checkout-api c…\n", "! 2 alerting service he…\n"} {
		if !strings.Contains(plain, want) {
			t.Errorf("no %q in:\n%s", want, plain)
		}
	}
	if n := strings.Count(plain, "↗"); n != 2 || !strings.Contains(plain, "Runbook ↗ · Repo ↗\n") {
		t.Errorf("links take more than a row (%d shown):\n%s", n, plain)
	}
	if !strings.Contains(plain, "\nCheckout, carts, and\npayments. Checkout,…\n\n") {
		t.Errorf("about is not cut to 2 rows:\n%s", plain)
	}
}

func TestRenderHostMetrics(t *testing.T) {
	c := Card{
		Ref:          Ref{Kind: Host, Key: "web-1"},
		metricWindow: "15 min",
		Metrics: []Metric{
			{reading: &metricReading{cpuUsage, 0}},
			{reading: &metricReading{ioWait, 24}},
			{reading: &metricReading{loadAverage, 0.75}},
		},
		Context: []Span{{Text: "last reported 40s ago", Tone: Muted}},
	}
	for _, tc := range []struct {
		name          string
		width, height int
		meters        bool
		ioWait, load  bool
	}{
		{"room for meters", 60, 10, true, true, true},
		{"short card keeps the numbers", 60, 3, false, true, true},
		{"narrow card keeps the numbers", 36, 10, false, true, true},
		{"short and narrow card keeps the first metrics and report age", 36, 3, false, true, false},
		{"smallest body keeps a metric and the browser action", 20, 3, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, _ := Render(c, Options{Width: tc.width, Height: tc.height, Buttons: []string{"Open in browser"}}, sty)
			plain := ansi.Strip(out)
			for _, want := range []string{"15 min", "CPU 0%", "last reported", "Open in browser"} {
				if !strings.Contains(plain, want) {
					t.Errorf("no %q in:\n%s", want, plain)
				}
			}
			if strings.Contains(plain, "I/O wait 24%") != tc.ioWait {
				t.Errorf("I/O wait visibility, want %t:\n%s", tc.ioWait, plain)
			}
			if strings.Contains(plain, "Load 0.75") != tc.load {
				t.Errorf("load visibility, want %t:\n%s", tc.load, plain)
			}
			if tc.meters {
				if !strings.Contains(plain, "CPU 0% [..........]") || !strings.Contains(plain, "I/O wait 24% [##........]") {
					t.Errorf("incorrect meters:\n%s", plain)
				}
			} else if strings.ContainsRune(plain, '[') {
				t.Errorf("meters used space reserved for the other details:\n%s", plain)
			}
			rows := strings.Split(plain, "\n")
			if len(rows) > tc.height {
				t.Errorf("card too tall:\n%s", plain)
			}
			for _, row := range rows {
				if ansi.StringWidth(row) > tc.width {
					t.Errorf("row too wide: %q", row)
				}
			}
		})
	}
	t.Run("a missing first reading cannot leave the window alone", func(t *testing.T) {
		c.Metrics = c.Metrics[1:] // the host did not report CPU
		out, _ := Render(c, Options{Width: 19, Height: 3, Buttons: []string{"Open in browser"}}, sty)
		plain := ansi.Strip(out)
		if !strings.Contains(plain, "I/O wait 24%") || strings.Contains(plain, "15 min") {
			t.Errorf("the first reading must take priority over the window label:\n%s", plain)
		}
	})
}

// Each placed control covers its own label where it is drawn, in reading
// order, and only https links press.
func TestRenderPlacesControls(t *testing.T) {
	c := checkout
	// Wide runes take two cells: controls after them must still line up.
	c.Context = append([]Span{{Text: "決済", Tone: Muted}}, c.Context...)
	for _, width := range []int{60, 30} {
		out, placed := Render(c, Options{Width: width, Height: 40, Buttons: buttons}, sty)
		lines := strings.Split(ansi.Strip(out), "\n")
		labels := map[Control]string{
			{Context, 1}: "team:checkout ›",
			{Links, 0}:   "Runbook ↗",
			{Prompts, 0}: "› Why is",
			{Prompts, 1}: "› What changed",
			{Buttons, 0}: "Copy tag",
			{Buttons, 1}: "Open in browser",
		}
		var order []Control
		for _, p := range placed {
			order = append(order, p.Key)
			got := strings.TrimSpace(ansi.Cut(lines[p.At.Min.Y], p.At.Min.X, p.At.Max.X))
			if want := labels[p.Key]; !strings.HasPrefix(got, want) && !strings.HasPrefix(want, strings.TrimSuffix(got, "…")) {
				t.Errorf("width %d: %v covers %q, want %q", width, p.Key, got, want)
			}
		}
		want := []Control{{Context, 1}, {Links, 0}, {Prompts, 0}, {Prompts, 1}, {Buttons, 0}, {Buttons, 1}}
		if !slices.Equal(order, want) {
			t.Errorf("width %d: placed %v, want %v", width, order, want)
		}
	}
}

// A short card keeps the count and selected monitor clickable even when
// the list starts below higher-priority signals and only one row fits.
func TestRenderExpandedMonitorWindow(t *testing.T) {
	c := checkout
	c.Signals = append(slices.Clone(c.Signals), Span{Text: "5 monitors alerting", Tone: Alert, AlertingMonitors: true})
	last := Control{Monitors, 2}
	list := &MonitorList{MonitorMatches: assistant.MonitorMatches{
		Total: 5, Monitors: []assistant.MonitorSummary{{ID: 1, Name: "Latency"}, {ID: 2, Name: "CPU"}, {ID: 3, Name: "Disk"}},
	}}
	for _, focused := range []bool{false, true} {
		out, placed := Render(c, Options{Width: 60, Height: 3, Buttons: buttons, Monitors: list, Selected: last, Focused: focused}, sty)
		rows := strings.Split(ansi.Strip(out), "\n")
		if len(rows) != 3 || !strings.Contains(rows[0], "Alerting monitors ▾") || !strings.Contains(rows[0], "showing 3 of 5") ||
			!strings.Contains(rows[1], "Disk ›") || !strings.Contains(rows[2], "Open in browser") {
			t.Fatalf("focused %v: wrong window:\n%s", focused, ansi.Strip(out))
		}
		if len(placed) < 2 || placed[0].Key != (Control{Signals, 2}) || placed[1].Key != last || placed[1].At.Min.Y != 1 {
			t.Errorf("wrong monitor hit areas: %+v", placed)
		}
	}
}

// Selecting a control restyles its row and no other.
func TestRenderSelected(t *testing.T) {
	o := Options{Width: 60, Height: 40, Buttons: buttons}
	plain, _ := Render(checkout, o, sty)
	for _, ctl := range []Control{{Context, 0}, {Links, 0}, {Prompts, 1}, {Buttons, 1}} {
		o.Selected, o.Focused = ctl, true
		selected, _ := Render(checkout, o, sty)
		if ansi.Strip(selected) != ansi.Strip(plain) {
			t.Errorf("%v: selection changed the text:\n%s", ctl, ansi.Strip(selected))
		}
		a, b := strings.Split(plain, "\n"), strings.Split(selected, "\n")
		var changed []string
		for y := range a {
			if a[y] != b[y] {
				changed = append(changed, ansi.Strip(b[y]))
			}
		}
		if len(changed) != 1 || !strings.Contains(changed[0], map[Role]string{Context: "team:", Links: "Runbook", Prompts: "What changed", Buttons: "Open in"}[ctl.Role]) {
			t.Errorf("%v: changed rows %q", ctl, changed)
		}
	}
}

// Server text cannot reach the terminal as control sequences.
func TestRenderEscapesServerText(t *testing.T) {
	evil := "\x1b[31mred\x1b]8;;https://evil\a"
	c := Card{
		Ref:           Ref{Kind: Service, Key: "a" + evil},
		Name:          evil,
		Status:        &Status{Text: evil, Tone: Warn},
		Signals:       []Span{{Text: evil}},
		Metrics:       []Metric{{Value: evil, Unit: evil}},
		Context:       []Span{{Text: evil}, {Text: evil, Ref: Ref{Kind: Team, Key: evil}}},
		AboutTitle:    evil,
		About:         evil,
		Links:         []assistant.Link{{Name: evil, URL: "https://x"}},
		Investigation: &LinkedInvestigation{Ref: Ref{Kind: Investigation, Key: "11111111-1111-4111-8111-111111111111"}, Status: evil, Tone: Warn},
		Prompts:       []Prompt{{Label: evil, Text: evil}},
	}
	out, _ := Render(c, Options{Width: 200, Height: 40}, sty)
	for _, s := range []string{out, Title(c, 200, sty)} {
		if strings.Contains(s, "\x1b[31m") || strings.Contains(s, "evil") && strings.Contains(s, "\x1b]8") {
			t.Errorf("server escapes reached the output: %q", s)
		}
	}
}

// A narrow title gives up the tag after a name, then the identity's tail;
// the status stays whole.
func TestTitle(t *testing.T) {
	named := checkout
	named.Name = "Checkout API"
	team := Card{Ref: Ref{Kind: Team, Key: "payments"}, Name: "Payments"}
	for _, tc := range []struct {
		card  Card
		width int
		want  string
	}{
		{checkout, 60, "service:checkout-api  ● critical"},
		{checkout, 25, "service:chec…  ● critical"},
		{named, 60, "Checkout API service:checkout-api  ● critical"},
		{named, 30, "Checkout API  ● critical"},
		{named, 20, "Checkou…  ● critical"},
		{named, 12, "● critical"},
		{named, 6, "● cri…"},
		{team, 30, "Payments team:payments"},
		{team, 12, "Payments"},
		{team, 6, "Payme…"},
		{Pending(Ref{Kind: Team, Key: "payments"}), 60, "team:payments  looking up…"},
		// Search names a team by its UUID: until looked up, it reads by kind.
		{Pending(Ref{Kind: Team, ID: "u1"}), 60, "team  looking up…"},
		// An investigation's key is an opaque UUID: Title never prints it raw.
		{Pending(Ref{Kind: Investigation, Key: "11111111-1111-4111-8111-111111111111"}), 60, "investigation  looking up…"},
		{Card{Ref: Ref{Kind: Investigation, Key: "11111111-1111-4111-8111-111111111111"}, Name: "Checkout 500s", Status: &Status{Text: "conclusive", Tone: OK}}, 60, "Checkout 500s investigation  ● conclusive"},
	} {
		if got := ansi.Strip(Title(tc.card, tc.width, sty)); got != tc.want || ansi.StringWidth(got) > tc.width {
			t.Errorf("Title(%q, %d) = %q, want %q", tc.card.Name, tc.width, got, tc.want)
		}
	}
}

func TestRenderInvestigationCard(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	c := Card{
		Ref:        Ref{Kind: Investigation, Key: id},
		Name:       "Checkout 500s",
		Status:     &Status{Text: "conclusive", Tone: OK},
		Context:    []Span{{Ref: Ref{Kind: Incident, Key: "42"}}, {Text: "finished 12m ago", Tone: Muted}},
		AboutTitle: "Connection pool exhaustion in checkout-api",
		About: "Deploy v2.14 raised per-request retries from 2 to 5 without raising pg_pool_max, " +
			"saturating Postgres connections under peak load and causing 503 timeouts on POST /charge " +
			"across us-east-1 pods until rollback to v2.13 restored p99 latency to normal.",
		aboutRows: investigationAboutRows,
		Prompts:   []Prompt{{Text: "Walk me through the root cause and evidence."}},
	}

	// Tall dock separates metadata from the bold headline and renders up to 6 conclusion lines.
	tall, _ := Render(c, Options{Width: 44, Height: 20, Buttons: buttons}, sty)
	tallPlain := ansi.Strip(tall)
	wantBlock := "incident:42 › · finished 12m ago\n\nConnection pool exhaustion in checkout-api\nDeploy v2.14"
	if !strings.Contains(tallPlain, wantBlock) || !strings.Contains(tallPlain, "503 timeouts") || !strings.Contains(tallPlain, "…") {
		t.Errorf("tall card did not render headline + separated 6-line conclusion:\n%s", tallPlain)
	}

	// Tight dock reclaims blank rows and a second prompt before dropping the conclusion.
	twoPrompts := c
	twoPrompts.Prompts = []Prompt{
		{Text: "Walk me through the root cause and evidence."},
		{Text: "What are the recommended next steps?"},
	}
	// At eight body rows with two prompts, reclaiming blank rows frees room
	// for 4 conclusion lines instead of leaving rows unused at 2.
	reclaimed, _ := Render(twoPrompts, Options{Width: 44, Height: 8, Buttons: buttons}, sty)
	reclaimedPlain := ansi.Strip(reclaimed)
	if lines := strings.Split(reclaimedPlain, "\n"); len(lines) != 8 ||
		!strings.Contains(reclaimedPlain, "pg_pool_max") ||
		!strings.Contains(reclaimedPlain, "recommended next steps") {
		t.Errorf("8-row dock with two prompts should reclaim blank rows for 4 conclusion lines:\n%s", reclaimedPlain)
	}
	tight, _ := Render(twoPrompts, Options{Width: 44, Height: 5, Buttons: buttons}, sty)
	tightPlain := ansi.Strip(tight)
	if !strings.Contains(tightPlain, "Connection pool exhaustion") || strings.Contains(tightPlain, "\n\n") ||
		!strings.Contains(tightPlain, "Walk me through") || strings.Contains(tightPlain, "recommended next steps") {
		t.Errorf("tight dock should reclaim blank rows and second prompt to keep 2 conclusion lines:\n%s", tightPlain)
	}
	// At four body rows, one conclusion headline line stays alongside context, one prompt, and buttons.
	headlineOnly, _ := Render(twoPrompts, Options{Width: 44, Height: 4, Buttons: buttons}, sty)
	headlinePlain := ansi.Strip(headlineOnly)
	if !strings.Contains(headlinePlain, "Connection pool exhaustion") || !strings.Contains(headlinePlain, "…") ||
		!strings.Contains(headlinePlain, "Walk me through") || strings.Contains(headlinePlain, "Deploy v2.14") {
		t.Errorf("4-row dock should keep 1 conclusion headline row with ellipsis:\n%s", headlinePlain)
	}
	// At three body rows, context drops so the conclusion headline still stays with a prompt and buttons.
	threeRows, _ := Render(twoPrompts, Options{Width: 44, Height: 3, Buttons: buttons}, sty)
	threePlain := ansi.Strip(threeRows)
	if lines := strings.Split(threePlain, "\n"); len(lines) != 3 ||
		!strings.Contains(threePlain, "Connection pool exhaustion") ||
		!strings.Contains(threePlain, "Walk me through") ||
		strings.Contains(threePlain, "incident:42") {
		t.Errorf("3-row dock should keep conclusion headline, one prompt, and buttons:\n%s", threePlain)
	}
	// At two body rows, the prompt drops so the conclusion headline still stays above buttons.
	twoRows, _ := Render(twoPrompts, Options{Width: 44, Height: 2, Buttons: buttons}, sty)
	twoPlain := ansi.Strip(twoRows)
	if lines := strings.Split(twoPlain, "\n"); len(lines) != 2 ||
		!strings.Contains(twoPlain, "Connection pool exhaustion") ||
		!strings.Contains(twoPlain, "Open in browser") {
		t.Errorf("2-row dock should keep conclusion headline and buttons:\n%s", twoPlain)
	}

	// A needs-direction card with two caveats and two directions trims the
	// second caveat at three body rows so one direction stays reachable.
	needsDir := Card{
		Ref:       Ref{Kind: Investigation, Key: id},
		Status:    &Status{Text: "needs direction", Tone: Warn},
		Signals:   []Span{{Text: "First caveat.", Tone: Warn}, {Text: "Second caveat.", Tone: Warn}},
		aboutRows: investigationAboutRows,
		Prompts: []Prompt{
			{Label: "Check payments-gateway", Text: "Focus on payments-gateway timeouts.", Draft: true},
			{Label: "Compare canary pods", Text: "Compare canary vs baseline pods.", Draft: true},
		},
	}
	dirThree, _ := Render(needsDir, Options{Width: 44, Height: 3, Buttons: buttons}, sty)
	dirThreePlain := ansi.Strip(dirThree)
	if lines := strings.Split(dirThreePlain, "\n"); len(lines) != 3 ||
		!strings.Contains(dirThreePlain, "First caveat.") ||
		strings.Contains(dirThreePlain, "Second caveat.") ||
		!strings.Contains(dirThreePlain, "› Check payments-gateway") {
		t.Errorf("3-row needs-direction dock should keep 1 caveat, 1 direction, and buttons:\n%s", dirThreePlain)
	}
	// At one body row, caveats drop so the action buttons stay reachable.
	dirOne, _ := Render(needsDir, Options{Width: 44, Height: 1, Buttons: buttons}, sty)
	dirOnePlain := ansi.Strip(dirOne)
	if lines := strings.Split(dirOnePlain, "\n"); len(lines) != 1 || !strings.Contains(dirOnePlain, "Open in browser") {
		t.Errorf("1-row needs-direction dock should keep action buttons:\n%s", dirOnePlain)
	}

	// A prompt with a short Label renders its Label rather than its full Text.
	labeled := Card{
		Ref:     Ref{Kind: Investigation, Key: id},
		Prompts: []Prompt{{Label: "Short direction", Text: "Detailed verifier instruction for composer", Draft: true}},
	}
	labeledOut, _ := Render(labeled, Options{Width: 60, Height: 6, Buttons: buttons}, sty)
	if plain := ansi.Strip(labeledOut); !strings.Contains(plain, "› Short direction") || strings.Contains(plain, "Detailed verifier") {
		t.Errorf("labeled prompt rendered:\n%s", plain)
	}

	// Mid-height dock keeps as many conclusion lines as fit (4 here) instead
	// of jumping straight from 6 down to 2 and leaving rows unused.
	mid, _ := Render(c, Options{Width: 44, Height: 10, Buttons: buttons}, sty)
	midPlain := ansi.Strip(mid)
	if lines := strings.Split(midPlain, "\n"); len(lines) != 10 ||
		!strings.Contains(midPlain, "Connection pool exhaustion") ||
		!strings.Contains(midPlain, "pg_pool_max") ||
		!strings.Contains(midPlain, "…") {
		t.Errorf("10-row dock should fill all 10 rows with 4 conclusion lines:\n%s", midPlain)
	}

	// Shorter dock trims About down to 2 lines with an ellipsis before dropping it.
	trimmed, _ := Render(c, Options{Width: 44, Height: 8, Buttons: buttons}, sty)
	trimmedPlain := ansi.Strip(trimmed)
	if !strings.Contains(trimmedPlain, "Connection pool exhaustion") || strings.Contains(trimmedPlain, "pg_pool_max") || !strings.Contains(trimmedPlain, "…") {
		t.Errorf("shorter dock did not trim conclusion to 2 lines with ellipsis:\n%s", trimmedPlain)
	}

	// A multi-line headline trimmed by fitSteps never doubles the ellipsis.
	longTitle := c
	longTitle.AboutTitle = "Very long root cause headline that wraps past two lines at width forty-four cells easily"
	trimmedTitle, _ := Render(longTitle, Options{Width: 44, Height: 8, Buttons: buttons}, sty)
	if plain := ansi.Strip(trimmedTitle); strings.Contains(plain, "……") || !strings.Contains(plain, "…") {
		t.Errorf("trimmed long headline rendered bad ellipsis:\n%s", plain)
	}
	// An exact 2-line headline with hidden body still shows an ellipsis.
	exactTitle := c
	exactTitle.AboutTitle = "Headline that fills two full lines cleanly right here"
	trimmedExact, _ := Render(exactTitle, Options{Width: 32, Height: 8, Buttons: buttons}, sty)
	if plain := ansi.Strip(trimmedExact); strings.Contains(plain, "……") || !strings.Contains(plain, "…") {
		t.Errorf("trimmed exact 2-line headline lost ellipsis:\n%s", plain)
	}

	// Dedicated Bits investigation row renders on its own block with status dot, count, and hit area.
	cross := Card{
		Ref:           Ref{Kind: Monitor, Key: "12345"},
		Context:       []Span{{Text: "query alert", Tone: Muted}},
		Investigation: &LinkedInvestigation{Ref: Ref{Kind: Investigation, Key: id}, Status: "conclusive", Tone: OK, Count: 2},
		Prompts:       []Prompt{{Text: "Why is this monitor alerting?"}},
	}
	for _, focused := range []bool{false, true} {
		out, placed := Render(cross, Options{Width: 60, Height: 12, Selected: Control{Investigations, 0}, Focused: focused, Buttons: buttons}, sty)
		plain := ansi.Strip(out)
		if !strings.Contains(plain, "\n\nBits investigation  ● conclusive  (+1) ›\n\n") || strings.Contains(plain, id) {
			t.Errorf("focused=%v: cross-link rendered:\n%s", focused, plain)
		}
		if !slices.ContainsFunc(placed, func(b components.PlacedButton[Control]) bool { return b.Key == (Control{Investigations, 0}) }) {
			t.Errorf("focused=%v: cross-link has no hit area", focused)
		}
	}

	// Read-only previews (no buttons) render the investigation row without a chevron or hit area.
	previewOut, previewPlaced := Render(cross, Options{Width: 60, Height: 12}, sty)
	if plain := ansi.Strip(previewOut); !strings.Contains(plain, "Bits investigation  ● conclusive  (+1)") || strings.Contains(plain, "Bits investigation  ● conclusive  (+1) ›") {
		t.Errorf("preview cross-link should omit chevron:\n%s", plain)
	}
	if slices.ContainsFunc(previewPlaced, func(b components.PlacedButton[Control]) bool { return b.Key.Role == Investigations }) {
		t.Error("preview cross-link should not register a hit area")
	}

	// Running investigations render with a static status dot on both rows and titles.
	running := Card{
		Ref:           Ref{Kind: Monitor, Key: "12345"},
		Investigation: &LinkedInvestigation{Ref: Ref{Kind: Investigation, Key: id}, Status: "in progress", Tone: Running, Count: 1},
	}
	runningOut, _ := Render(running, Options{Width: 60, Height: 8, Buttons: buttons}, sty)
	if !strings.Contains(ansi.Strip(runningOut), "Bits investigation  ● in progress ›") {
		t.Errorf("running investigation row = %q", ansi.Strip(runningOut))
	}
	runningTitle := Card{Ref: Ref{Kind: Investigation, Key: id}, Name: "Checkout", Status: &Status{Text: "in progress", Tone: Running}}
	if got := ansi.Strip(Title(runningTitle, 60, sty)); !strings.Contains(got, "● in progress") {
		t.Errorf("running investigation Title = %q", got)
	}
}
