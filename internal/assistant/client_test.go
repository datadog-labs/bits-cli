package assistant

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"uuid"

	"github.com/datadog-labs/bits-cli/internal/terminal"
	"github.com/datadog-labs/bits-cli/internal/textsafe"
	"github.com/datadog-labs/bits-cli/internal/version"
)

// testConversationID names the conversation of a test turn.
const testConversationID = "0b6f1a52-2f2c-4c43-9a3e-1d2b3c4d5e6f"

// testClient points a Client at h with the httptest server's client for both
// the streaming and non-streaming paths. StreamIdleTimeout is left zero so it
// defaults (6m); idle-specific tests set it explicitly.
type staticAccessToken string

func (t staticAccessToken) AccessToken(context.Context) (string, error) { return string(t), nil }

type rejectingAccessToken struct {
	token    string
	rejected string
	calls    int
	err      error
}

func (t *rejectingAccessToken) AccessToken(context.Context) (string, error) { return t.token, nil }
func (t *rejectingAccessToken) RejectAccessToken(_ context.Context, token string) error {
	t.calls++
	t.rejected = token
	return t.err
}

func testClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &Client{
		BaseURL:      srv.URL,
		APIKey:       "api",
		AppKey:       "app",
		HTTPClient:   srv.Client(),
		StreamClient: srv.Client(),
	}
}

// textLine builds one wire line: an assistant-response carrying a markdown
// fragment. content is embedded raw, so callers control its size.
func textLine(convID, content string) string {
	return fmt.Sprintf(
		`{"data":{"type":"assistant-response","attributes":{"conversation_id":%q,"structured_message":{"role":"assistant","message_id":"m1","content":{"type":"markdown_fragment","content":%q}}}}}`+"\n\n",
		convID, content,
	)
}

// keepaliveLine builds one server keepalive line (no structured_message).
func keepaliveLine(convID string) string {
	return fmt.Sprintf(`{"data":{"type":"assistant-response","attributes":{"conversation_id":%q,"structured_message":null}}}`+"\n\n", convID)
}

// titleLine builds one title update line, which carries no structured_message.
func titleLine(convID, title string) string {
	return fmt.Sprintf(`{"data":{"type":"assistant-response","attributes":{"conversation_id":%q,"structured_message":null,"conversation_title":%q}}}`+"\n\n", convID, title)
}

