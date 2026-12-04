package editor

import "strings"

// CandidateKind is open so later completion sources do not require changing
// editor navigation or rendering.
type CandidateKind string

const (
	CandidateFile            CandidateKind = "file"
	CandidateEntity          CandidateKind = "datadog_entity"
	CandidateCommand         CandidateKind = "command"
	CandidateCommandArgument CandidateKind = "command_argument"
)

// Attachment preserves the canonical identity selected from remote search.
// Candidate and search-flow IDs are retained for a future approved feedback
// path; prompt text is never parsed to recreate these fields.
type Attachment struct {
	Type               string
	ID                 string
	Label              string
	URL                string
	CandidateID        string
	SearchFlowID       string
	Rank               int
	RankScore          *float64
	TrackingAttributes map[string]string
}

// sameItem reports whether a and b attach the same item, as the engine
// dedupes context entities.
func (a Attachment) sameItem(b Attachment) bool { return a.Type == b.Type && a.ID == b.ID }

// Candidate is one completion row. Kind and ID are stable source identities;
// Label, Detail and Type are presentation; Insert edits the prompt.
// Attachment is non-nil only when selection should add structured turn
// context.
type Candidate struct {
	Kind       CandidateKind
	ID         string
	Label      string
	Detail     string
	Type       string // drawn at the row's right edge, such as "dashboard"
	Insert     string
	Attachment *Attachment
}

// RemoteState describes the non-blocking Datadog half of an @ menu.
type RemoteState int

const (
	RemoteIdle RemoteState = iota
	RemoteLoading
	RemoteReady
	RemoteError
)

// FileState describes the non-blocking local half of an @ menu.
type FileState int

const (
	FileIdle FileState = iota
	FileIndexing
	FileReady
	FileError
)

type CommandSpec struct {
	Name    string
	Aliases []string
	Detail  string
}

func CommandCandidatesFrom(commands []CommandSpec, q string) []Candidate {
	q = strings.ToLower(q)
	out := make([]Candidate, 0, len(commands))
	for _, command := range commands {
		if !commandMatches(command.Name, command.Aliases, q) {
			continue
		}
		out = append(out, Candidate{
			Kind: CandidateCommand, ID: command.Name,
			Label: "/" + command.Name, Detail: command.Detail,
			Insert: "/" + command.Name,
		})
	}
	return out
}

func commandMatches(name string, aliases []string, q string) bool {
	if strings.HasPrefix(name, q) {
		return true
	}
	for _, alias := range aliases {
		if strings.HasPrefix(alias, q) {
			return true
		}
	}
	return false
}

// commandPicker completes "/<command> <query>" or "/<command>:<query>".
type commandPicker struct {
	command string
	items   []Candidate
	status  string
}

const pickerLabelWidth = 36

func (p commandPicker) matches(query string) []Candidate {
	query = strings.ToLower(query)
	out := make([]Candidate, 0, len(p.items))
	for _, item := range p.items {
		if strings.Contains(strings.ToLower(item.ID), query) || strings.Contains(strings.ToLower(item.Detail), query) {
			out = append(out, item)
		}
	}
	return out
}
