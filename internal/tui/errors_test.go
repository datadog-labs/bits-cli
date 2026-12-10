package tui

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"strings"
	"syscall"
	"testing"

	"github.com/datadog-labs/bits-cli/internal/agent"
	"github.com/datadog-labs/bits-cli/internal/assistant"
	"github.com/datadog-labs/bits-cli/internal/auth"
	"github.com/datadog-labs/bits-cli/internal/imageinput"
	"github.com/datadog-labs/bits-cli/internal/tui/chat"
)

func TestNoticeForError(t *testing.T) {
	t.Setenv(auth.EnvOrg, "")
	cases := []struct {
		name      string
		op        string
		err       error
		wantLevel chat.NoticeLevel
		wantText  string // exact match, unless wantSubstr is set
		substr    bool
	}{
		{
			name:      "corrupt session is actionable",
			err:       fmt.Errorf("token: %w", auth.ErrSessionCorrupt),
			wantLevel: chat.NoticeError,
			wantText:  "The stored Datadog login is unreadable. Run `bits logout`, then `bits login`.",
		},
		{
			name:      "unlock failure asks for restart",
			err:       fmt.Errorf("token: %w", auth.ErrSessionUnlock),
			wantLevel: chat.NoticeError,
			wantText:  "The Datadog login state could not be confirmed because its process lock could not be released. Restart Bits before continuing.",
		},
		{
			name:      "reauth required is actionable",
			err:       fmt.Errorf("token: %w", auth.ErrReauthRequired),
			wantLevel: chat.NoticeError,
			wantText:  "Your Datadog login expired. Run `bits login` again.",
		},
		{
			name:      "nondurable refresh is actionable",
			err:       fmt.Errorf("token: %w", auth.ErrSessionNotDurable),
			wantLevel: chat.NoticeError,
			wantText:  "The refreshed login could not be secured. Try again; if this continues, run `bits login`.",
		},
		{
			name:      "replaced session asks for restart",
			err:       fmt.Errorf("token: %w", auth.ErrSessionReplaced),
			wantLevel: chat.NoticeWarn,
			wantText:  "The active Datadog login changed. Restart Bits to use it.",
		},
		{
			name:      "an unreachable service is a network error",
			err:       &url.Error{Op: "Post", URL: "https://api.datadoghq.com", Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}},
			wantLevel: chat.NoticeError,
			wantText:  "Can't reach the assistant service. Check your network and Datadog site.",
		},
		{
			name:      "a missing file is not a network error",
			err:       &fs.PathError{Op: "open", Path: "/skills/SKILL.md", Err: syscall.ENOENT},
			wantLevel: chat.NoticeError,
			wantText:  "open /skills/SKILL.md:",
			substr:    true,
		},
		{
			name:      "an image that cannot be attached is named with its cause",
			err:       &imageinput.Error{Name: "shot.png", Err: &fs.PathError{Op: "stat", Path: "/tmp/shot.png", Err: syscall.ENOENT}},
			wantLevel: chat.NoticeError,
			wantText:  `Couldn't attach "shot.png": the file no longer exists.`,
		},
		{
			name:      "too many images is a warning",
			err:       imageinput.ErrTooManyImages,
			wantLevel: chat.NoticeWarn,
			wantText:  "Attach at most 4 images to a message.",
		},
		{
			name:      "api error maps through its status sentinel",
			err:       &assistant.APIError{StatusCode: 401},
			wantLevel: chat.NoticeError,
			wantText:  "Not authenticated. Run `bits login` again, or refresh your Datadog developer credentials.",
		},
		{
			name:      "not found without an input stays generic",
			err:       &assistant.APIError{StatusCode: 404},
			wantLevel: chat.NoticeError,
			wantText:  "That conversation could not be found.",
		},
		{
			name:      "not found opening a conversation",
			err:       &assistant.APIError{StatusCode: 404, Input: assistant.ConversationHistoryInput{ConversationID: "conv-1"}},
			wantLevel: chat.NoticeError,
			wantText:  "Couldn't open conversation \"conv-1\". It was not found.",
		},
		{
			name:      "not found deleting is a benign warning",
			err:       &assistant.APIError{StatusCode: 404, Input: assistant.DeleteConversationInput{ConversationID: "conv-1"}},
			wantLevel: chat.NoticeWarn,
			wantText:  "Conversation \"conv-1\" is already gone.",
		},
		{
			name:      "not found renaming names the operation",
			err:       &assistant.APIError{StatusCode: 404, Input: assistant.RenameConversationInput{ConversationID: "conv-1", Title: "x"}},
			wantLevel: chat.NoticeError,
			wantText:  "Couldn't rename conversation \"conv-1\". It was not found.",
		},
		{
			name:      "not found sharing names the operation",
			err:       &assistant.APIError{StatusCode: 404, Input: assistant.ShareConversationInput{ConversationID: "conv-1", Shared: true}},
			wantLevel: chat.NoticeError,
			wantText:  "Couldn't share conversation \"conv-1\". It was not found.",
		},
		{
			name:      "forbidden without an input stays generic",
			err:       &assistant.APIError{StatusCode: 403},
			wantLevel: chat.NoticeError,
			wantText:  "Your account doesn't have access to this.",
		},
		{
			name:      "forbidden opening a conversation names it",
			err:       &assistant.APIError{StatusCode: 403, Input: assistant.ConversationHistoryInput{ConversationID: "conv-1"}},
			wantLevel: chat.NoticeError,
			wantText:  "You don't have access to conversation \"conv-1\".",
		},
		{
			name:      "forbidden sharing names the operation",
			err:       &assistant.APIError{StatusCode: 403, Input: assistant.ShareConversationInput{ConversationID: "conv-1", Shared: true}},
			wantLevel: chat.NoticeError,
			wantText:  "You don't have permission to share conversation \"conv-1\".",
		},
		{
			name:      "bad request renaming hints at the title constraint",
			err:       &assistant.APIError{StatusCode: 400, Input: assistant.RenameConversationInput{ConversationID: "conv-1", Title: ""}},
			wantLevel: chat.NoticeError,
			wantText:  "Couldn't rename the conversation.",
		},
		{
			name:      "bad request sharing hints at the expiry constraint",
			err:       &assistant.APIError{StatusCode: 400, Input: assistant.ShareConversationInput{ConversationID: "conv-1", Shared: true}},
			wantLevel: chat.NoticeError,
			wantText:  "Couldn't share the conversation.",
		},
		{
			name:      "bad request without a known input stays generic",
			err:       &assistant.APIError{StatusCode: 400},
			wantLevel: chat.NoticeError,
			wantText:  "The assistant rejected the request as invalid.",
		},
		{
			name:      "rate limited is a warning",
			err:       &assistant.APIError{StatusCode: 429},
			wantLevel: chat.NoticeWarn,
			wantText:  "Rate limited by the assistant. Give it a moment and try again.",
		},
		{
			name:      "gateway timeout names the assistant service timeout",
			err:       &assistant.APIError{StatusCode: 504},
			wantLevel: chat.NoticeWarn,
			wantText:  "The assistant couldn't finish this request in time. Please try again shortly.",
		},
		{
			name:      "generic server error",
			err:       &assistant.APIError{StatusCode: 500},
			wantLevel: chat.NoticeError,
			wantText:  "The assistant service is having trouble. Try again shortly.",
		},
		{
			name:      "context deadline is distinct from a service timeout",
			err:       context.DeadlineExceeded,
			wantLevel: chat.NoticeWarn,
			wantText:  "This request took too long and was stopped. Please try again.",
		},
		{
			name:      "stream idle timeout is a local timeout, not a server error",
			err:       fmt.Errorf("%w: no data received for 6m0s", assistant.ErrStreamIdleTimeout),
			wantLevel: chat.NoticeWarn,
			wantText:  "The assistant stopped sending updates. Check your connection and try again.",
		},
		{
			name:      "history unsupported is a warning",
			err:       agent.ErrHistoryUnsupported,
			wantLevel: chat.NoticeWarn,
			wantText:  "This backend can't restore past conversations.",
		},
		{
			name:      "a read-only conversation is a warning",
			err:       agent.ErrReadOnlyConversation,
			wantLevel: chat.NoticeWarn,
			wantText:  "This conversation was shared with you, so it is read-only. Use /fork to continue in your own copy.",
		},
		{
			name:      "max turns",
			err:       agent.ErrMaxTurns,
			wantLevel: chat.NoticeError,
			wantText:  "The assistant kept working without finishing, so it was stopped at the turn limit.",
		},
		{
			name:      "unknown error falls back to its own text with the op prefix",
			op:        "restore failed",
			err:       errors.New("boom"),
			wantLevel: chat.NoticeError,
			wantText:  "restore failed: boom",
		},
		{
			name:      "unknown error without op keeps the raw text",
			err:       errors.New("boom"),
			wantLevel: chat.NoticeError,
			wantText:  "boom",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := noticeForError(tc.op, tc.err)
			if got.Level != tc.wantLevel {
				t.Errorf("level = %v, want %v", got.Level, tc.wantLevel)
			}
			// The original error is always embedded so raw detail stays printable.
			if !errors.Is(got.Err, tc.err) {
				t.Errorf("Err = %v, want it to wrap %v", got.Err, tc.err)
			}
			if tc.substr {
				if !strings.Contains(got.Text, tc.wantText) {
					t.Errorf("text = %q, want it to contain %q", got.Text, tc.wantText)
				}
			} else if got.Text != tc.wantText {
				t.Errorf("text = %q, want %q", got.Text, tc.wantText)
			}
		})
	}
}