func writeStream(t *testing.T, w http.ResponseWriter, lines ...string) {
	t.Helper()
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	for _, ln := range lines {
		if _, err := w.Write([]byte(ln)); err != nil {
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
	}
}

func decodeRequestProfile(t *testing.T, r *http.Request) string {
	t.Helper()
	var req struct {
		Data struct {
			Attributes struct {
				Profile string `json:"profile"`
			} `json:"attributes"`
		} `json:"data"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		t.Errorf("decode request: %v", err)
		return ""
	}
	return req.Data.Attributes.Profile
}

func TestDo_MapsStatusToSentinel(t *testing.T) {
	cases := []struct {
		status int
		want   error
	}{
		{http.StatusBadRequest, ErrBadRequest},
		{http.StatusUnauthorized, ErrUnauthorized},
		{http.StatusForbidden, ErrForbidden},
		{http.StatusNotFound, ErrNotFound},
		{http.StatusConflict, ErrConflict},
		{http.StatusTooManyRequests, ErrRateLimited},
		{http.StatusInternalServerError, ErrServer},
		{http.StatusServiceUnavailable, ErrServer},
	}
	for _, tc := range cases {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = fmt.Fprintf(w, `{"errors":[{"status":"%d","title":%q,"detail":"boom"}]}`, tc.status, http.StatusText(tc.status))
			})
			_, err := c.ConversationHistory(context.Background(), ConversationHistoryInput{ConversationID: "cid"})
			if err == nil {
				t.Fatalf("expected error for status %d", tc.status)
			}
			if !errors.Is(err, tc.want) {
				t.Errorf("errors.Is(%v, %v) = false", err, tc.want)
			}
			var apiErr *APIError
			if !errors.As(err, &apiErr) {
				t.Fatalf("expected *APIError, got %T", err)
			}
			if apiErr.StatusCode != tc.status {
				t.Errorf("StatusCode = %d, want %d", apiErr.StatusCode, tc.status)
			}
			if apiErr.Detail != "boom" {
				t.Errorf("Detail = %q, want %q", apiErr.Detail, "boom")
			}
		})
	}
}

func TestDo_FallsBackToRawBodyWhenNotJSONAPI(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = fmt.Fprint(w, "upstream exploded")
	})
	_, err := c.UserConversations(context.Background(), UserConversationsInput{})
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected *APIError, got %v", err)
	}
	if apiErr.StatusCode != http.StatusBadGateway {
		t.Errorf("StatusCode = %d, want 502", apiErr.StatusCode)
	}
	if apiErr.Detail != "upstream exploded" {
		t.Errorf("Detail = %q, want raw body", apiErr.Detail)
	}
	if !errors.Is(err, ErrServer) {
		t.Errorf("502 should unwrap to ErrServer")
	}
}

// Without a page size the request stays bare, so the server keeps its default.
func TestUserConversationsSendsPageSizeOnlyWhenSet(t *testing.T) {
	for in, want := range map[UserConversationsInput]string{{}: "", {PageSize: 16}: "page_size=16"} {
		var got string
		c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
			got = r.URL.RawQuery
			_, _ = fmt.Fprint(w, conversationsBody)
		})
		if _, err := c.UserConversations(context.Background(), in); err != nil {
			t.Fatalf("%+v: %v", in, err)
		}
		if got != want {
			t.Errorf("%+v: query = %q, want %q", in, got, want)
		}
	}
}

func TestCurrentUserFetchesProfileAndMatchingOrganization(t *testing.T) {
	var gotMethod, gotPath, gotSurface string
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotSurface = r.Header.Get("X-Datadog-Bits-Surface")
		w.Header().Set("Content-Type", "application/vnd.api+json")
		_, _ = fmt.Fprint(w, `{
			"data": {
				"type": "users",
				"id": "user-uuid",
				"attributes": {
					"name": "Bits User",
					"handle": "bits.user@example.com",
					"email": "bits.user@example.com",
					"title": "Engineer",
					"icon": "avatar.png",
					"verified": true,
					"service_account": false,
					"disabled": false,
					"created_at": "2026-01-01T00:00:00Z",
					"modified_at": "2026-01-02T00:00:00Z",
					"allowed_login_methods": ["PASSWORD"],
					"status": "Active",
					"mfa_enabled": true,
					"last_login_time": "2026-01-03T00:00:00Z"
				},
				"relationships": {
					"org": {"data": {"type": "orgs", "id": "org-uuid"}},
					"roles": {"data": [{"type": "roles", "id": "role-uuid"}]}
				}
			},
			"included": [
				{"type": "roles", "id": "role-uuid", "attributes": {"name": "Datadog Standard Role"}},
				{"type": "permissions", "id": "permission-uuid", "attributes": {"name": "user_self_profile_read"}},
				{"type": "orgs", "id": "other-org", "attributes": {"name": "Wrong Org", "public_id": "wrong"}},
				{"type": "orgs", "id": "org-uuid", "attributes": {"name": "Bits Staging", "public_id": "bits-staging"}}
			]
		}`)
	})

	got, err := c.CurrentUser(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := CurrentUser{
		ID:             "user-uuid",
		Name:           "Bits User",
		Handle:         "bits.user@example.com",
		Email:          "bits.user@example.com",
		Organization:   "Bits Staging",
		OrganizationID: "bits-staging",
	}
	if got != want {
		t.Fatalf("current user = %+v, want %+v", got, want)
	}
	if gotMethod != http.MethodGet || gotPath != "/api/v2/current_user" || gotSurface != "cli" {
		t.Fatalf("request = %s %s surface=%q", gotMethod, gotPath, gotSurface)
	}
}

func TestSend_StreamsTextAndConversationID(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		writeStream(t, w, textLine("conv-xyz", "hello "), textLine("conv-xyz", "world"))
	})
	var got strings.Builder
	convID, err := c.Send(context.Background(), "hi", SendOptions{ConversationID: testConversationID}, func(ar AssistantResponse) error {
		if ct := ar.Data.Attributes.StructuredMessage.Content; ct.Kind() == KindText {
			got.WriteString(ct.TextBody())
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if convID != "conv-xyz" {
		t.Errorf("convID = %q, want conv-xyz", convID)
	}
	if got.String() != "hello world" {
		t.Errorf("text = %q, want %q", got.String(), "hello world")
	}
}

func TestSend_RequiresConfiguredResponseHeaderBeforeStreaming(t *testing.T) {
	for _, test := range []struct {
		name      string
		ack       string
		wantError bool
	}{
		{name: "missing", wantError: true},
		{name: "wrong value", ack: "other-value", wantError: true},
		{name: "accepted", ack: "expected-value"},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
				if test.ack != "" {
					w.Header().Set("X-Request-Accepted", test.ack)
				}
				writeStream(t, w, textLine("conv-1", "hello"))
			})
			c.RequiredStreamHeaderName = "X-Request-Accepted"
			c.RequiredStreamHeaderValue = "expected-value"
			called := false
			_, err := c.Send(context.Background(), "hi", SendOptions{ConversationID: testConversationID}, func(AssistantResponse) error {
				called = true
				return nil
			})
			if (err != nil) != test.wantError || called == test.wantError {
				t.Fatalf("error = %v, callback called = %v", err, called)
			}
			if test.wantError && !errors.Is(err, ErrStreamRejected) {
				t.Fatalf("error = %v, want ErrStreamRejected", err)
			}
		})
	}
}

func TestSend_RequiredResponseHeaderRejectsRedirect(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Request-Accepted", "expected-value")
		writeStream(t, w, textLine("conv-1", "hello"))
	}))
	t.Cleanup(target.Close)
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	})
	c.RequiredStreamHeaderName = "X-Request-Accepted"
	c.RequiredStreamHeaderValue = "expected-value"
	called := false
	_, err := c.Send(context.Background(), "hi", SendOptions{ConversationID: testConversationID}, func(AssistantResponse) error {
		called = true
		return nil
	})
	if !errors.Is(err, ErrStreamRejected) || called {
		t.Fatalf("redirected guarded stream: error = %v, callback called = %v, want ErrStreamRejected", err, called)
	}
}

func TestSubscribe_StreamsTaskReplayMarkerAndLive(t *testing.T) {
	const id = "0b6f1a52-2f2c-4c43-9a3e-1d2b3c4d5e6f"
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v2/assistant/conversation/"+id+"/subscribe" ||
			r.URL.Query().Get("subtask_id") != "assistant-task.1" {
			t.Errorf("request = %s %s", r.Method, r.URL)
		}
		writeStream(t, w, textLine(id, "replayed"), keepaliveLine(id), titleLine(id, "Ignored"),
			`{"data":{"type":"assistant-response","attributes":{"structured_message":{"role":"assistant","message_id":"replay_complete","content":{"type":"replay_complete","replay_kind":"full"}}}}}`+"\n\n",
			textLine(id, "live"))
	})
	var got []string
	err := c.Subscribe(context.Background(), id, SubscribeOptions{TaskID: "assistant-task.1"}, func(msg Message) error {
		got = append(got, msg.Content.Type+":"+msg.Content.TextBody())
		return nil
	})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	want := []string{"markdown_fragment:replayed", "replay_complete:", "markdown_fragment:live"}
	if !slices.Equal(got, want) {
		t.Errorf("messages = %q, want %q", got, want)
	}
}

// A snapshot request carries close_after_replay, so the stream ends at the
// marker instead of staying open for live messages.
func TestSubscribe_CloseAfterReplayEndsAtTheMarker(t *testing.T) {
	const id = "0b6f1a52-2f2c-4c43-9a3e-1d2b3c4d5e6f"
	marker := `{"data":{"type":"assistant-response","attributes":{"structured_message":{"role":"assistant","message_id":"replay_complete","content":{"type":"replay_complete","replay_kind":"full"}}}}}` + "\n\n"
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("close_after_replay") == "true" {
			writeStream(t, w, textLine(id, "replayed"), marker)
			return
		}
		writeStream(t, w, textLine(id, "replayed"), marker)
		<-r.Context().Done()
	})
	var got []string
	err := c.Subscribe(context.Background(), id, SubscribeOptions{CloseAfterReplay: true}, func(msg Message) error {
		got = append(got, msg.Content.Type)
		return nil
	})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	if want := []string{"markdown_fragment", "replay_complete"}; !slices.Equal(got, want) {
		t.Errorf("messages = %q, want %q", got, want)
	}
}

// A turn goes to its conversation's endpoint, named the same in the path and
// the body. An id the path cannot carry unchanged never reaches the server.
func TestSend_NamesTheConversationInPathAndBody(t *testing.T) {
	for _, test := range []struct {
		name    string
		id      string
		invalid bool
	}{
		{name: "new conversation", id: uuid.NewV4().String()},
		{name: "existing conversation", id: testConversationID},
		{name: "missing id", id: "", invalid: true},
		{name: "id the path would change", id: "a/b", invalid: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var request Request
			requests := 0
			c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				requests++
				if want := "/api/v2/assistant/conversation/" + test.id; r.Method != http.MethodPost || r.URL.EscapedPath() != want {
					t.Errorf("request = %s %s, want POST %s", r.Method, r.URL.EscapedPath(), want)
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					t.Errorf("decode request: %v", err)
				}
				writeStream(t, w, textLine(test.id, "hello"))
			})
			id, err := c.Send(context.Background(), "first prompt", SendOptions{ConversationID: test.id}, nil)
			if test.invalid {
				if err == nil || requests != 0 {
					t.Fatalf("error = %v after %d requests, want a local rejection", err, requests)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			attrs := request.Data.Attributes
			if attrs.ConversationID != test.id || attrs.Message != "first prompt" || id != test.id {
				t.Fatalf("body conversation %q, message %#v, returned %q; want %q", attrs.ConversationID, attrs.Message, id, test.id)
			}
		})
	}
}

func TestSend_IncludesModelAndInferenceMode(t *testing.T) {
	var request Request
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		writeStream(t, w)
	})
	_, err := c.Send(context.Background(), "hello", SendOptions{ConversationID: testConversationID, Model: "openai/gpt-5.5", InferenceMode: "deep"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	attrs := request.Data.Attributes
	if attrs.Model != "openai/gpt-5.5" || attrs.InferenceMode != "deep" {
		t.Fatalf("model/inference mode = %q/%q, want openai/gpt-5.5/deep", attrs.Model, attrs.InferenceMode)
	}
}

func TestSend_PerToolInputStreaming(t *testing.T) {
	tools := []ClientTool{
		{Name: "preview", StreamInput: true},
		{Name: "ordinary"},
		{Name: "disabled", StreamInput: false},
	}
	requests := 0
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Data struct {
				Attributes map[string]json.RawMessage `json:"attributes"`
			} `json:"data"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		requests++
		attrs := req.Data.Attributes
		if _, exists := attrs["capabilities"]; exists {
			t.Error("request includes removed capabilities field")
		}
		var definitions []struct {
			Name        string `json:"name"`
			StreamInput bool   `json:"stream_input"`
		}
		if err := json.Unmarshal(attrs["client_tools"], &definitions); err != nil {
			t.Error(err)
			return
		}
		if len(definitions) != 3 || !definitions[0].StreamInput || definitions[1].StreamInput || definitions[2].StreamInput {
			t.Errorf("per-tool streaming flags = %+v", definitions)
		}
		writeStream(t, w, textLine("conv-1", "ok"))
	})
	for _, message := range []any{"go", []ClientToolResponse{{Status: ToolStatusSuccess}}} {
		if _, err := c.Send(context.Background(), message, SendOptions{ConversationID: "conv-1", ClientTools: tools}, func(AssistantResponse) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	if requests != 2 {
		t.Fatalf("requests = %d, want 2", requests)
	}
}

func TestSend_DefaultsToCLIProfile(t *testing.T) {
	var gotProfile, gotSurface string
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotSurface = r.Header.Get("X-Datadog-Bits-Surface")
		gotProfile = decodeRequestProfile(t, r)
		writeStream(t, w)
	})

	if _, err := c.Send(context.Background(), "hi", SendOptions{ConversationID: testConversationID}, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if gotProfile != "cli" {
		t.Errorf("profile = %q, want cli", gotProfile)
	}
	if gotSurface != "cli" {
		t.Errorf("X-Datadog-Bits-Surface = %q, want cli", gotSurface)
	}
}

func TestSend_PreservesExplicitProfile(t *testing.T) {
	var got string
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		got = decodeRequestProfile(t, r)
		writeStream(t, w)
	})

	if _, err := c.Send(context.Background(), "hi", SendOptions{ConversationID: testConversationID, Profile: ProfileWebUI}, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if got != "web_ui" {
		t.Errorf("profile = %q, want web_ui", got)
	}
}

