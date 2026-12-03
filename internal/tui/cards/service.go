package cards

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/assistant"
)

// ServiceData is what the lookups of a service returned. A part that failed
// holds its error; the catalog entry alone decides whether the service is
// known.
type ServiceData struct {
	Service assistant.Service
	Health  assistant.ServiceHealth
	// HealthErr is ErrNotFound when APM never saw the service.
	HealthErr   error
	Monitors    []assistant.MonitorCount
	MonitorsErr error
}

// lookupService reads the catalog entry, APM health, and monitors of a
// service at once. Health and monitors that fail to load only lose their
// part: the catalog decides whether the service is known.
func lookupService(ctx context.Context, engine *agent.Engine, r Ref) (Card, error) {
	var (
		wg sync.WaitGroup
		d  ServiceData
	)
	wg.Go(func() { d.Health, d.HealthErr = engine.LookupServiceHealth(ctx, r.Key) })
	wg.Go(func() { d.Monitors, d.MonitorsErr = engine.CountMonitors(ctx, "service:"+r.Key) })
	service, err := engine.LookupService(ctx, r.Key)
	wg.Wait()
	if err != nil {
		return Card{}, err
	}
	d.Service = service
	return d.Card(), nil
}

// healthTones maps the health statuses the server reports; any other status
// is shown muted.
var healthTones = map[string]Tone{"ok": OK, "warning": Warn, "critical": Alert}

func healthTone(status string) Tone {
	if tone, ok := healthTones[status]; ok {
		return tone
	}
	return Muted
}

// Card builds the card of the service.
func (d ServiceData) Card() Card {
	s := d.Service
	ref := Ref{Kind: Service, Key: s.Name}
	c := Card{Ref: ref, Page: ref.Page(), About: s.Description, Links: s.Links}
	if s.DisplayName != s.Name {
		c.Name = s.DisplayName
	}
	switch {
	case errors.Is(d.HealthErr, assistant.ErrNotFound):
	case d.HealthErr != nil:
		c.Signals = append(c.Signals, Span{Text: "health could not load", Tone: Muted})
	default:
		if d.Health.Status != "" {
			c.Status = &Status{Text: d.Health.Status, Tone: healthTone(d.Health.Status)}
		}
		var paging pagingMonitors
		for _, signal := range d.Health.Signals {
			if paging.add(signal) {
				continue
			}
			if text, ok := healthSignal(signal); ok {
				c.Signals = append(c.Signals, Span{Text: text, Tone: healthTone(signal.Status)})
			}
		}
		if span, ok := paging.span(); ok {
			c.Signals = append(c.Signals, span)
		}
		if t := d.Health.Traffic; t != nil {
			c.Metrics = []Metric{
				{Value: requestRate(t.RequestsPerSecond), Unit: "req/s"},
				{Value: errorPercent(t.ErrorPercent), Unit: "errors"},
				{Value: latency(t.LatencyP95), Unit: "p95"},
			}
		}
	}
	c.Signals = append(c.Signals, monitorSignals(d.Monitors, d.MonitorsErr)...)
	// Health and monitors each come worst first; merged, an alerting monitor
	// must outrank a health warning, or a short card would keep the warning.
	slices.SortStableFunc(c.Signals, func(a, b Span) int { return severity[b.Tone] - severity[a.Tone] })
	if s.Owner != "" {
		// The catalog takes any text as the owner: the team's card says when
		// it names no team.
		c.Context = append(c.Context, Span{Ref: Ref{Kind: Team, Key: s.Owner}})
	}
	facts := []string{s.Type, s.Lifecycle}
	// Catalogs write the tier as "1" or as "tier1".
	switch {
	case strings.HasPrefix(s.Tier, "tier"):
		facts = append(facts, s.Tier)
	case s.Tier != "":
		facts = append(facts, "tier "+s.Tier)
	}
	facts = append(facts, s.Languages...)
	for _, contact := range s.Contacts {
		facts = append(facts, contact.Contact)
	}
	for _, fact := range facts {
		if fact != "" {
			c.Context = append(c.Context, Span{Text: fact, Tone: Muted})
		}
	}
	if c.Status != nil && (c.Status.Tone == Warn || c.Status.Tone == Alert) {
		c.Prompts = append(c.Prompts, fmt.Sprintf("Why is %s %s?", s.Name, d.Health.Status))
	}
	c.Prompts = append(c.Prompts, fmt.Sprintf("What changed in %s in the last hour?", s.Name))
	if s.Owner == "" {
		c.Prompts = append(c.Prompts, fmt.Sprintf("Who owns %s?", s.Name))
	}
	return c
}

// pagingMonitors counts the service health monitors that alert and warn.
// They make one signal: as two, their lines read the same but for their
// color.
type pagingMonitors struct{ alerting, warning int }

