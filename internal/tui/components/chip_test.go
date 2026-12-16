package components

import (
	"testing"

	"github.com/datadog-labs/bits-cli/internal/tui/styles"
)

func TestChipsThatDoNotFitAreCounted(t *testing.T) {
	sty := styles.Default(true).Input.Chip
	var chips []Chip
	for _, label := range []string{"checkout-api", "payments-api", "inventory", "shipping", "billing", "search"} {
		chips = append(chips, Chip{Text: EntityChoice("service", label, label, ""), Removable: true})
	}
	for _, tt := range []struct {
		name     string
		maxRows  int
		chips    []Chip
		placed   []PlacedChip
		countHit bool // whether clicking the count toggles the rows
	}{
		{name: "collapsed into +N more", maxRows: 1, chips: chips, placed: LayoutChips(sty, chips, 30, 1, -1), countHit: true},
		{name: "expanded within its rows", maxRows: 2, chips: chips, placed: LayoutExpandedChips(sty, chips, 30, 2, -1)},
		// All chips fit on 2 rows, but "less" would wrap onto row 2 (the 3rd row)
		// if LayoutExpandedChips did not enforce maxRows.
		{name: "expanded keeps less within maxRows", maxRows: 2, chips: chips[:2], placed: LayoutExpandedChips(sty, chips[:2], 30, 2, -1)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			shown := 0
			for _, p := range tt.placed {
				if p.Row >= tt.maxRows || p.X+p.Width > 30 {
					t.Fatalf("%+v is outside %d rows of 30 cells", p, tt.maxRows)
				}
				if p.Index >= 0 && p.Index < len(tt.chips) {
					shown++
				}
			}
			if shown == len(tt.chips) {
				t.Fatal("fixture should not fit")
			}
			count := tt.placed[len(tt.placed)-1]
			if !tt.countHit {
				count = tt.placed[len(tt.placed)-2]
			}
			index, ok := ChipAt(tt.placed, count.X, count.Row)
			if ok != tt.countHit || (ok && index != len(tt.chips)) {
				t.Fatalf("clicking the count %q gives %d, %v", count.View, index, ok)
			}
		})
	}
}

func TestEntityChoice(t *testing.T) {
	for _, tc := range []struct {
		entityType, id, label, detail string
		want                          Choice
	}{
		{"service", "checkout-api", "checkout-api", "APM", Choice{Label: "checkout-api", Detail: "APM", Kind: "service"}},
		{"error_tracking_issue", "e1", "", "", Choice{Label: "e1", Kind: "error tracking issue"}},
		{"image_url", "data:image/png;base64,AAAA", "", "", Choice{Kind: "image"}},
		// Server text never reaches the terminal as controls.
		{"dashboard\x1b[31m", "d1", "evil\x1b]52;c;Y2xpcA==\a\nforged", "Ada\a", Choice{Label: "evil forged", Detail: "Ada", Kind: "dashboard"}},
	} {
		if got := EntityChoice(tc.entityType, tc.id, tc.label, tc.detail); got != tc.want {
			t.Errorf("EntityChoice(%q, %q, %q, %q) = %+v, want %+v", tc.entityType, tc.id, tc.label, tc.detail, got, tc.want)
		}
	}
}