func TestSend_SurfacesInBandError(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		writeStream(t, w,
			textLine("conv-1", "partial answer"),
			`{"errors":[{"status":"504","title":"Request timed out","detail":"The assistant stopped producing updates. Please retry."}]}`+"\n\n",
		)
	})
	var lines int
	convID, err := c.Send(context.Background(), "hi", SendOptions{ConversationID: testConversationID}, func(ar AssistantResponse) error {
		if ar.Data.Attributes.StructuredMessage.Content.Kind() == KindText {
			lines++
		}
		return nil
	})
	if err == nil {
		t.Fatal("expected an in-band error to surface")
	}
	if !errors.Is(err, ErrServer) {
		t.Errorf("504 in-band error should unwrap to ErrServer, got %v", err)
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		if apiErr.StatusCode != http.StatusGatewayTimeout {
			t.Errorf("StatusCode = %d, want 504", apiErr.StatusCode)
		}
		if !strings.Contains(apiErr.Detail, "stopped producing updates") {
			t.Errorf("Detail = %q", apiErr.Detail)
		}
	} else {
		t.Fatalf("expected *APIError, got %T", err)
	}
	if lines != 1 {
		t.Errorf("expected the pre-error content line to be delivered, got %d", lines)
	}
	if convID != "conv-1" {
		t.Errorf("convID = %q, want conv-1", convID)
	}
}

func TestSend_IdleTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const idle = 50 * time.Millisecond
		c := pipeStreamClient(idle, func(ctx context.Context, pw *io.PipeWriter) {
			_, _ = io.WriteString(pw, textLine("conv-1", "first"))
			<-ctx.Done()
			_ = pw.CloseWithError(ctx.Err())
		})

		start := time.Now()
		_, err := c.Send(context.Background(), "hi", SendOptions{ConversationID: testConversationID}, nil)
		elapsed := time.Since(start)
		if err == nil {
			t.Fatal("expected an idle-timeout error")
		}
		if !errors.Is(err, ErrStreamIdleTimeout) {
			t.Fatalf("expected ErrStreamIdleTimeout, got %v", err)
		}
		if errors.Is(err, ErrServer) {
			t.Errorf("local idle timeout must not look like a server error: %v", err)
		}
		if !errors.Is(err, ErrStreamBroken) {
			t.Errorf("an idle stream had started, so it must read as broken: %v", err)
		}
		if !strings.Contains(err.Error(), "no data received") {
			t.Errorf("err = %q, want idle-timeout message", err)
		}
		if elapsed != idle {
			t.Errorf("idle timeout took %s, want %s", elapsed, idle)
		}
	})
}

func TestSend_CallerCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := pipeStreamClient(0, func(ctx context.Context, pw *io.PipeWriter) {
			_, _ = io.WriteString(pw, textLine("conv-1", "first"))
			<-ctx.Done()
			_ = pw.CloseWithError(ctx.Err())
		})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		gotFirst := make(chan struct{})
		go func() {
			select {
			case <-gotFirst:
			case <-ctx.Done():
				return
			}
			synctest.Wait()
			cancel()
		}()

		_, err := c.Send(ctx, "hi", SendOptions{ConversationID: testConversationID}, func(AssistantResponse) error {
			close(gotFirst)
			return nil
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})
}