// add counts s if it is a service health monitor signal.
func (p *pagingMonitors) add(s assistant.HealthSignal) bool {
	switch s.Type {
	case "paging_monitor_alert":
		p.alerting += s.Count
	case "paging_monitor_warning":
		p.warning += s.Count
	default:
		return false
	}
	return true
}

// span is the signal, "2 alerting · 7 warning service health monitors",
// alerting when any alerts, or false when none alerts or warns.
func (p pagingMonitors) span() (Span, bool) {
	var states []string
	if p.alerting > 0 {
		states = append(states, strconv.Itoa(p.alerting)+" alerting")
	}
	if p.warning > 0 {
		states = append(states, strconv.Itoa(p.warning)+" warning")
	}
	if len(states) == 0 {
		return Span{}, false
	}
	noun := "service health monitors"
	if p.alerting+p.warning == 1 {
		noun = "service health monitor"
	}
	tone := Warn
	if p.alerting > 0 {
		tone = Alert
	}
	return Span{Text: strings.Join(states, " · ") + " " + noun, Tone: tone}, true
}

// healthSignalNouns names each health signal, singular then plural. Signals
// whose count is a percentage name what it measures; a database issue names
// its root cause.
var healthSignalNouns = map[string][2]string{
	"watchdog_anomaly":    {"APM anomaly", "APM anomalies"},
	"log_anomaly":         {"Log anomaly", "Log anomalies"},
	"active_incident":     {"active incident", "active incidents"},
	"stable_incident":     {"stable incident", "stable incidents"},
	"faulty_deploy":       {"faulty deploy", "faulty deploys"},
	"third_party_anomaly": {"third party anomaly", "third party anomalies"},
	"open_issue":          {"new issue", "new issues"},
	"memory_leak":         {"memory leak", "memory leaks"},
}

var healthSignalPercents = map[string]string{
	"k8s_replica_availability": "kubernetes replicas available",
	"trace_metric_errors":      "of requests erroring",
}

// healthSignal names s, or reports false for a signal that says the service
// is fine.
func healthSignal(s assistant.HealthSignal) (string, bool) {
	if what, ok := healthSignalPercents[s.Type]; ok {
		return fmt.Sprintf("%d%% %s", s.Count, what), true
	}
	nouns, ok := healthSignalNouns[s.Type]
	switch {
	case s.Type == "paging_monitor_healthy":
		return "", false
	case s.Type == "database_issue":
		noun := strings.ReplaceAll(cmp.Or(s.RootCause, s.Type), "_", " ")
		nouns = [2]string{noun, noun + "s"}
	case !ok:
		// A signal the server added since: its type still reads.
		noun := strings.ReplaceAll(s.Type, "_", " ")
		nouns = [2]string{noun, noun}
	}
	return count(s.Count, nouns), true
}

func count(n int, nouns [2]string) string {
	if n == 1 {
		return "1 " + nouns[0]
	}
	return strconv.Itoa(n) + " " + nouns[1]
}

// monitorStates are the monitor states a card reports, worst first.
// NOTE: OK and No Data counts are left out: they need no attention.
var monitorStates = [...]struct {
	status string
	nouns  [2]string
	tone   Tone
}{
	{"Alert", [2]string{"monitor alerting", "monitors alerting"}, Alert},
	{"Warn", [2]string{"monitor warning", "monitors warning"}, Warn},
}

// monitorSignals reports the monitors that alert or warn.
func monitorSignals(counts []assistant.MonitorCount, err error) []Span {
	if err != nil {
		return []Span{{Text: "monitors could not load", Tone: Muted}}
	}
	var spans []Span
	for _, state := range monitorStates {
		for _, c := range counts {
			if c.Status == state.status && c.Count > 0 {
				spans = append(spans, Span{Text: count(c.Count, state.nouns), Tone: state.tone, AlertingMonitors: state.status == "Alert"})
			}
		}
	}
	return spans
}

// severity ranks signal tones, worst highest.
var severity = [...]int{Plain: 0, Muted: 0, OK: 0, Warn: 1, Alert: 2}

func requestRate(perSecond float64) string {
	if perSecond > 0 && perSecond < 0.01 {
		return "<0.01"
	}
	if perSecond >= 100 {
		return strconv.FormatFloat(perSecond, 'f', 0, 64)
	}
	return strconv.FormatFloat(perSecond, 'g', 3, 64)
}

func errorPercent(percent float64) string {
	if percent > 0 && percent < 0.01 {
		return "<0.01%"
	}
	return strconv.FormatFloat(math.Round(percent*100)/100, 'f', -1, 64) + "%"
}

func latency(d time.Duration) string {
	if d >= time.Millisecond {
		return d.Round(time.Millisecond).String()
	}
	return d.Round(time.Microsecond).String()
}
