package cards

import (
	"errors"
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
	// Context says who and what: owner, type, members.
	Context []Span
	About   string
	Links   []assistant.Link
	// Prompts are questions the host can send with the entity.
	Prompts []string
	// Page is the root-relative web page, "" when unknown.
	Page string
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
}

type Metric struct {
	Value, Unit string
}

// Role is a block of the body, in reading order.
type Role uint8

const (
	Signals Role = iota
	Metrics
	Context
	About
	Links
	Prompts
	Buttons // the host's actions
)

const roles = Buttons + 1

// Control is a pressable part: an index into the card's Context, Links, or
// Prompts, or into the host's buttons. It stays the same part when the card
// refits, so a host keys its selection by it.
type Control struct {
	Role  Role
	Index int
}

// Pending is the card of an entity being looked up.
func Pending(ref Ref) Card {
	return Card{Ref: ref, Status: &Status{Text: "looking up…", Tone: Muted}, Page: ref.Page()}
}

// Failed is the card of an entity whose lookup failed with err.
func Failed(ref Ref, err error) Card {
	status := &Status{Text: "could not look up", Tone: Warn}
	if missing := kinds[ref.Kind].missing; missing != "" && errors.Is(err, assistant.ErrNotFound) {
		status = &Status{Text: missing, Tone: Muted}
	}
	return Card{Ref: ref, Status: status, Page: ref.Page()}
}

// elapsed is d in its largest whole unit: "40s", "14m", "5h", "3d".
func elapsed(d time.Duration) string {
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