// Only a stream that fails after the server began answering reads as
// broken: a caller may follow such a turn, but must not follow one the server
// refused or one the caller stopped.
func TestSend_TellsABrokenStreamFromARefusal(t *testing.T) {
	dropAfter := func(record string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			writeStream(t, w, textLine("conv-1", "first")+record)
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Errorf("hijack: %v", err)
				return
			}
			if err := conn.Close(); err != nil {
				t.Errorf("close: %v", err)
			}
		}
	}
	for _, test := range []struct {
		name            string
		handler         http.HandlerFunc
		cancelOnLine    bool
		wantBroken      bool
		wantSyntaxError bool
		wantStatus      int
		wantRetryAfter  time.Duration
	}{
		{name: "connection drops mid-answer", handler: dropAfter(""), wantBroken: true},
		{name: "connection drops mid-record", handler: dropAfter(`{"data":{"type":"assist`), wantBroken: true},
		{
			name: "malformed record",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				writeStream(t, w, textLine("conv-1", "first")+"{not json}\n\n")
			},
			wantSyntaxError: true,
		},
		{name: "malformed record before a drop", handler: dropAfter("{not json}\n"), wantSyntaxError: true},
		{
			name: "refused before answering",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Retry-After", "7")
				w.WriteHeader(http.StatusServiceUnavailable)
			},
			wantStatus:     http.StatusServiceUnavailable,
			wantRetryAfter: 7 * time.Second,
		},
		{
			name: "in-band error",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				writeStream(t, w, `{"errors":[{"status":"500","title":"Internal Server Error"}]}`+"\n\n")
			},
			wantStatus: http.StatusInternalServerError,
		},
		{
			name: "caller stops",
			handler: func(w http.ResponseWriter, r *http.Request) {
				writeStream(t, w, textLine("conv-1", "first"))
				<-r.Context().Done()
			},
			cancelOnLine: true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := testClient(t, test.handler)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			_, err := c.Send(ctx, "hi", SendOptions{ConversationID: testConversationID}, func(AssistantResponse) error {
				if test.cancelOnLine {
					cancel()
				}
				return nil
			})
			if err == nil {
				t.Fatal("Send succeeded, want an error")
			}
			if got := errors.Is(err, ErrStreamBroken); got != test.wantBroken {
				t.Errorf("broken = %v, want %v: %v", got, test.wantBroken, err)
			}
			if test.cancelOnLine && !errors.Is(err, context.Canceled) {
				t.Errorf("err = %v, want context.Canceled", err)
			}
			var syntaxErr *json.SyntaxError
			if got := errors.As(err, &syntaxErr); got != test.wantSyntaxError {
				t.Errorf("JSON syntax error = %v, want %v: %v", got, test.wantSyntaxError, err)
			}
			var apiErr *APIError
			if test.wantStatus == 0 {
				if errors.As(err, &apiErr) {
					t.Errorf("err = %v, want no APIError", err)
				}
				return
			}
			if !errors.As(err, &apiErr) || apiErr.StatusCode != test.wantStatus || apiErr.RetryAfter != test.wantRetryAfter {
				t.Fatalf("err = %#v, want status %d retry after %s", err, test.wantStatus, test.wantRetryAfter)
			}
		})
	}
}

func TestSend_HandlesLargeLine(t *testing.T) {
	// Comfortably under the 32 MiB default cap but well past the old 8 MiB
	// limit: a legitimately large line must still be delivered.
	big := strings.Repeat("a", 9<<20)
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		writeStream(t, w, textLine("conv-1", big))
	})
	var got int
	_, err := c.Send(context.Background(), "hi", SendOptions{ConversationID: testConversationID}, func(ar AssistantResponse) error {
		got = len(ar.Data.Attributes.StructuredMessage.Content.TextBody())
		return nil
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if got != len(big) {
		t.Errorf("received content length = %d, want %d", got, len(big))
	}
}

func TestSend_SkipsKeepalive(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		writeStream(t, w,
			keepaliveLine("conv-1"),
			textLine("conv-1", "real content"),
			keepaliveLine("conv-1"),
			titleLine("conv-1", "Checkout latency"),
		)
	})
	var calls int
	var got, title string
	convID, err := c.Send(context.Background(), "hi", SendOptions{ConversationID: testConversationID}, func(ar AssistantResponse) error {
		calls++
		if ar.Data.Attributes.ConversationTitle != "" {
			title = ar.Data.Attributes.ConversationTitle
			return nil
		}
		got = ar.Data.Attributes.StructuredMessage.Content.TextBody()
		return nil
	})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if calls != 2 {
		t.Errorf("callback invoked %d times, want 2 (keepalives filtered, title kept)", calls)
	}
	if title != "Checkout latency" {
		t.Errorf("title = %q, want %q", title, "Checkout latency")
	}
	if got != "real content" {
		t.Errorf("content = %q, want %q", got, "real content")
	}
	if convID != "conv-1" {
		t.Errorf("convID = %q, want conv-1 (captured even from keepalives)", convID)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func synctestClient(idle time.Duration, rt roundTripFunc) *Client {
	hc := &http.Client{Transport: rt}
	return &Client{
		BaseURL:           "https://api.test",
		APIKey:            "api",
		AppKey:            "app",
		HTTPClient:        hc,
		StreamClient:      hc,
		StreamIdleTimeout: idle,
	}
}

func pipeStreamClient(idle time.Duration, stream func(ctx context.Context, pw *io.PipeWriter)) *Client {
	return synctestClient(idle, func(req *http.Request) (*http.Response, error) {
		pr, pw := io.Pipe()
		go stream(req.Context(), pw)
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"text/event-stream"}},
			Body:       pr,
		}, nil
	})
}

