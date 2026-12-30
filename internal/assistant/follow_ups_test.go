package assistant

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestFollowUpScheduleNextAt(t *testing.T) {
	base := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name     string
		schedule FollowUpSchedule
		now      time.Time
		want     time.Time
		wantOK   bool
	}{
		{
			name:     "once in future",
			schedule: FollowUpSchedule{Kind: FollowUpScheduleOnce, At: base.Add(5 * time.Minute)},
			now:      base,
			want:     base.Add(5 * time.Minute),
			wantOK:   true,
		},
		{
			name:     "once in past",
			schedule: FollowUpSchedule{Kind: FollowUpScheduleOnce, At: base.Add(-time.Second)},
			now:      base,
			wantOK:   false,
		},
		{
			name: "interval before first_at",
			schedule: FollowUpSchedule{
				Kind:           FollowUpScheduleInterval,
				EverySeconds:   300,
				FirstAt:        base.Add(2 * time.Minute),
				EndsAt:         base.Add(time.Hour),
				MaxOccurrences: 10,
			},
			now:    base,
			want:   base.Add(2 * time.Minute),
			wantOK: true,
		},
		{
			name: "interval mid-way rounds up to next tick",
			schedule: FollowUpSchedule{
				Kind:           FollowUpScheduleInterval,
				EverySeconds:   300,
				FirstAt:        base,
				EndsAt:         base.Add(time.Hour),
				MaxOccurrences: 10,
			},
			now:    base.Add(6 * time.Minute),
			want:   base.Add(10 * time.Minute),
			wantOK: true,
		},
		{
			name: "interval exhausted by max_occurrences",
			schedule: FollowUpSchedule{
				Kind:           FollowUpScheduleInterval,
				EverySeconds:   300,
				FirstAt:        base,
				EndsAt:         base.Add(time.Hour),
				MaxOccurrences: 2,
			},
			now:    base.Add(6 * time.Minute),
			wantOK: false,
		},
		{
			name: "interval past ends_at",
			schedule: FollowUpSchedule{
				Kind:           FollowUpScheduleInterval,
				EverySeconds:   300,
				FirstAt:        base,
				EndsAt:         base.Add(8 * time.Minute),
				MaxOccurrences: 10,
			},
			now:    base.Add(6 * time.Minute),
			wantOK: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := tc.schedule.NextAt(tc.now)
			if ok != tc.wantOK || !got.Equal(tc.want) {
				t.Fatalf("NextAt(%v) = (%v, %v), want (%v, %v)", tc.now, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestListFollowUps(t *testing.T) {
	tests := []struct {
		name           string
		conversationID string
		wantRawQuery   string
		body           string
		status         int
		wantCount      int
		wantErr        bool
	}{
		{
			name:           "filtered by conversation",
			conversationID: "11111111-1111-1111-1111-111111111111",
			wantRawQuery:   "conversation_id=11111111-1111-1111-1111-111111111111",
			status:         http.StatusOK,
			body: `{
				"follow_ups": [{
					"id": "fu-1",
					"conversation_id": "11111111-1111-1111-1111-111111111111",
					"instruction": "Check error rate on checkout-api",
					"schedule": {"kind": "once", "at": "2026-12-29T12:15:00Z"},
					"state": "active",
					"registration_state": "confirmed"
				}]
			}`,
			wantCount: 1,
		},
		{
			name:         "all creator follow ups",
			wantRawQuery: "",
			status:       http.StatusOK,
			body:         `{"follow_ups": []}`,
			wantCount:    0,
		},
		{
			name:    "feature flag disabled returns 404",
			status:  http.StatusNotFound,
			body:    `{"detail":"Follow Ups are not enabled"}`,
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/api/unstable/assistant/follow-ups" || r.URL.RawQuery != tc.wantRawQuery {
					t.Errorf("request = %s %s?%s, want GET /api/unstable/assistant/follow-ups?%s", r.Method, r.URL.Path, r.URL.RawQuery, tc.wantRawQuery)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()

			client := &Client{BaseURL: server.URL, APIKey: "k", AppKey: "a"}
			got, err := client.ListFollowUps(context.Background(), tc.conversationID)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				var apiErr *APIError
				if !errors.As(err, &apiErr) || apiErr.StatusCode != tc.status {
					t.Fatalf("err = %v, want APIError with status %d", err, tc.status)
				}
				return
			}
			if err != nil {
				t.Fatalf("ListFollowUps error: %v", err)
			}
			if len(got) != tc.wantCount {
				t.Fatalf("len(got) = %d, want %d", len(got), tc.wantCount)
			}
			if tc.wantCount == 1 {
				if got[0].ID != "fu-1" || got[0].State != FollowUpActive || got[0].Schedule.Kind != FollowUpScheduleOnce {
					t.Fatalf("unexpected follow up: %+v", got[0])
				}
			}
		})
	}
}

func TestListConversationFollowUpRuns(t *testing.T) {
	convID := "11111111-1111-1111-1111-111111111111"
	tests := []struct {
		name         string
		sharedView   bool
		wantRawQuery string
	}{
		{name: "owned conversation", sharedView: false, wantRawQuery: ""},
		{name: "shared view", sharedView: true, wantRawQuery: "shared_view=true"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				wantPath := "/api/unstable/assistant/conversations/" + convID + "/follow-up-runs"
				if r.Method != http.MethodGet || r.URL.Path != wantPath || r.URL.RawQuery != tc.wantRawQuery {
					t.Errorf("request = %s %s?%s, want GET %s?%s", r.Method, r.URL.Path, r.URL.RawQuery, wantPath, tc.wantRawQuery)
				}
				_, _ = io.WriteString(w, `{
					"runs": [{
						"id": "run-1",
						"follow_up_id": "fu-1",
						"instruction": "Watch rollout",
						"scheduled_for": "2026-12-29T12:10:00Z",
						"state": "completed",
						"skip_reason": null,
						"created_at": "2026-12-29T12:10:01Z"
					}]
				}`)
			}))
			defer server.Close()

			client := &Client{BaseURL: server.URL, APIKey: "k", AppKey: "a"}
			runs, err := client.ListConversationFollowUpRuns(context.Background(), convID, tc.sharedView)
			if err != nil {
				t.Fatalf("ListConversationFollowUpRuns error: %v", err)
			}
			if len(runs) != 1 || runs[0].ID != "run-1" || runs[0].State != FollowUpRunCompleted || runs[0].SkipReason != "" {
				t.Fatalf("unexpected runs: %+v", runs)
			}
		})
	}
}

