package chat

import (
	"fmt"
	"strings"
	"testing"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/tui/styles"
)

var benchmarkLinkHit LinkHit

func BenchmarkListLinkAt(b *testing.B) {
	var md strings.Builder
	md.WriteString("| Service | Dashboard |\n|---|---|\n")
	for i := range 60 {
		fmt.Fprintf(&md, "| service-%d | [dashboard %d](https://example.com/dashboard/%d) |\n", i, i, i)
	}
	id := agent.BlockID{Scope: agent.ScopeLocal, Key: "table"}
	block := agent.Block{ID: id, Rev: 1, Role: assistant.RoleAssistant, Kind: assistant.KindText, Markdown: &assistant.MarkdownPayload{Content: md.String()}}

	newBenchList := func() *List {
		l := NewList()
		l.SetStyles(StylesFor(styles.Default(true)))
		l.SetWidth(120)
		l.SetHeight(40)
		l.SetTranscript([]agent.Block{block}, nil, nil)
		_ = l.Render()
		return l
	}

	b.Run("stationary_hover", func(b *testing.B) {
		l := newBenchList()
		l.SetPointer(20, 10)
		_, _ = l.HoveredLink()
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			benchmarkLinkHit, _ = l.HoveredLink()
		}
	})

	b.Run("mouse_sweep", func(b *testing.B) {
		l := newBenchList()
		b.ReportAllocs()
		b.ResetTimer()
		for i := range b.N {
			x := 10 + (i % 40)
			y := 2 + ((i / 40) % 35)
			benchmarkLinkHit, _ = l.LinkAt(x, y)
		}
	})

	b.Run("streaming_rev_miss", func(b *testing.B) {
		l := newBenchList()
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			// Invalidate only the cached rowLinks to isolate parseRowLinks cost.
			e := l.cache[id]
			e.rowLinks = nil
			benchmarkLinkHit, _ = l.LinkAt(20, 10)
		}
	})
}