func TestSend_KeepalivesResetIdleTimeout(t *testing.T) {
	// The stream's total duration far exceeds StreamIdleTimeout, but periodic
	// keepalives bridge every gap, so the turn completes rather than tripping
	// the idle watchdog. This mirrors the real server holding a long "thinking"
	// turn open with 30s pings. Keepalives are the only thing that makes this
	// safe, so a pass proves they reset the timer; they are still filtered from
	// the callback, so only the two real content lines are delivered.
	synctest.Test(t, func(t *testing.T) {
		const (
			idle  = 200 * time.Millisecond
			gap   = 40 * time.Millisecond // 5x margin under idle
			pings = 10
		)
		c := pipeStreamClient(idle, func(ctx context.Context, pw *io.PipeWriter) {
			defer func() {
				if err := ctx.Err(); err != nil {
					t.Errorf("stream request canceled before EOF: %v", err)
				}
				_ = pw.Close()
			}()
			_, _ = io.WriteString(pw, textLine("conv-1", "part1"))
			for range pings {
				time.Sleep(gap)
				_, _ = io.WriteString(pw, keepaliveLine("conv-1"))
			}
			time.Sleep(gap)
			_, _ = io.WriteString(pw, textLine("conv-1", "part2"))
		})

		var got strings.Builder
		var calls int
		start := time.Now()
		_, err := c.Send(context.Background(), "hi", SendOptions{ConversationID: testConversationID}, func(ar AssistantResponse) error {
			calls++
			got.WriteString(ar.Data.Attributes.StructuredMessage.Content.TextBody())
			return nil
		})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("Send: %v (keepalives should have kept the stream alive)", err)
		}
		if got.String() != "part1part2" || calls != 2 {
			t.Errorf("got %q in %d callbacks, want %q in 2 (keepalives filtered)", got.String(), calls, "part1part2")
		}
		if elapsed < idle {
			t.Errorf("stream finished in %s, expected to outlast the %s idle timeout", elapsed, idle)
		}
	})
}

func TestSend_RejectsOversizedLine(t *testing.T) {
	// A line past MaxLineBytes must fail cleanly rather than grow unbounded.
	big := strings.Repeat("a", 256*1024)
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		writeStream(t, w, textLine("conv-1", big))
	})
	c.MaxLineBytes = 128 * 1024
	_, err := c.Send(context.Background(), "hi", SendOptions{ConversationID: testConversationID}, nil)
	if err == nil {
		t.Fatal("expected an error for an oversized line")
	}
	if !strings.Contains(err.Error(), "exceeds max size") {
		t.Errorf("error = %v, want it to mention the size cap", err)
	}
}

func TestDo_RetriesTransientStatusThenSucceeds(t *testing.T) {
	var n atomic.Int32
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		if n.Add(1) <= 2 { // fail the first two attempts
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, `{"data":{"attributes":{"conversations":[]}}}`)
	})
	c.MaxRetries = 2
	c.RetryBaseDelay = time.Millisecond
	if _, err := c.UserConversations(context.Background(), UserConversationsInput{}); err != nil {
		t.Fatalf("UserConversations: %v", err)
	}
	if got := n.Load(); got != 3 {
		t.Errorf("attempts = %d, want 3 (2 retries + success)", got)
	}
}

func TestDo_ExhaustsRetriesThenReturnsError(t *testing.T) {
	var n atomic.Int32
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		n.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	})
	c.MaxRetries = 2
	c.RetryBaseDelay = time.Millisecond
	_, err := c.UserConversations(context.Background(), UserConversationsInput{})
	if !errors.Is(err, ErrServer) {
		t.Fatalf("want ErrServer, got %v", err)
	}
	if got := n.Load(); got != 3 {
		t.Errorf("attempts = %d, want 3", got)
	}
}

func TestDo_DoesNotRetryNonRetryableStatus(t *testing.T) {
	var n atomic.Int32
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		n.Add(1)
		w.WriteHeader(http.StatusNotFound)
		_, _ = fmt.Fprint(w, `{"errors":[{"status":"404","detail":"nope"}]}`)
	})
	c.MaxRetries = 3
	c.RetryBaseDelay = time.Millisecond
	_, err := c.ConversationHistory(context.Background(), ConversationHistoryInput{ConversationID: "cid"})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	if got := n.Load(); got != 1 {
		t.Errorf("attempts = %d, want 1 (4xx is not retried)", got)
	}
}

func TestDo_PreservesRetryAfterOnError(t *testing.T) {
	tests := []struct {
		name           string
		call           func(c *Client) error
		status         int
		retryAfter     string
		maxRetries     int
		wantAttempts   int32
		wantRetryAfter time.Duration
	}{
		{
			name: "exhausted idempotent retries keep RetryAfter",
			call: func(c *Client) error {
				_, err := c.UserConversations(context.Background(), UserConversationsInput{})
				return err
			},
			status:         http.StatusServiceUnavailable,
			retryAfter:     "7",
			maxRetries:     1,
			wantAttempts:   2,
			wantRetryAfter: 7 * time.Second,
		},
		{
			name: "non-idempotent request keeps RetryAfter",
			call: func(c *Client) error {
				_, err := c.ForkConversation(context.Background(), testConversationID, "")
				return err
			},
			status:         http.StatusTooManyRequests,
			retryAfter:     "12",
			maxRetries:     2,
			wantAttempts:   1,
			wantRetryAfter: 12 * time.Second,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var attempts atomic.Int32
				c := synctestClient(0, func(_ *http.Request) (*http.Response, error) {
					attempts.Add(1)
					return &http.Response{
						StatusCode: tt.status,
						Header:     http.Header{"Retry-After": {tt.retryAfter}},
						Body:       io.NopCloser(strings.NewReader(fmt.Sprintf(`{"errors":[{"status":"%d"}]}`, tt.status))),
					}, nil
				})
				c.MaxRetries = tt.maxRetries
				c.RetryBaseDelay = time.Millisecond

				err := tt.call(c)
				var apiErr *APIError
				if !errors.As(err, &apiErr) {
					t.Fatalf("err = %v, want *APIError", err)
				}
				if apiErr.StatusCode != tt.status || apiErr.RetryAfter != tt.wantRetryAfter {
					t.Fatalf("apiErr = (status %d, retryAfter %s), want (status %d, retryAfter %s)",
						apiErr.StatusCode, apiErr.RetryAfter, tt.status, tt.wantRetryAfter)
				}
				if got := attempts.Load(); got != tt.wantAttempts {
					t.Fatalf("attempts = %d, want %d", got, tt.wantAttempts)
				}
			})
		})
	}
}

type netTimeoutError struct{}

func (netTimeoutError) Error() string   { return "net/http: timeout awaiting response headers" }
func (netTimeoutError) Timeout() bool   { return true }
func (netTimeoutError) Temporary() bool { return false }

