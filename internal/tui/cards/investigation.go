package cards

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/datadog-labs/bits-cli/internal/assistant"
)

const (
	// investigationAboutRows gives a root-cause conclusion enough room to read
	// before falling back to the default two-line prose cap.
	investigationAboutRows       = 6
	maxInvestigationCaveat       = 2
	maxProposedDirections        = 2
	optionalInvestigationTimeout = 2 * time.Second
)

func lookupInvestigation(ctx context.Context, catalog Catalog, r Ref) (Card, error) {
	inv, err := catalog.LookupInvestigation(ctx, r.Key)
	if err != nil {
		return Card{}, err
	}
	return investigationCard(inv, time.Now()), nil
}

// investigationTones maps investigation statuses to card tones.
var investigationTones = map[string]Tone{
	"in progress":     Running,
	"pending":         Running,
	"conclusive":      OK,
	"needs direction": Warn,
	"inconclusive":    Warn,
	"failed":          Alert,
}

func investigationTone(status string) Tone {
	if tone, ok := investigationTones[status]; ok {
		return tone
	}
	return Muted
}

// investigationCard builds the card of inv as of now.
func investigationCard(inv assistant.Investigation, now time.Time) Card {
	ref := Ref{Kind: Investigation, Key: inv.ID}
	if parsed, ok := parseKey(Investigation, inv.ID); ok {
		ref = parsed
	}
	c := Card{
		Ref:       ref,
		Name:      inv.Title,
		Page:      ref.Page(),
		aboutRows: investigationAboutRows,
	}
	if inv.Status != "" {
		c.Status = &Status{Text: inv.Status, Tone: investigationTone(inv.Status)}
	}

	latest := latestConclusion(inv.Conclusions)
	running := investigationTone(inv.Status) == Running
	if inv.Status == "needs direction" && inv.Verification != nil {
		for _, caveat := range inv.Verification.Caveats {
			if caveat = strings.TrimSpace(caveat); caveat != "" {
				c.Signals = append(c.Signals, Span{Text: caveat, Tone: Warn})
				if len(c.Signals) >= maxInvestigationCaveat {
					break
				}
			}
		}
	}

	var linked []Ref
	for _, link := range inv.Links {
		if link.Type != "incident" {
			continue
		}
		if r, ok := parseKey(Incident, link.ID); ok && !slices.Contains(linked, r) {
			linked = append(linked, r)
			c.Context = append(c.Context, Span{Ref: r})
		}
	}
	if latest != nil && latest.AttemptNumber > 0 {
		c.Context = append(c.Context, Span{
			Text: fmt.Sprintf("attempt %d", latest.AttemptNumber+1),
			Tone: Muted,
		})
	}
	// LatestFinishedAt is sticky across resume's finished -> running transition.
	if !inv.FinishedAt.IsZero() && !running {
		c.Context = append(c.Context, Span{
			Text: "finished " + Elapsed(now.Sub(inv.FinishedAt)) + " ago",
			Tone: Muted,
		})
	}

	c.AboutTitle, c.About = investigationAbout(inv.Status, latest, len(c.Signals) > 0)
	c.Prompts = investigationPrompts(inv.Status, inv.Verification)
	return c
}

// latestConclusion selects the highest attempt_number because resumed
// investigations append newer conclusions in ascending creation order.
func latestConclusion(conclusions []assistant.InvestigationConclusion) *assistant.InvestigationConclusion {
	var best *assistant.InvestigationConclusion
	for i := range conclusions {
		candidate := &conclusions[i]
		if best == nil || candidate.AttemptNumber >= best.AttemptNumber {
			best = candidate
		}
	}
	return best
}

func investigationAbout(status string, latest *assistant.InvestigationConclusion, hasSignals bool) (title, body string) {
	if latest != nil {
		title = strings.TrimSpace(latest.Title)
		body = cmp.Or(strings.TrimSpace(latest.Summary), strings.TrimSpace(latest.Description))
		if title != "" && body != "" && title != body {
			return title, body
		}
		return "", cmp.Or(body, title)
	}
	switch {
	case status == "in progress" || status == "pending":
		return "", "Investigation is still running."
	case status == "needs direction" && !hasSignals:
		return "", "Investigation needs direction to continue."
	}
	return "", ""
}

func investigationPrompts(status string, verification *assistant.InvestigationVerification) []Prompt {
	if status == "needs direction" {
		var out []Prompt
		if verification != nil {
			for _, dir := range verification.ProposedDirections {
				title := strings.TrimSpace(dir.Title)
				msg := strings.TrimSpace(dir.SuggestedMessage)
				text := cmp.Or(msg, title)
				if text == "" {
					continue
				}
				p := Prompt{Text: text, Draft: true}
				if title != "" && title != text {
					p.Label = title
				}
				if slices.Contains(out, p) {
					continue
				}
				out = append(out, p)
				if len(out) >= maxProposedDirections {
					break
				}
			}
		}
		if len(out) > 0 {
			return out
		}
		return []Prompt{{Text: "What information do you need to continue this investigation?"}}
	}
	switch status {
	case "conclusive":
		return []Prompt{
			{Text: "Walk me through the root cause and evidence."},
			{Text: "What are the recommended next steps?"},
		}
	case "in progress", "pending":
		return []Prompt{{Text: "What has this investigation found so far?"}}
	case "failed":
		return []Prompt{{Text: "Why did this investigation fail, and what should we check next?"}}
	case "inconclusive":
		return []Prompt{{Text: "Why was this investigation inconclusive, and what should we check next?"}}
	default:
		return []Prompt{{Text: "Summarize this investigation."}}
	}
}

type linkedInvestigationFetch struct {
	ch     chan *LinkedInvestigation
	ctx    context.Context
	cancel context.CancelFunc
}

// startLinkedInvestigation fetches an optional linked investigation
// concurrently within timeout. wait returns nil on failure or timeout—even if
// an underlying OAuth refresh continues past optCtx cancellation—and cancel
// lets callers return immediately on primary lookup errors.
func startLinkedInvestigation(ctx context.Context, timeout time.Duration, fetch func(context.Context) (*LinkedInvestigation, error)) linkedInvestigationFetch {
	optCtx, cancel := context.WithTimeout(ctx, timeout)
	ch := make(chan *LinkedInvestigation, 1)
	go func() {
		if inv, err := fetch(optCtx); err == nil {
			ch <- inv
		}
		close(ch)
	}()
	return linkedInvestigationFetch{ch: ch, ctx: optCtx, cancel: cancel}
}

func (f linkedInvestigationFetch) wait() *LinkedInvestigation {
	// Prefer an already-delivered result even if the primary lookup took
	// longer than timeout and optCtx.Done is also ready.
	select {
	case inv := <-f.ch:
		return inv
	default:
	}
	select {
	case inv := <-f.ch:
		return inv
	case <-f.ctx.Done():
		return nil
	}
}

// linkedInvestigation picks the latest valid investigation linked to an
// incident or monitor for its dedicated card row.
func linkedInvestigation(list []assistant.InvestigationSummary, total int) *LinkedInvestigation {
	var first *LinkedInvestigation
	valid := 0
	for _, item := range list {
		ref, ok := parseKey(Investigation, item.ID)
		if !ok {
			continue
		}
		valid++
		if first == nil {
			first = &LinkedInvestigation{
				Ref:    ref,
				Status: item.Status,
				Tone:   investigationTone(item.Status),
			}
		}
	}
	if first == nil {
		return nil
	}
	first.Count = max(total, valid)
	return first
}
