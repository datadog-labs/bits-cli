package cards

import (
	"context"
	"strconv"
	"time"

	"github.com/datadog-labs/bits-cli/internal/agent"
)

func lookupHost(ctx context.Context, engine *agent.Engine, r Ref) (Card, error) {
	h, err := engine.LookupHost(ctx, r.Key)
	if err != nil {
		return Card{}, err
	}
	ref := Ref{Kind: Host, Key: h.Name}
	c := Card{Ref: ref, Page: ref.Page()}
	if h.Up != nil {
		if *h.Up {
			c.Status = &Status{Text: "up", Tone: OK}
		} else {
			c.Status = &Status{Text: "down", Tone: Alert}
		}
	}
	if h.Muted {
		c.Signals = []Span{{Text: "muted", Tone: Muted}}
	}
	if h.LastReported > 0 {
		c.Context = []Span{{Text: "last reported " + elapsed(time.Since(time.Unix(h.LastReported, 0))) + " ago", Tone: Muted}}
	}
	if load := h.Metrics.Load; load != nil {
		c.Metrics = []Metric{{Value: strconv.FormatFloat(*load, 'f', 2, 64), Unit: "load"}}
	}
	return c, nil
}