func TestDo_ClientTimeoutVsTransientTransportError(t *testing.T) {
	tests := []struct {
		name         string
		rt           func(attempts *atomic.Int32) roundTripFunc
		wantAttempts int32
		wantErr      error
	}{
		{
			name: "client timeout is not retried",
			rt: func(attempts *atomic.Int32) roundTripFunc {
				return func(req *http.Request) (*http.Response, error) {
					attempts.Add(1)
					<-req.Context().Done()
					return nil, req.Context().Err()
				}
			},
			wantAttempts: 1,
			wantErr:      context.DeadlineExceeded,
		},
		{
			name: "net.Error timeout is not retried",
			rt: func(attempts *atomic.Int32) roundTripFunc {
				return func(_ *http.Request) (*http.Response, error) {
					attempts.Add(1)
					return nil, netTimeoutError{}
				}
			},
			wantAttempts: 1,
			wantErr:      netTimeoutError{},
		},
		{
			name: "transient transport error still retries",
			rt: func(attempts *atomic.Int32) roundTripFunc {
				return func(_ *http.Request) (*http.Response, error) {
					if attempts.Add(1) < 3 {
						return nil, io.ErrUnexpectedEOF
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(`{"data":{"attributes":{"conversations":[]}}}`)),
					}, nil
				}
			},
			wantAttempts: 3,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var attempts atomic.Int32
				hc := &http.Client{
					Timeout:   50 * time.Millisecond,
					Transport: tt.rt(&attempts),
				}
				c := &Client{
					BaseURL:        "https://api.test",
					APIKey:         "api",
					AppKey:         "app",
					HTTPClient:     hc,
					StreamClient:   hc,
					MaxRetries:     2,
					RetryBaseDelay: time.Millisecond,
				}

				_, err := c.UserConversations(context.Background(), UserConversationsInput{})
				if tt.wantErr != nil {
					if !errors.Is(err, tt.wantErr) {
						t.Fatalf("err = %v, want %v", err, tt.wantErr)
					}
				} else if err != nil {
					t.Fatalf("UserConversations: %v", err)
				}
				if got := attempts.Load(); got != tt.wantAttempts {
					t.Fatalf("attempts = %d, want %d", got, tt.wantAttempts)
				}
			})
		})
	}
}

func TestStopRetriesTransientFailures(t *testing.T) {
	for _, test := range []struct {
		name     string
		statuses []int
		want     error
		attempts int32
	}{
		{name: "stopped", statuses: []int{http.StatusNoContent}, attempts: 1},
		{name: "timed out then stopped", statuses: []int{http.StatusGatewayTimeout, http.StatusNoContent}, attempts: 2},
		{name: "not permitted", statuses: []int{http.StatusForbidden}, want: ErrForbidden, attempts: 1},
		{name: "keeps failing", statuses: []int{http.StatusGatewayTimeout}, want: ErrServer, attempts: 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			var n atomic.Int32
			c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/api/v2/assistant/conversation/cid/stop" {
					t.Errorf("request = %s %s", r.Method, r.URL.Path)
				}
				i := min(int(n.Add(1)), len(test.statuses)) - 1
				w.WriteHeader(test.statuses[i])
			})
			c.MaxRetries = 2
			c.RetryBaseDelay = time.Millisecond
			err := c.Stop(context.Background(), "cid")
			if (test.want == nil) != (err == nil) || test.want != nil && !errors.Is(err, test.want) {
				t.Fatalf("err = %v, want %v", err, test.want)
			}
			if got := n.Load(); got != test.attempts {
				t.Errorf("attempts = %d, want %d", got, test.attempts)
			}
		})
	}
}

func TestSend_DoesNotRetry(t *testing.T) {
	// The streaming POST must never retry: the API has no idempotency key, so a
	// retried turn would be recorded twice.
	var n atomic.Int32
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		n.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = fmt.Fprint(w, `{"errors":[{"status":"503","detail":"busy"}]}`)
	})
	c.MaxRetries = 5
	c.RetryBaseDelay = time.Millisecond
	_, err := c.Send(context.Background(), "hi", SendOptions{ConversationID: testConversationID}, nil)
	if !errors.Is(err, ErrServer) {
		t.Fatalf("want ErrServer, got %v", err)
	}
	if got := n.Load(); got != 1 {
		t.Errorf("POST attempts = %d, want 1 (streaming POST is never retried)", got)
	}
}

func TestUnauthorizedMarksOAuthTokenStaleWithoutRetry(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		name := "idempotent"
		if streaming {
			name = "streaming"
		}
		t.Run(name, func(t *testing.T) {
			var requests atomic.Int32
			c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = fmt.Fprint(w, `{"errors":[{"status":"401"}]}`)
			})
			source := &rejectingAccessToken{token: "rejected-token"}
			c.TokenSource = source
			c.MaxRetries = 3
			var requestErr error
			if streaming {
				_, requestErr = c.Send(context.Background(), "hi", SendOptions{ConversationID: testConversationID}, nil)
			} else {
				_, requestErr = c.ExperimentalToolFlags(context.Background())
			}
			if !errors.Is(requestErr, ErrUnauthorized) {
				t.Fatalf("error = %v, want ErrUnauthorized", requestErr)
			}
			if requests.Load() != 1 {
				t.Fatalf("requests = %d, want no automatic retry", requests.Load())
			}
			if source.calls != 1 || source.rejected != "rejected-token" {
				t.Fatalf("rejections = %d, token = %q", source.calls, source.rejected)
			}
		})
	}
}

func TestUnauthorizedSurfacesTokenRejectionPersistenceError(t *testing.T) {
	storeErr := errors.New("keyring unavailable")
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = fmt.Fprint(w, `{"errors":[{"status":"401"}]}`)
	})
	c.TokenSource = &rejectingAccessToken{token: "rejected-token", err: storeErr}
	_, err := c.ExperimentalToolFlags(context.Background())
	if !errors.Is(err, ErrUnauthorized) || !errors.Is(err, storeErr) {
		t.Fatalf("error = %v, want unauthorized joined with store error", err)
	}
}

// Only a token source that takes back a rejected token gets new credentials
// for a later request; API keys and a fixed token stay the same.
func TestRefreshesCredentials(t *testing.T) {
	for _, test := range []struct {
		name   string
		source AccessTokenSource
		want   bool
	}{
		{name: "API keys"},
		{name: "fixed token", source: staticAccessToken("token")},
		{name: "refreshing token", source: &rejectingAccessToken{token: "token"}, want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := testClient(t, nil)
			c.TokenSource = test.source
			if got := c.RefreshesCredentials(); got != test.want {
				t.Fatalf("RefreshesCredentials() = %v, want %v", got, test.want)
			}
		})
	}
}

func TestRetryAfterDelay(t *testing.T) {
	if d, ok := retryAfterDelay(http.Header{"Retry-After": {"2"}}); !ok || d != 2*time.Second {
		t.Errorf("delta-seconds: got %v ok=%v, want 2s true", d, ok)
	}
	if _, ok := retryAfterDelay(http.Header{}); ok {
		t.Error("absent Retry-After should report ok=false")
	}
	future := time.Now().Add(3 * time.Second).UTC().Format(http.TimeFormat)
	if d, ok := retryAfterDelay(http.Header{"Retry-After": {future}}); !ok || d <= 0 || d > 4*time.Second {
		t.Errorf("http-date: got %v ok=%v, want ~3s true", d, ok)
	}
}

