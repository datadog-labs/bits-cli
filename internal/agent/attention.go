package agent

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/datadog-labs/bits-cli/internal/assistant"
)

// ErrAttentionUnsupported reports a backend that cannot list live incidents
// and alerting monitors.
var ErrAttentionUnsupported = errors.New("backend does not support listing incidents and monitors")

// AttentionBackend lists what the user may want to jump into from the welcome
// screen.
type AttentionBackend interface {
	CurrentUserBackend
	ActiveIncidents(ctx context.Context, handle string, limit int, now time.Time) ([]assistant.Incident, error)
	UserTeamHandles(ctx context.Context) ([]string, error)
	RecentAlertingMonitors(ctx context.Context, handle string, teams []string, limit int) ([]assistant.AlertingMonitor, error)
}

// AttentionKind is a source of AttentionItems.
type AttentionKind string

const (
	AttentionIncident AttentionKind = "incident"
	AttentionMonitor  AttentionKind = "monitor"
)

// AttentionItem is one live incident or recently triggered alerting monitor.
type AttentionItem struct {
	Kind   AttentionKind
	Key    string // incident public ID ("42") or monitor ID ("12345")
	Title  string
	Status string // active, stable, Alert
	Level  string // SEV-n or P1..P5
	Since  time.Time
}

// Attention is what the welcome screen highlights. A source that fails or is
// not permitted is omitted, so an empty result is normal.
type Attention struct {
	Items []AttentionItem // active incidents, alerting monitors, then stable incidents
}

// Attention lists up to limit live incidents and recently triggered alerting
// monitors for the current user. Only a missing identity fails it.
func (e *Engine) Attention(ctx context.Context, limit int, now time.Time) (Attention, error) {
	backend, ok := e.backend.(AttentionBackend)
	if !ok {
		return Attention{}, ErrAttentionUnsupported
	}
	if limit <= 0 {
		return Attention{}, nil
	}

	// Start team discovery concurrently with CurrentUser; only the monitor
	// branch waits on it so a slow teams response cannot delay incidents.
	teamsCh := make(chan []string, 1)
	go func() {
		handles, err := backend.UserTeamHandles(ctx)
		if err != nil {
			handles = nil
		}
		teamsCh <- handles
	}()

	user, err := backend.CurrentUser(ctx)
	if err != nil {
		return Attention{}, err
	}

	var (
		wg        sync.WaitGroup
		incidents []assistant.Incident
		monitors  []assistant.AlertingMonitor
	)
	// Each source is fetched independently; one's error must not hide the other.
	if user.Handle != "" {
		wg.Go(func() {
			var err error
			if incidents, err = backend.ActiveIncidents(ctx, user.Handle, limit, now); err != nil {
				incidents = nil
			}
		})
	}
	wg.Go(func() {
		teams := <-teamsCh
		if user.Handle == "" && len(teams) == 0 {
			return
		}
		var err error
		if monitors, err = backend.RecentAlertingMonitors(ctx, user.Handle, teams, limit); err != nil {
			monitors = nil
		}
	})
	wg.Wait()
	if err := ctx.Err(); err != nil && (errors.Is(err, context.Canceled) || (len(incidents) == 0 && len(monitors) == 0)) {
		return Attention{}, err
	}

	var out Attention
	for _, incident := range incidents {
		level := incident.Severity
		if level == "UNKNOWN" {
			level = ""
		}
		out.Items = append(out.Items, AttentionItem{
			Kind:   AttentionIncident,
			Key:    strconv.FormatInt(incident.PublicID, 10),
			Title:  incident.Title,
			Status: incident.State,
			Level:  level,
			Since:  incident.Created,
		})
	}
	for _, monitor := range monitors {
		var level string
		if monitor.Priority > 0 {
			level = "P" + strconv.Itoa(monitor.Priority)
		}
		out.Items = append(out.Items, AttentionItem{
			Kind:   AttentionMonitor,
			Key:    strconv.FormatInt(monitor.ID, 10),
			Title:  monitor.Name,
			Status: "Alert",
			Level:  level,
			Since:  monitor.Triggered,
		})
	}
	slices.SortStableFunc(out.Items, func(a, b AttentionItem) int {
		return cmp.Or(
			cmp.Compare(attentionBucket(a), attentionBucket(b)),
			cmp.Compare(attentionLevelRank(a.Level), attentionLevelRank(b.Level)),
			b.Since.Compare(a.Since),
		)
	})
	if len(out.Items) > limit {
		out.Items = out.Items[:limit]
	}
	return out, nil
}

func attentionBucket(item AttentionItem) int {
	switch item.Kind {
	case AttentionIncident:
		if strings.EqualFold(item.Status, "stable") {
			return 2
		}
		return 0
	case AttentionMonitor:
		return 1
	}
	return 3
}

func attentionLevelRank(level string) int {
	switch level {
	case "SEV-0":
		return 0
	case "SEV-1", "P1":
		return 1
	case "SEV-2", "P2":
		return 2
	case "SEV-3", "P3":
		return 3
	case "SEV-4", "P4":
		return 4
	case "SEV-5", "P5":
		return 5
	default:
		return 6
	}
}

var _ AttentionBackend = (*assistant.Client)(nil)