func TestNoticeForErrorPrioritizesJoinedAuthFailure(t *testing.T) {
	t.Setenv(auth.EnvOrg, "")
	cases := []struct {
		name      string
		sentinel  error
		wantLevel chat.NoticeLevel
		wantText  string
	}{
		{
			name:      "corrupt session",
			sentinel:  auth.ErrSessionCorrupt,
			wantLevel: chat.NoticeError,
			wantText:  "The stored Datadog login is unreadable. Run `bits logout`, then `bits login`.",
		},
		{
			name:      "unlock failure",
			sentinel:  auth.ErrSessionUnlock,
			wantLevel: chat.NoticeError,
			wantText:  "The Datadog login state could not be confirmed because its process lock could not be released. Restart Bits before continuing.",
		},
		{
			name:      "reauth required",
			sentinel:  auth.ErrReauthRequired,
			wantLevel: chat.NoticeError,
			wantText:  "Your Datadog login expired. Run `bits login` again.",
		},
		{
			name:      "nondurable refresh",
			sentinel:  auth.ErrSessionNotDurable,
			wantLevel: chat.NoticeError,
			wantText:  "The refreshed login could not be secured. Try again; if this continues, run `bits login`.",
		},
		{
			name:      "replaced session",
			sentinel:  auth.ErrSessionReplaced,
			wantLevel: chat.NoticeWarn,
			wantText:  "The active Datadog login changed. Restart Bits to use it.",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			apiErr := &assistant.APIError{StatusCode: 401}
			joined := errors.Join(apiErr, fmt.Errorf("reject token: %w", tc.sentinel))
			got := noticeForError("send failed", joined)
			if got.Level != tc.wantLevel || got.Text != tc.wantText {
				t.Fatalf("notice = %+v, want level %v and text %q", got, tc.wantLevel, tc.wantText)
			}
			if got.Err != joined || !errors.Is(got.Err, tc.sentinel) || !errors.Is(got.Err, apiErr) {
				t.Fatalf("Err = %v, want original joined API and auth error", got.Err)
			}
		})
	}
}