func TestNewRequest_SetsOAuthBearerWithoutAPIKeys(t *testing.T) {
	var authorization, apiKey, appKey string
	const accessToken = "opaque-access-token"
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		authorization = r.Header.Get("Authorization")
		apiKey = r.Header.Get("DD-API-KEY")
		appKey = r.Header.Get("DD-APPLICATION-KEY")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, `{"data":{"attributes":{"flags":{}}}}`)
	})
	c.TokenSource = staticAccessToken(accessToken)
	if _, err := c.ExperimentalToolFlags(context.Background()); err != nil {
		t.Fatalf("ExperimentalToolFlags: %v", err)
	}
	if authorization != "Bearer "+accessToken {
		t.Errorf("Authorization = %q", authorization)
	}
	if apiKey != "" || appKey != "" {
		t.Errorf("API key headers must be absent in OAuth mode: %q/%q", apiKey, appKey)
	}
}

func TestNewRequest_SetsHeaders(t *testing.T) {
	var gotAPI, gotApp, gotContentType, gotSurface, gotUserAgent string
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotUserAgent = r.Header.Get("User-Agent")
		gotAPI = r.Header.Get("DD-API-KEY")
		gotApp = r.Header.Get("DD-APPLICATION-KEY")
		gotContentType = r.Header.Get("Content-Type")
		gotSurface = r.Header.Get("X-Datadog-Bits-Surface")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, `{"data":{"attributes":{"flags":{}}}}`)
	})
	if _, err := c.ExperimentalToolFlags(context.Background()); err != nil {
		t.Fatalf("ExperimentalToolFlags: %v", err)
	}
	if gotAPI != "api" || gotApp != "app" {
		t.Errorf("auth headers = %q/%q, want api/app", gotAPI, gotApp)
	}
	if gotContentType != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", gotContentType)
	}
	if gotSurface != "cli" {
		t.Errorf("X-Datadog-Bits-Surface = %q, want cli", gotSurface)
	}
	if gotUserAgent != UserAgent() {
		t.Errorf("User-Agent = %q, want %q", gotUserAgent, UserAgent())
	}
}

// The backend reads the product before the first space, so an unidentified
// terminal sends exactly what earlier releases did.
func TestUserAgent(t *testing.T) {
	legacy := fmt.Sprintf("bits-cli/%s (%s/%s)", version.Build(), runtime.GOOS, runtime.GOARCH)
	for name, tc := range map[string]struct {
		env  terminal.Env
		want string
	}{
		"unidentified": {env: terminal.Env{}, want: legacy},
		"terminal":     {env: terminal.Env{Terminal: "rex"}, want: legacy + " term/rex"},
		"every dimension": {
			env:  terminal.Env{Terminal: "ghostty", Multiplexer: "tmux", SSH: true},
			want: legacy + " term/ghostty mux/tmux ssh",
		},
		"ssh only": {env: terminal.Env{SSH: true}, want: legacy + " ssh"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := userAgent(tc.env); got != tc.want {
				t.Fatalf("userAgent() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestClientBackendStatusReportsConfiguredAuthenticationWithoutCredentials(t *testing.T) {
	oauthClient, err := NewOAuthClient("https://api.us3.datadoghq.com", staticAccessToken("oauth-secret"))
	if err != nil {
		t.Fatal(err)
	}
	apiClient, err := NewAPIKeyClient("https://api.datadoghq.eu", "api-secret", "app-secret")
	if err != nil {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name string
		got  BackendStatus
		want BackendStatus
	}{
		{
			name: "oauth",
			got:  oauthClient.BackendStatus(),
			want: BackendStatus{Site: "https://api.us3.datadoghq.com", AuthenticationMode: "oauth", AuthenticationState: "configured, not verified", HasCredentials: true},
		},
		{
			name: "api key",
			got:  apiClient.BackendStatus(),
			want: BackendStatus{Site: "https://api.datadoghq.eu", AuthenticationMode: "api-key", AuthenticationState: "configured, not verified", HasCredentials: true},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.got != test.want {
				t.Fatalf("backend status = %+v, want %+v", test.got, test.want)
			}
			formatted := fmt.Sprintf("%+v", test.got)
			for _, secret := range []string{"oauth-secret", "api-secret", "app-secret"} {
				if strings.Contains(formatted, secret) {
					t.Fatalf("backend status exposed a credential: %s", formatted)
				}
			}
		})
	}
}

func TestRawSnippetCapsInlinedErrorBytes(t *testing.T) {
	body := []byte(strings.Repeat("x", 8192))
	detail := httpError(body, http.StatusBadGateway, "GET", "/x").Detail
	if !strings.HasSuffix(detail, "…[truncated]") {
		t.Fatalf("detail = %q..., want a truncation marker", detail[:64])
	}
	if len(detail) > maxRawSnippetBytes+len("…[truncated]") {
		t.Fatalf("detail length = %d, want at most the %d-byte cap plus marker", len(detail), maxRawSnippetBytes)
	}
	if got, want := httpError([]byte(" upstream exploded\n"), 502, "GET", "/x").Detail, "upstream exploded"; got != want {
		t.Fatalf("short body detail = %q, want %q", got, want)
	}
}

func TestRawSnippetNeutralizesTerminalControls(t *testing.T) {
	body := []byte("boom\x1b]52;c;base64-payload\x07 and \x1b[31mred\x1b[0m\nalso\tTab\x07\x0b")
	msg := httpError(body, http.StatusBadGateway, "GET", "/x").Error()
	for _, bad := range []string{"\x1b", "\x07", "\n", "\t", "\x0b"} {
		if strings.Contains(msg, bad) {
			t.Fatalf("error message %q contains control %q", msg, bad)
		}
	}
	if !strings.Contains(msg, "boom]52;c;base64-payload") {
		t.Fatalf("error message %q lost the visible body text", msg)
	}
}

func TestRawSnippetKeepsContentBeforeAnInvalidByte(t *testing.T) {
	body := []byte("x\xff" + strings.Repeat("y", 600) + "z")
	detail := httpError(body, http.StatusBadGateway, "GET", "/x").Detail
	if !strings.HasPrefix(detail, "x\uFFFD") {
		t.Fatalf("detail = %q, want the leading content kept with the invalid byte repaired", detail)
	}
	if !strings.HasSuffix(detail, "…[truncated]") {
		t.Fatalf("detail = %q, want a truncation marker", detail)
	}
}

func TestRawSnippetCutsOnARuneBoundary(t *testing.T) {
	// 200 three-byte runes; the 512-byte cut lands mid-rune (170*3 = 510).
	body := []byte(strings.Repeat("\u20ac", 200))
	detail := httpError(body, http.StatusBadGateway, "GET", "/x").Detail
	if got, want := strings.TrimSuffix(detail, "…[truncated]"), strings.Repeat("\u20ac", 170); got != want {
		t.Fatalf("detail = %q, want %d whole runes plus the marker", detail, 170)
	}
}

func TestRawSnippetRepairsUTF8BeforeCapping(t *testing.T) {
	// Interleaving invalid bytes with valid ones is the worst case for repair
	// after a byte cut: every invalid byte can triple past the cap.
	bodies := [][]byte{
		bytes.Repeat([]byte{0xFF}, 4096),
		bytes.Repeat([]byte{0xFF, 'a'}, 2048),
	}
	for _, body := range bodies {
		detail := httpError(body, http.StatusBadGateway, "GET", "/x").Detail
		if len(detail) > maxRawSnippetBytes+len("…[truncated]") {
			t.Fatalf("detail length = %d, want at most the %d-byte cap plus marker", len(detail), maxRawSnippetBytes)
		}
		if len(detail) > maxRawSnippetBytes && !strings.HasSuffix(detail, "…[truncated]") {
			t.Fatalf("detail = %q, want a truncation marker", detail)
		}
	}
}

// envelopeDetail carries an OSC clipboard-injection escape, a bidi override,
// and padding past the cap; none of it may reach Error() verbatim.
var envelopeDetail = "\x1b]52;c;base64-payload\x07trojan\u202Ereversed" + strings.Repeat("x", 4096)

func envelopeJSON(t *testing.T, detail string) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"errors": []map[string]any{
			{"status": "502", "title": "Bad Gateway", "detail": detail, "code": "\u202Ecode"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func assertNoUnsafeControls(t *testing.T, msg string) {
	t.Helper()
	for _, r := range msg {
		if r < 0x20 || r == 0x7f || r >= 0x80 && r <= 0x9f || textsafe.IsBidiControl(r) {
			t.Fatalf("error message %q contains unsafe control %U", msg, r)
		}
	}
}

func assertSanitizedEnvelopeError(t *testing.T, err error) {
	t.Helper()
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("error = %v, want *APIError", err)
	}
	if apiErr.StatusCode != http.StatusBadGateway {
		t.Fatalf("StatusCode = %d, want the envelope's 502", apiErr.StatusCode)
	}
	assertNoUnsafeControls(t, apiErr.Error())
	if !strings.Contains(apiErr.Error(), "trojanreversed") {
		t.Fatalf("error message %q lost the visible detail text", apiErr.Error())
	}
	if strings.Contains(apiErr.Error(), "\u202E") || strings.Contains(apiErr.Code, "\u202E") {
		t.Fatalf("error message %q kept a bidi override", apiErr.Error())
	}
	if got, want := apiErr.Code, "code"; got != want {
		t.Fatalf("Code = %q, want %q with the bidi control dropped", got, want)
	}
	if len(apiErr.Detail) > maxRawSnippetBytes+len("…[truncated]") {
		t.Fatalf("detail length = %d, want at most the %d-byte cap plus marker", len(apiErr.Detail), maxRawSnippetBytes)
	}
}

func TestHTTPAPIErrorSanitizesEnvelopeText(t *testing.T) {
	body := envelopeJSON(t, envelopeDetail)
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write(body)
	})
	_, err := c.Send(context.Background(), "hi", SendOptions{ConversationID: testConversationID}, nil)
	assertSanitizedEnvelopeError(t, err)
}

func TestStreamAPIErrorSanitizesEnvelopeText(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		writeStream(t, w, string(envelopeJSON(t, envelopeDetail)))
	})
	_, err := c.Send(context.Background(), "hi", SendOptions{ConversationID: testConversationID}, nil)
	assertSanitizedEnvelopeError(t, err)
}

