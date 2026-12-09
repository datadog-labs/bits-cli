package cards

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/datadog-labs/bits-cli/internal/assistant"
)

func lookupIncident(ctx context.Context, catalog Catalog, r Ref) (Card, error) {
	optCtx, cancel := context.WithTimeout(ctx, optionalInvestigationTimeout)
	defer cancel()
	var (
		wg   sync.WaitGroup
		invs []assistant.InvestigationSummary
	)
	wg.Go(func() {
		if found, err := catalog.IncidentInvestigations(optCtx, r.Key); err == nil {
			invs = found
		}
	})
	in, err := catalog.LookupIncident(ctx, r.Key)
	if err != nil {
		cancel()
	}
	wg.Wait()
	if err != nil {
		return Card{}, err
	}
	return incidentCard(in, invs, time.Now()), nil
}

// incidentTones maps the incident state categories; an incident without
// one is shown muted.
var incidentTones = map[string]Tone{"live": Alert, "resolved": OK, "completed": OK}

// incidentCard builds the card of in as of now.
func incidentCard(in assistant.Incident, invs []assistant.InvestigationSummary, now time.Time) Card {
	ref := Ref{Kind: Incident, Key: strconv.FormatInt(in.PublicID, 10)}
	c := Card{Ref: ref, Name: in.Title, Page: ref.Page(), Links: in.Channels}
	var status []string
	// UNKNOWN is the severity of an incident nobody has rated.
	if in.Severity != "" && in.Severity != "UNKNOWN" {
		status = append(status, in.Severity)
	}
	if in.State != "" {
		status = append(status, in.State)
	}
	if len(status) > 0 {
		tone, ok := incidentTones[in.Category]
		if !ok {
			tone = Muted
		}
		c.Status = &Status{Text: strings.Join(status, " · "), Tone: tone}
	}
	if in.CustomerImpacted {
		c.Signals = []Span{{Text: "customers impacted", Tone: Alert}}
	}
	for _, name := range in.Services {
		if r, ok := parseKey(Service, name); ok {
			c.Context = append(c.Context, Span{Ref: r})
		}
	}
	for _, handle := range in.Teams {
		if r, ok := parseKey(Team, handle); ok {
			c.Context = append(c.Context, Span{Ref: r})
		}
	}
	c.Investigation = linkedInvestigation(invs, 0)
	if !in.Created.IsZero() {
		c.Context = append(c.Context, Span{Text: "declared " + Elapsed(now.Sub(in.Created)) + " ago", Tone: Muted})
	}
	c.Prompts = []string{"Summarize this incident.", "What changed before this incident started?"}
	return c
}
