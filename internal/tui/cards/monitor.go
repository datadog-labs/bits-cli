package cards

import (
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/datadog-labs/bits-cli/internal/assistant"
)

func lookupMonitor(ctx context.Context, catalog Catalog, r Ref) (Card, error) {
	optCtx, cancel := context.WithTimeout(ctx, optionalInvestigationTimeout)
	defer cancel()
	var (
		wg    sync.WaitGroup
		invs  []assistant.InvestigationSummary
		total int
	)
	wg.Go(func() {
		if found, count, err := catalog.MonitorInvestigations(optCtx, r.Key, 1); err == nil {
			invs, total = found, count
		}
	})
	m, err := catalog.LookupMonitor(ctx, r.Key)
	if err != nil {
		cancel()
	}
	wg.Wait()
	if err != nil {
		return Card{}, err
	}
	return monitorCard(m, invs, total, time.Now()), nil
}

// monitorTones maps the monitor states that need a color; any other state,
// such as No Data, is shown muted.
var monitorTones = map[string]Tone{"OK": OK, "Warn": Warn, "Alert": Alert}

// monitorCard builds the card of m as of now.
// NOTE: "for 14m" is as of the lookup; the card does not tick.
func monitorCard(m assistant.Monitor, invs []assistant.InvestigationSummary, total int, now time.Time) Card {
	ref := Ref{Kind: Monitor, Key: strconv.FormatInt(m.ID, 10)}
	c := Card{Ref: ref, Name: m.Name, Page: ref.Page(), About: m.Query}
	if m.State != "" {
		tone, ok := monitorTones[m.State]
		if !ok {
			tone = Muted
		}
		text := m.State
		if !m.Since.IsZero() {
			text += " for " + Elapsed(now.Sub(m.Since))
		}
		c.Status = &Status{Text: text, Tone: tone}
	}
	for _, fact := range []string{m.Type, priority(m.Priority)} {
		if fact != "" {
			c.Context = append(c.Context, Span{Text: fact, Tone: Muted})
		}
	}
	// The monitor's tags name what it watches and who owns it.
	for _, tag := range m.Tags {
		if r, ok := ParseTag(tag); ok {
			c.Context = append(c.Context, Span{Ref: r})
		}
	}
	c.Investigation = linkedInvestigation(invs, total)
	switch m.State {
	case "Alert":
		c.Prompts = append(c.Prompts, "Why is this monitor alerting?")
	case "Warn":
		c.Prompts = append(c.Prompts, "Why is this monitor warning?")
	}
	c.Prompts = append(c.Prompts, "When did this monitor trigger recently?")
	return c
}

func priority(p int) string {
	if p == 0 {
		return ""
	}
	return "P" + strconv.Itoa(p)
}