func TestSendDecodeErrorCapsRawLine(t *testing.T) {
	long := `{"data":{"broken":"` + strings.Repeat("a", 4096)
	c := testClient(t, func(w http.ResponseWriter, _ *http.Request) {
		writeStream(t, w, long)
	})
	_, err := c.Send(context.Background(), "hi", SendOptions{ConversationID: testConversationID}, nil)
	if err == nil || !strings.Contains(err.Error(), "decode stream line") {
		t.Fatalf("error = %v, want a decode stream line error", err)
	}
	if !strings.Contains(err.Error(), "…[truncated]") {
		t.Fatalf("error = %v, want a truncation marker", err)
	}
	if len(err.Error()) > maxRawSnippetBytes+512 {
		t.Fatalf("error length = %d, want the raw quote capped", len(err.Error()))
	}
}

func TestCurrentOrganizationID(t *testing.T) {
	for _, test := range []struct {
		name, body string
		want       int64
		wantError  bool
	}{
		{name: "active organization", body: `{"org":{"id":2},"orgs":[3,4]}`, want: 2},
		{name: "other organization", body: `{"org":{"id":3},"orgs":[2,4]}`, want: 3},
		{name: "missing organization", body: `{}`},
		{name: "invalid response", body: `not json`, wantError: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/api/v1/legacy_current_user" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
				}
				_, _ = fmt.Fprint(w, test.body)
			})
			got, err := c.CurrentOrganizationID(context.Background())
			if got != test.want || (err != nil) != test.wantError {
				t.Fatalf("organization = %d, error = %v; want %d, error = %v", got, err, test.want, test.wantError)
			}
		})
	}
}

// newTransport wraps http.DefaultTransport's DialContext rather than replacing
// it, and treats keepalive tuning as best effort so an unsupported socket
// option does not discard an established connection.
func TestNewTransport_PreservesDialerAndKeepsConnWhenKeepaliveFails(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	accepted := make(chan struct{})
	go func() {
		defer close(accepted)
		if srvConn, err := ln.Accept(); err == nil {
			_ = srvConn.Close()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-accepted
	})
	raw, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	// Closing the TCPConn makes SetKeepAliveConfig fail on every OS, exercising
	// the best-effort path without relying on platform-specific syscalls.
	if err := raw.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	custom := original.(*http.Transport).Clone()
	var dialedAddr string
	custom.DialContext = func(_ context.Context, _, addr string) (net.Conn, error) {
		dialedAddr = addr
		return raw, nil
	}
	http.DefaultTransport = custom

	tr := newTransport()
	got, err := tr.DialContext(context.Background(), "tcp", "example.invalid:443")
	if err != nil {
		t.Fatalf("DialContext returned error when keepalive config failed: %v", err)
	}
	if dialedAddr != "example.invalid:443" {
		t.Errorf("dialed addr = %q, want %q", dialedAddr, "example.invalid:443")
	}
	if got != raw {
		t.Errorf("DialContext conn = %v, want %v", got, raw)
	}
}
