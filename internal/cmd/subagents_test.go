package cmd

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/datadog-labs/bits-cli/internal/agent"
)

func TestSubagentOrganizationAndEnvironmentSelectEndpoint(t *testing.T) {
	clearStagingEnv(t)
	t.Chdir(t.TempDir())
	t.Setenv("BITS_FAKE_BACKEND", "")
	t.Setenv("BITS_CUSTOM_HEADERS", "")
	t.Setenv("DD_API_KEY", "test-api-key")
	t.Setenv("DD_APP_KEY", "test-app-key")
	const turnPath = "/api/v2/assistant/conversation/"
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	for _, test := range []struct {
		name         string
		value        string
		orgID        int
		lookupStatus int
		path         string
	}{
		{name: "org 2 default", orgID: 2, path: "/api/v2/assistant/conversation/"},
		{name: "org 2 disabled", orgID: 2, value: "0", path: "/api/v2/assistant/conversation/"},
		{name: "org 2 ignores other value", orgID: 2, value: "true", path: "/api/v2/assistant/conversation/"},
		{name: "other org", orgID: 3, path: "/api/v2/assistant/conversation/"},
		{name: "lookup unavailable", lookupStatus: http.StatusServiceUnavailable, path: "/api/v2/assistant/conversation/"},
		{name: "default", path: "/api/v2/assistant/conversation/"},
		{name: "enabled", value: "1", path: "/api/unstable/assistant/multi-agent/runs"},
		{name: "explicitly disabled", value: "0", path: "/api/v2/assistant/conversation/"},
		{name: "other value", value: "true", path: "/api/v2/assistant/conversation/"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("BITS_USE_EXPERIMENTAL_SUBAGENTS", test.value)
			requests := 0
			identityRequests := 0
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/legacy_current_user" {
					identityRequests++
					if test.lookupStatus != 0 {
						w.WriteHeader(test.lookupStatus)
						return
					}
					_, _ = fmt.Fprintf(w, `{"org":{"id":%d}}`, test.orgID)
					return
				}
				requests++
				// A turn goes to its conversation's endpoint; other requests
				// match their path exactly.
				matches := r.URL.Path == test.path
				if id, ok := strings.CutPrefix(r.URL.Path, turnPath); ok && test.path == turnPath {
					matches = agent.ValidConversationID(id)
				}
				if !matches {
					t.Errorf("endpoint=%s, want %s", r.URL.Path, test.path)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				if test.path == turnPath {
					_, _ = fmt.Fprintln(w, `{"data":{"type":"assistant-response","attributes":{"conversation_id":"11111111-1111-4111-8111-111111111111","structured_message":{"role":"assistant","message_id":"answer","content":{"type":"markdown_fragment","content":"answer"}}}}}`)
				} else {
					w.Header().Set("X-Assistant-Conversation-ID", "11111111-1111-4111-8111-111111111111")
					w.Header().Set("X-Assistant-Multi-Agent-Run-ID", "run")
					w.Header().Set("X-Assistant-Multi-Agent-Root-Agent-ID", "root")
					_, _ = fmt.Fprintln(w, `data: {"conversation_id":"11111111-1111-4111-8111-111111111111","run_id":"run","agent_id":"root","sequence":1,"type":"content.fragment_received","event":{"fragment":"answer"}}`)
					_, _ = fmt.Fprintln(w, `data: {"conversation_id":"11111111-1111-4111-8111-111111111111","run_id":"run","agent_id":"root","sequence":2,"type":"run.terminal","event":{"outcome":"completed"}}`)
				}
			}))
			defer server.Close()
			// Trust only the fixture certificate and route the validated API host locally.
			transport := server.Client().Transport.(*http.Transport).Clone()
			transport.TLSClientConfig.ServerName = "example.com"
			transport.Proxy = nil
			transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, server.Listener.Addr().String())
			}
			defer transport.CloseIdleConnections()
			http.DefaultTransport = transport
			args := []string{"run", "--prompt", "question", "--delivery", "adeep", "--auth", "api-key", "--site", "api.datadoghq.com", "--disable-local-access"}
			out, _, err := executeForTest(t, args)
			if identityRequests != 0 {
				t.Fatalf("identity requests = %d, want 0", identityRequests)
			}
			if err != nil || requests != 1 || !strings.Contains(out, `"response":"answer"`) {
				t.Fatalf("err=%v requests=%d output=%s", err, requests, out)
			}
		})
	}
}
