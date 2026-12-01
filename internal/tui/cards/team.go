package cards

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"sync"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/assistant"
)

// TeamData is what the lookups of a team returned. Monitors are those tagged
// with the team's handle.
type TeamData struct {
	Team        assistant.Team
	Monitors    []assistant.MonitorCount
	MonitorsErr error
}

func lookupTeam(ctx context.Context, engine *agent.Engine, handle string) (Card, error) {
	var (
		wg sync.WaitGroup
		d  TeamData
	)
	wg.Go(func() { d.Monitors, d.MonitorsErr = engine.CountMonitors(ctx, "team:"+handle) })
	team, err := engine.LookupTeam(ctx, handle)
	wg.Wait()
	if err != nil {
		return Card{}, err
	}
	d.Team = team
	return d.Card(), nil
}

// Card builds the card of the team.
func (d TeamData) Card() Card {
	t := d.Team
	c := Card{
		Ref:     Ref{Kind: Team, Key: t.Handle},
		ID:      t.ID,
		Signals: monitorSignals(d.Monitors, d.MonitorsErr),
		About:   cmp.Or(t.Summary, t.Description),
		Links:   t.Links,
		Prompts: []string{
			fmt.Sprintf("What is alerting for %s?", t.Handle),
			fmt.Sprintf("What does %s own?", t.Handle),
		},
	}
	if t.Name != t.Handle {
		c.Name = t.Name
	}
	if t.UserCount > 0 {
		c.Context = []Span{{Text: count(t.UserCount, [2]string{"member", "members"}), Tone: Muted}}
	}
	if t.ID != "" {
		c.Page = "/teams/" + url.PathEscape(t.ID) + "/" + url.PathEscape(t.Handle)
	}
	return c
}
