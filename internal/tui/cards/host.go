package cards

import (
	"context"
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
			c.Status = &Status{Text: "reporting", Tone: OK}
		} else {
			c.Status = &Status{Text: "not reporting", Tone: Warn}
		}
	}
	if h.Muted {
		c.Signals = []Span{{Text: "muted", Tone: Muted}}
	}
	if h.LastReported > 0 {
		c.Context = []Span{{Text: "last reported " + Elapsed(time.Since(time.Unix(h.LastReported, 0))) + " ago", Tone: Muted}}
	}
	for _, metric := range []struct {
		kind  metricKind
		value *float64
	}{
		{cpuUsage, h.Metrics.CPU},
		{ioWait, h.Metrics.IOWait},
		{loadAverage, h.Metrics.Load},
	} {
		if metric.value != nil {
			c.Metrics = append(c.Metrics, Metric{reading: &metricReading{metric.kind, *metric.value}})
		}
	}
	if len(c.Metrics) > 0 {
		c.metricWindow = "15 min"
	}
	if h.Meta.Platform != "" {
		c.Context = append(c.Context, Span{Text: h.Meta.Platform, Tone: Muted})
	}
	if h.Meta.AgentVersion != "" {
		c.Context = append(c.Context, Span{Text: "Agent " + h.Meta.AgentVersion, Tone: Muted})
	}
	return c, nil
}
