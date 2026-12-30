package assistant

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// FollowUpState is the server lifecycle state of a scheduled Follow Up.
type FollowUpState string

const (
	FollowUpActive             FollowUpState = "active"
	FollowUpWaitingForApproval FollowUpState = "waiting_for_approval"
	FollowUpNeedsAttention     FollowUpState = "needs_attention"
	FollowUpCompleted          FollowUpState = "completed"
	FollowUpCancelled          FollowUpState = "cancelled"
	FollowUpExpired            FollowUpState = "expired"
)

// IsOpen reports whether the Follow Up still has future checks or awaits user action.
func (s FollowUpState) IsOpen() bool {
	return s == FollowUpActive || s == FollowUpWaitingForApproval || s == FollowUpNeedsAttention
}

// FollowUpRunState is the server lifecycle state of one scheduled Follow Up check.
type FollowUpRunState string

const (
	FollowUpRunQueued         FollowUpRunState = "queued"
	FollowUpRunRunning        FollowUpRunState = "running"
	FollowUpRunCompleted      FollowUpRunState = "completed"
	FollowUpRunFailed         FollowUpRunState = "failed"
	FollowUpRunCancelled      FollowUpRunState = "cancelled"
	FollowUpRunRequiresAction FollowUpRunState = "requires_action"
	FollowUpRunSkipped        FollowUpRunState = "skipped"
)

// FollowUpScheduleKind discriminates a one-shot vs bounded recurring Follow Up schedule.
type FollowUpScheduleKind string

const (
	FollowUpScheduleOnce     FollowUpScheduleKind = "once"
	FollowUpScheduleInterval FollowUpScheduleKind = "interval"
)

// FollowUpSchedule describes when a Follow Up runs. Once schedules populate At;
// interval schedules populate EverySeconds, FirstAt, EndsAt, and MaxOccurrences.
type FollowUpSchedule struct {
	Kind           FollowUpScheduleKind `json:"kind"`
	At             time.Time            `json:"at,omitzero"`
	EverySeconds   int                  `json:"every_seconds,omitempty"`
	FirstAt        time.Time            `json:"first_at,omitzero"`
	EndsAt         time.Time            `json:"ends_at,omitzero"`
	MaxOccurrences int                  `json:"max_occurrences,omitempty"`
}

// NextAt returns the earliest scheduled occurrence at or after now, if any remains.
func (s FollowUpSchedule) NextAt(now time.Time) (time.Time, bool) {
	switch s.Kind {
	case FollowUpScheduleOnce:
		if s.At.IsZero() || s.At.Before(now) {
			return time.Time{}, false
		}
		return s.At, true
	case FollowUpScheduleInterval:
		if s.FirstAt.IsZero() || s.EndsAt.IsZero() || s.EverySeconds <= 0 || s.MaxOccurrences <= 0 {
			return time.Time{}, false
		}
		interval := time.Duration(s.EverySeconds) * time.Second
		occurrence := 0
		if now.After(s.FirstAt) {
			elapsed := now.Sub(s.FirstAt)
			occurrence = int((elapsed + interval - 1) / interval)
		}
		if occurrence >= s.MaxOccurrences {
			return time.Time{}, false
		}
		at := s.FirstAt.Add(time.Duration(occurrence) * interval)
		if at.After(s.EndsAt) {
			return time.Time{}, false
		}
		return at, true
	default:
		return time.Time{}, false
	}
}

// FollowUp is one scheduled Follow Up record returned by the management API.
type FollowUp struct {
	ID                string           `json:"id"`
	ConversationID    string           `json:"conversation_id"`
	Instruction       string           `json:"instruction"`
	Schedule          FollowUpSchedule `json:"schedule"`
	State             FollowUpState    `json:"state"`
	RegistrationState string           `json:"registration_state"`
}

// ConversationFollowUpRun is one check occurrence recorded for a conversation.
type ConversationFollowUpRun struct {
	ID           string           `json:"id"`
	FollowUpID   string           `json:"follow_up_id"`
	Instruction  string           `json:"instruction"`
	ScheduledFor time.Time        `json:"scheduled_for"`
	State        FollowUpRunState `json:"state"`
	SkipReason   string           `json:"skip_reason,omitempty"`
	CreatedAt    time.Time        `json:"created_at"`
}

// ListFollowUps fetches scheduled Follow Ups via GET /api/unstable/assistant/follow-ups.
// When conversationID is non-empty, the server returns only open Follow Ups for that
// conversation; otherwise it returns all Follow Ups created by the caller.
func (c *Client) ListFollowUps(ctx context.Context, conversationID string) ([]FollowUp, error) {
	path := "/api/unstable/assistant/follow-ups"
	if id := strings.TrimSpace(conversationID); id != "" {
		path += "?conversation_id=" + url.QueryEscape(id)
	}
	resp, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	var out struct {
		FollowUps []FollowUp `json:"follow_ups"`
	}
	if err := decodeJSONBody(&out, resp.Body, maxResponseBodyBytes); err != nil {
		return nil, fmt.Errorf("decode follow ups: %w", err)
	}
	return out.FollowUps, nil
}

// ListConversationFollowUpRuns fetches Follow Up runs for a conversation via
// GET /api/unstable/assistant/conversations/{id}/follow-up-runs.
func (c *Client) ListConversationFollowUpRuns(ctx context.Context, conversationID string, sharedView bool) ([]ConversationFollowUpRun, error) {
	path := "/api/unstable/assistant/conversations/" + url.PathEscape(conversationID) + "/follow-up-runs"
	if sharedView {
		path += "?shared_view=true"
	}
	resp, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	var out struct {
		Runs []ConversationFollowUpRun `json:"runs"`
	}
	if err := decodeJSONBody(&out, resp.Body, maxResponseBodyBytes); err != nil {
		return nil, fmt.Errorf("decode follow up runs: %w", err)
	}
	return out.Runs, nil
}

// CancelFollowUp cancels an open Follow Up via DELETE /api/unstable/assistant/follow-ups/{id}.
func (c *Client) CancelFollowUp(ctx context.Context, followUpID string) (FollowUp, error) {
	resp, err := c.do(ctx, http.MethodDelete, "/api/unstable/assistant/follow-ups/"+url.PathEscape(followUpID), nil)
	if err != nil {
		return FollowUp{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	var out FollowUp
	if err := decodeJSONBody(&out, resp.Body, maxResponseBodyBytes); err != nil {
		return FollowUp{}, fmt.Errorf("decode cancelled follow up: %w", err)
	}
	return out, nil
}

// ResumeFollowUp resumes future checks for a paused Follow Up via
// POST /api/unstable/assistant/follow-ups/{id}/resume.
func (c *Client) ResumeFollowUp(ctx context.Context, followUpID string, schedule FollowUpSchedule) (FollowUp, error) {
	body := struct {
		Schedule FollowUpSchedule `json:"schedule"`
	}{Schedule: schedule}
	resp, err := c.do(ctx, http.MethodPost, "/api/unstable/assistant/follow-ups/"+url.PathEscape(followUpID)+"/resume", body)
	if err != nil {
		return FollowUp{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	var out FollowUp
	if err := decodeJSONBody(&out, resp.Body, maxResponseBodyBytes); err != nil {
		return FollowUp{}, fmt.Errorf("decode resumed follow up: %w", err)
	}
	return out, nil
}