func TestNoticeForErrorPrioritizesAuthOutcomeOverUnlock(t *testing.T) {
	t.Setenv(auth.EnvOrg, "")
	cases := []struct {
		name      string
		outcome   error
		wantLevel chat.NoticeLevel
		wantText  string
	}{
		{
			name:      "corrupt session",
			outcome:   auth.ErrSessionCorrupt,
			wantLevel: chat.NoticeError,
			wantText:  "The stored Datadog login is unreadable. Run `bits logout`, then `bits login`.",
		},
		{
			name:      "reauth required",
			outcome:   auth.ErrReauthRequired,
			wantLevel: chat.NoticeError,
			wantText:  "Your Datadog login expired. Run `bits login` again.",
		},
		{
			name:      "nondurable refresh",
			outcome:   auth.ErrSessionNotDurable,
			wantLevel: chat.NoticeError,
			wantText:  "The refreshed login could not be secured. Try again; if this continues, run `bits login`.",
		},
		{
			name:      "replaced session",
			outcome:   auth.ErrSessionReplaced,
			wantLevel: chat.NoticeWarn,
			wantText:  "The active Datadog login changed. Restart Bits to use it.",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			joined := errors.Join(
				&assistant.APIError{StatusCode: 401},
				fmt.Errorf("operation: %w", tc.outcome),
				fmt.Errorf("release: %w", auth.ErrSessionUnlock),
			)
			got := noticeForError("send failed", joined)
			if got.Level != tc.wantLevel || got.Text != tc.wantText {
				t.Fatalf("notice = %+v, want level %v and text %q", got, tc.wantLevel, tc.wantText)
			}
			if got.Err != joined || !errors.Is(got.Err, tc.outcome) || !errors.Is(got.Err, auth.ErrSessionUnlock) {
				t.Fatalf("Err = %v, want original joined outcome and unlock error", got.Err)
			}
		})
	}
}