func TestCancelAndResumeFollowUp(t *testing.T) {
	t.Run("cancel", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodDelete || r.URL.Path != "/api/unstable/assistant/follow-ups/fu-1" {
				t.Errorf("request = %s %s", r.Method, r.URL.Path)
			}
			_, _ = io.WriteString(w, `{"id":"fu-1","conversation_id":"conv-1","instruction":"Watch","schedule":{"kind":"once","at":"2026-12-29T12:15:00Z"},"state":"cancelled","registration_state":"confirmed"}`)
		}))
		defer server.Close()

		client := &Client{BaseURL: server.URL, APIKey: "k", AppKey: "a"}
		got, err := client.CancelFollowUp(context.Background(), "fu-1")
		if err != nil {
			t.Fatalf("CancelFollowUp error: %v", err)
		}
		if got.State != FollowUpCancelled {
			t.Fatalf("state = %q, want %q", got.State, FollowUpCancelled)
		}
	})

	t.Run("resume interval", func(t *testing.T) {
		first := time.Date(2026, 12, 29, 12, 15, 0, 0, time.UTC)
		ends := time.Date(2026, 12, 29, 13, 15, 0, 0, time.UTC)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			want := `{"schedule":{"kind":"interval","every_seconds":300,"first_at":"2026-12-29T12:15:00Z","ends_at":"2026-12-29T13:15:00Z","max_occurrences":12}}`
			if r.Method != http.MethodPost || r.URL.Path != "/api/unstable/assistant/follow-ups/fu-1/resume" || string(raw) != want {
				t.Errorf("request = %s %s body=%s, want body=%s", r.Method, r.URL.Path, string(raw), want)
			}
			_, _ = io.WriteString(w, `{"id":"fu-1","conversation_id":"conv-1","instruction":"Watch","schedule":{"kind":"interval","every_seconds":300,"first_at":"2026-12-29T12:15:00Z","ends_at":"2026-12-29T13:15:00Z","max_occurrences":12},"state":"active","registration_state":"pending"}`)
		}))
		defer server.Close()

		client := &Client{BaseURL: server.URL, APIKey: "k", AppKey: "a"}
		got, err := client.ResumeFollowUp(context.Background(), "fu-1", FollowUpSchedule{
			Kind:           FollowUpScheduleInterval,
			EverySeconds:   300,
			FirstAt:        first,
			EndsAt:         ends,
			MaxOccurrences: 12,
		})
		if err != nil {
			t.Fatalf("ResumeFollowUp error: %v", err)
		}
		if got.State != FollowUpActive || got.RegistrationState != "pending" {
			t.Fatalf("unexpected resumed follow up: %+v", got)
		}
	})
}
