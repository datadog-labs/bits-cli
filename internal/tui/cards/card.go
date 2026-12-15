package cards

import (
	"errors"
	"math"
	"strconv"
	"time"

	"github.com/datadog-labs/bits-cli/internal/assistant"
)

// Card is what a host shows about one entity, by role: the renderer, not the
// builder, decides what fits. Text is raw server data; the renderer escapes it.
type Card struct {
	Ref Ref
	// Name is a display name other than Ref.Key, such as "Payments"; ""
	// otherwise.
	Name string
	// Status is the headline, nil when the entity has none (teams).
	Status *Status
	// Signals need attention, worst first.
	Signals []Span
	Metrics []Metric
	// metricWindow labels measurements that describe the same interval.
	metricWindow string
	// Context says who and what: owner, type, members.
	Context []Span
	// AboutTitle is an optional bold headline drawn directly above About.
	AboutTitle string
	About      string
	// aboutRows caps About when taller prose is warranted; 0 uses the default.
	aboutRows int
	Links     []assistant.Link
	// Investigation is the latest linked Bits AI investigation, if any.
	Investigation *LinkedInvestigation
	// Prompts are questions or directions the host can send or draft with the
	// entity attached.
	Prompts []Prompt
	// Page is the root-relative web page, "" when unknown.
	Page string
}

// Prompt is one selectable follow-up row on a card.
type Prompt struct {
	// Text is sent or drafted verbatim when pressed.
	Text string
	// Label is shown on the row when shorter than Text; empty shows Text.
	Label string
	// Draft stages Text in the composer instead of sending it immediately.
	Draft bool
}

// LinkedInvestigation is the latest Bits AI investigation tied to an incident
// or monitor, rendered on its own pressable row.
type LinkedInvestigation struct {
	Ref    Ref
	Status string
	Tone   Tone
	Count  int
}

type Status struct {
	Text string
	Tone Tone
}

// Tone colors text by the state it reports.
type Tone uint8

const (
	Plain Tone = iota
	Muted
	Running
	OK
	Warn
	Alert
)

// Span is a run of text. With a Ref it is an entity, drawn as its tag after
// Text when Text is set, and pressable.
type Span struct {
	Text string
	Tone Tone
	Ref  Ref
	// AlertingMonitors opens the tagged monitors counted by this signal.
	AlertingMonitors bool
}

type Metric struct {
	Value, Unit string
	reading     *metricReading
}

// A numeric reading keeps the bar and its label tied to the same value.
type metricReading struct {
	kind  metricKind
	value float64
}

type metricKind uint8

const (
	cpuUsage metricKind = iota
	ioWait
	loadAverage
)

// Role is a block of the body, in reading order.
type Role uint8

const (
	Signals Role = iota
	Metrics
	Context
	About
	Links
	Investigations
	Prompts
	Monitors // rows expanded beneath the tagged monitor count
	Buttons  // the host's actions
)

const roles = Buttons + 1

// Control is a pressable part: an index into the card's Context, Links, or
// Prompts, or into the host's buttons. It stays the same part when the card
// refits, so a host keys its selection by it.
type Control struct {
	Role  Role
	Index int
}

// A host alias needs a successful inventory lookup before its canonical
// Infrastructure page is known.
func unresolvedCard(ref Ref, status Status) Card {
	card := Card{Ref: ref, Status: &status}
	if ref.Kind != Host {
		card.Page = ref.Page()
	}
	return card
}

// Pending is the card of an entity being looked up.
func Pending(ref Ref) Card {
	return unresolvedCard(ref, Status{Text: "looking up…", Tone: Muted})
}

// Failed is the card of an entity whose lookup failed with err.
func Failed(ref Ref, err error) Card {
	status := Status{Text: "could not look up", Tone: Warn}
	switch {
	case errors.Is(err, assistant.ErrAmbiguousHost):
		status = Status{Text: "could not identify a unique host", Tone: Warn}
	case errors.Is(err, assistant.ErrNotFound):
		status = Status{Text: kinds[ref.Kind].missing, Tone: Muted}
	}
	return unresolvedCard(ref, status)
}

func formatPercent(percent float64) string {
	if percent > 0 && percent < 0.01 {
		return "<0.01%"
	}
	return strconv.FormatFloat(math.Round(percent*100)/100, 'f', -1, 64) + "%"
}

// Elapsed formats d in its largest whole unit: "40s", "14m", "5h", "3d".
func Elapsed(d time.Duration) string {
	switch {
	case d < time.Minute:
		return strconv.Itoa(max(0, int(d.Seconds()))) + "s"
	case d < time.Hour:
		return strconv.Itoa(int(d.Minutes())) + "m"
	case d < 48*time.Hour:
		return strconv.Itoa(int(d.Hours())) + "h"
	}
	return strconv.Itoa(int(d.Hours()/24)) + "d"
}