// A nil error yields the empty notice (nothing to show).
func TestNoticeForErrorNil(t *testing.T) {
	if n := noticeForError("op", nil); !n.Empty() {
		t.Errorf("noticeForError(nil) = %+v, want empty", n)
	}
}

func TestNoticeForErrorWithBackendIncludesNamedOrgFlag(t *testing.T) {
	tests := []struct {
		name    string
		envOrg  string
		backend assistant.BackendStatus
		err     error
		want    string
		forbid  string
	}{
		{
			name:    "reauth required",
			backend: assistant.BackendStatus{Org: "staging", AuthenticationMode: "oauth"},
			err:     auth.ErrReauthRequired,
			want:    "bits login --org staging",
		},
		{
			name:    "default reauth pins default when BITS_ORG set",
			envOrg:  "staging",
			backend: assistant.BackendStatus{Org: auth.DefaultOrg, AuthenticationMode: "oauth"},
			err:     auth.ErrReauthRequired,
			want:    "bits login --org default",
		},
		{
			name:    "corrupt session",
			backend: assistant.BackendStatus{Org: "staging", AuthenticationMode: "oauth"},
			err:     auth.ErrSessionCorrupt,
			want:    "Run `bits logout --org staging`, then `bits login --org staging`.",
		},
		{
			name:    "unauthorized OAuth API error",
			backend: assistant.BackendStatus{Org: "staging", AuthenticationMode: "oauth"},
			err:     &assistant.APIError{StatusCode: 401},
			want:    "bits login --org staging",
		},
		{
			name:    "reauth preserves regional site",
			backend: assistant.BackendStatus{Org: "eu", Site: "https://api.datadoghq.eu", AuthenticationMode: "oauth"},
			err:     auth.ErrReauthRequired,
			want:    "bits login --org eu --site app.datadoghq.eu",
		},
		{
			name:    "unauthorized API-key error omits bits login",
			backend: assistant.BackendStatus{AuthenticationMode: "api-key"},
			err:     &assistant.APIError{StatusCode: 401},
			want:    "Refresh your Datadog API and application keys",
			forbid:  "bits login",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(auth.EnvOrg, tt.envOrg)
			got := noticeForErrorWithBackend("", tt.backend, tt.err)
			if !strings.Contains(got.Text, tt.want) {
				t.Fatalf("notice text = %q, want substring %q", got.Text, tt.want)
			}
			if tt.forbid != "" && strings.Contains(got.Text, tt.forbid) {
				t.Fatalf("notice text = %q, must not contain %q", got.Text, tt.forbid)
			}
		})
	}
}
