// Package assistant is a bare-bones client for the Datadog Bits AI
// Assistant HTTP API. It targets the same API the Datadog UI uses when you
// chat with Bits, and is intended to drive a remote agent loop.
//
// A turn is sent to its conversation's endpoint
// (POST /api/v2/assistant/conversation/{id}), which returns a stream of
// newline-delimited JSON, where each line is a complete AssistantResponse.
package assistant

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/datadog-labs/bits-cli/internal/terminal"
	"github.com/datadog-labs/bits-cli/internal/version"
)

const (
	// defaultRequestTimeout bounds ordinary non-streaming requests. It matches the
	// server's own non-streaming request timeout (30s).
	defaultRequestTimeout = 30 * time.Second
	// defaultStreamIdleTimeout bounds the gap between streamed lines on the
	// POST. The server pings every 30s and reports its own idle 504 after about
	// five minutes without producer updates, but the client deliberately does
	// not rely on those keepalives: the watchdog sits above the server's limit
	// so a server that pings irregularly (or not at all) still gets to report
	// its own error. The watchdog is a last resort for dead connections. It
	// intentionally does NOT cap total turn duration.
	defaultStreamIdleTimeout = 6 * time.Minute
	// defaultMaxLineBytes caps a single streamed line so a malformed/endless line
	// can't grow unbounded (the HTTP client sets no body limit). Generous enough
	// for any legitimate line; overridable via Client.MaxLineBytes.
	defaultMaxLineBytes = 128 << 20 // 128 MiB
	// defaultMaxRetries is the number of extra attempts for idempotent,
	// non-streaming requests on transient failures.
	defaultMaxRetries = 2
	// defaultRetryBaseDelay is the base backoff between retries.
	defaultRetryBaseDelay = 200 * time.Millisecond
	// maxRetryDelay caps a single backoff wait.
	maxRetryDelay = 5 * time.Second
)

// AccessTokenSource returns a current OAuth access token. Implementations may
// refresh and persist rotating tokens before returning.
type AccessTokenSource interface {
	AccessToken(context.Context) (string, error)
}

type accessTokenRejector interface {
	RejectAccessToken(context.Context, string) error
}

// Client talks to the Bits AI assistant API over HTTP.
type Client struct {
	BaseURL     string
	WebOrigin   string
	Org         string
	APIKey      string
	AppKey      string
	TokenSource AccessTokenSource
	// HTTPClient handles non-streaming requests (history, conversations,
	// skills, flags, rename, share, delete). Its Timeout bounds the whole
	// request. Nil falls back to fallbackHTTPClient.
	HTTPClient *http.Client
	// StreamClient handles the streaming POST. It must NOT set an overall
	// Timeout, since that would cap total turn duration; idle detection is
	// handled per-read via StreamIdleTimeout. Nil falls back to HTTPClient.
	StreamClient *http.Client
	// StreamIdleTimeout is the maximum gap between streamed lines before the
	// stream is considered wedged. Zero uses defaultStreamIdleTimeout.
	StreamIdleTimeout time.Duration
	// MaxLineBytes caps the size of a single streamed line. Zero uses
	// defaultMaxLineBytes. A larger line fails the stream (wrapping
	// bufio.ErrTooLong) rather than growing unbounded in memory.
	MaxLineBytes int
	// CustomHeaders are extra headers added to every request. They are applied
	// before the headers the client manages, which therefore always win. Use
	// ParseCustomHeaders to build one.
	CustomHeaders http.Header
	// RequiredStreamHeader is checked before any streamed response is delivered.
	RequiredStreamHeaderName  string
	RequiredStreamHeaderValue string
	// MaxRetries is the number of extra attempts for idempotent, non-streaming
	// requests (GET/DELETE/PUT) on transient failures (network errors,
	// 429/502/503/504). Negative is treated as 0. The streaming POST (Send) is
	// never retried: the API has no idempotency key, so a retried turn would be
	// recorded twice.
	MaxRetries int
	// RetryBaseDelay is the base for exponential backoff between retries. Zero
	// uses defaultRetryBaseDelay.
	RetryBaseDelay time.Duration
}

// BackendStatus is the non-secret connection metadata a local surface may
// render. It intentionally cannot carry tokens, API keys, or user identity.
type BackendStatus struct {
	Site                string
	WebOrigin           string
	Org                 string
	AuthenticationMode  string
	AuthenticationState string
	// HasCredentials means a successful request proves these credentials.
	HasCredentials bool
}

// CurrentUser is the small, non-secret subset of the Datadog user profile that
// local status surfaces may display. Roles and permissions returned by the API
// are deliberately not retained.
type CurrentUser struct {
	// ID is the user's UUID, which conversations name as their owner.
	ID             string
	Name           string
	Handle         string
	Email          string
	Organization   string
	OrganizationID string
}

// BackendStatus reports how this client was constructed without inspecting or
// exposing its credentials. Construction only proves that credentials were
// configured; status surfaces promote that state after an observed request.
func (c *Client) BackendStatus() BackendStatus {
	mode := "api-key"
	if c.TokenSource != nil {
		mode = "oauth"
	}
	return BackendStatus{
		Site:                c.BaseURL,
		WebOrigin:           c.WebOrigin,
		Org:                 c.Org,
		AuthenticationMode:  mode,
		AuthenticationState: "configured, not verified",
		HasCredentials:      true,
	}
}

// newTransport returns a tuned transport: pooled connections plus bounded
// dial/TLS/response-header phases so a black-holed endpoint fails fast before
// the first byte, without capping a healthy streaming body.
func newTransport() *http.Transport {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConns = 100
	tr.MaxIdleConnsPerHost = 10
	tr.IdleConnTimeout = 90 * time.Second
	tr.TLSHandshakeTimeout = 10 * time.Second
	// Fork creation may wait for a 45-second server-side transaction.
	// Ordinary requests retain their shorter HTTP client deadline.
	tr.ResponseHeaderTimeout = 60 * time.Second
	// A stream can be silent for minutes while the assistant works, so a
	// dropped network would otherwise go unnoticed until a read deadline.
	// TCP keepalives and HTTP/2 pings detect a dead link in about 30s.
	dial := tr.DialContext
	if dial == nil {
		dial = (&net.Dialer{Timeout: 30 * time.Second}).DialContext
	}
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if tcp, ok := conn.(*net.TCPConn); ok && err == nil {
			// Keepalive tuning is best effort: unsupported options (such as
			// TCP_KEEPCNT on older Windows) must not fail an established dial.
			_ = tcp.SetKeepAliveConfig(net.KeepAliveConfig{
				Enable:   true,
				Idle:     15 * time.Second,
				Interval: 5 * time.Second,
				Count:    3,
			})
		}
		return conn, err
	}
	tr.HTTP2 = &http.HTTP2Config{SendPingTimeout: 15 * time.Second, PingTimeout: 10 * time.Second}
	return tr
}

// checkRedirect follows redirects like the stdlib default but drops the
// DD-* API key headers when the origin (scheme, host, or port) changes; the
// stdlib only strips Authorization and Cookie.
func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return fmt.Errorf("stopped after 10 redirects")
	}
	if len(via) > 0 && !sameOrigin(req.URL, via[0].URL) {
		req.Header.Del("DD-API-KEY")
		req.Header.Del("DD-APPLICATION-KEY")
	}
	return nil
}

// sameOrigin compares two URLs' origins with default ports normalized, so
// https://h equals https://h:443 while a scheme change or any other host or
// port difference does not.
func sameOrigin(a, b *url.URL) bool {
	if a.Scheme != b.Scheme ||
		!strings.EqualFold(a.Hostname(), b.Hostname()) {
		return false
	}
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return p
		}
		if u.Scheme == "https" {
			return "443"
		}
		return "80"
	}
	return port(a) == port(b)
}

// fallbackHTTPClient mirrors http.DefaultClient apart from the redirect
// key-drop policy.
var fallbackHTTPClient = &http.Client{CheckRedirect: checkRedirect}

// NewAPIKeyClient builds the explicit developer/CI fallback client. The site
// is never defaulted: the caller must name the Datadog API site explicitly so
// credentials cannot silently target a different environment.
func NewAPIKeyClient(baseURL, apiKey, appKey string) (*Client, error) {
	if apiKey == "" || appKey == "" {
		return nil, fmt.Errorf("DD_API_KEY and DD_APP_KEY must both be set")
	}
	if strings.TrimSpace(baseURL) == "" {
		return nil, fmt.Errorf("a Datadog API site is required for api-key authentication; pass --site explicitly")
	}
	client := newClient(baseURL)
	client.APIKey = apiKey
	client.AppKey = appKey
	return client, nil
}

// NewOAuthClient builds a Client backed by a refreshing OAuth token source.
func NewOAuthClient(baseURL string, source AccessTokenSource) (*Client, error) {
	if source == nil {
		return nil, fmt.Errorf("OAuth token source is required")
	}
	if strings.TrimSpace(baseURL) == "" {
		return nil, fmt.Errorf("OAuth Datadog site is required")
	}
	client := newClient(baseURL)
	client.TokenSource = source
	return client, nil
}

func newClient(baseURL string) *Client {
	tr := newTransport()
	return &Client{
		BaseURL:           strings.TrimRight(baseURL, "/"),
		HTTPClient:        &http.Client{Timeout: defaultRequestTimeout, Transport: tr, CheckRedirect: checkRedirect},
		StreamClient:      &http.Client{Transport: tr, CheckRedirect: checkRedirect}, // no total timeout; idle-bounded
		StreamIdleTimeout: defaultStreamIdleTimeout,
		MaxLineBytes:      defaultMaxLineBytes,
		MaxRetries:        defaultMaxRetries,
		RetryBaseDelay:    defaultRetryBaseDelay,
	}
}

func (c *Client) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return fallbackHTTPClient
}

func (c *Client) streamClient() *http.Client {
	if c.StreamClient != nil {
		return c.StreamClient
	}
	return c.httpClient()
}

func (c *Client) streamIdleTimeout() time.Duration {
	if c.StreamIdleTimeout > 0 {
		return c.StreamIdleTimeout
	}
	return defaultStreamIdleTimeout
}

func (c *Client) maxLineBytes() int {
	if c.MaxLineBytes > 0 {
		return c.MaxLineBytes
	}
	return defaultMaxLineBytes
}

func (c *Client) maxRetries() int {
	if c.MaxRetries < 0 {
		return 0
	}
	return c.MaxRetries
}

func (c *Client) retryBaseDelay() time.Duration {
	if c.RetryBaseDelay > 0 {
		return c.RetryBaseDelay
	}
	return defaultRetryBaseDelay
}

// newRequest builds an authenticated JSON request. body is marshaled when non-nil.
func (c *Client) newRequest(ctx context.Context, method, path string, body any) (*http.Request, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("marshal request: %w", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, reader)
	if err != nil {
		return nil, err
	}
	// Applied first, then the managed set is cleared, so a header that reached
	// this point unvalidated cannot displace or impersonate a credential.
	for name, values := range c.CustomHeaders {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	deleteManagedHeaders(req.Header)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Datadog-Bits-Surface", "cli")
	// A custom User-Agent stands for another client, so the terminal headers,
	// which repeat our User-Agent tokens one fact per header for backend
	// metrics, go only with the User-Agent built here.
	if req.Header.Get("User-Agent") == "" {
		env := terminal.Detect(os.Getenv)
		req.Header.Set("User-Agent", userAgent(env))
		if env.Terminal != "" {
			req.Header.Set("X-Datadog-Bits-Cli-Terminal", env.Terminal)
		}
		if env.Multiplexer != "" {
			req.Header.Set("X-Datadog-Bits-Cli-Multiplexer", env.Multiplexer)
		}
		if env.SSH {
			req.Header.Set("X-Datadog-Bits-Cli-Remote", "ssh")
		}
	}
	if c.TokenSource != nil {
		token, err := c.TokenSource.AccessToken(ctx)
		if err != nil {
			return nil, fmt.Errorf("get OAuth access token: %w", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
	} else {
		req.Header.Set("DD-API-KEY", c.APIKey)
		req.Header.Set("DD-APPLICATION-KEY", c.AppKey)
	}
	return req, nil
}

// UserAgent identifies the build, platform, and terminal. The backend parses
// only the leading bits-cli/<version>, so terminal tokens follow the platform.
func UserAgent() string {
	return userAgent(terminal.Detect(os.Getenv))
}

func userAgent(env terminal.Env) string {
	tokens := []string{fmt.Sprintf("bits-cli/%s (%s/%s)", version.Build(), runtime.GOOS, runtime.GOARCH)}
	if env.Terminal != "" {
		tokens = append(tokens, "term/"+env.Terminal)
	}
	if env.Multiplexer != "" {
		tokens = append(tokens, "mux/"+env.Multiplexer)
	}
	if env.SSH {
		tokens = append(tokens, "ssh")
	}
	return strings.Join(tokens, " ")
}

// RefreshesCredentials reports whether credentials the server rejected can
// be replaced for a later request: an OAuth token is refreshed, API keys are
// sent again unchanged.
func (c *Client) RefreshesCredentials() bool {
	_, ok := c.TokenSource.(accessTokenRejector)
	return ok
}

// rejectAccessToken marks the exact bearer generation rejected by the server
// so a later, independently initiated request refreshes it without replaying
// the failed operation.
func (c *Client) rejectAccessToken(ctx context.Context, req *http.Request) error {
	rejector, ok := c.TokenSource.(accessTokenRejector)
	if !ok {
		return nil
	}
	token, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		return nil
	}
	if err := rejector.RejectAccessToken(ctx, token); err != nil {
		return fmt.Errorf("mark rejected OAuth token stale: %w", err)
	}
	return nil
}

// do issues a non-streaming request and returns the response for the caller to
// decode. On a >=400 status it closes the body and returns a typed *APIError.
// It retries transient failures for idempotent requests only; the streaming
// POST does not go through do and is never retried.
func (c *Client) do(ctx context.Context, method, path string, body any) (*http.Response, error) {
	return c.doWithClient(ctx, c.httpClient(), method, path, body, method != http.MethodPost)
}

func (c *Client) doWithClient(ctx context.Context, client *http.Client, method, path string, body any, idempotent bool) (*http.Response, error) {
	attempts := 1
	if idempotent {
		attempts = c.maxRetries() + 1
	}
	var lastErr error
	var wait time.Duration // Retry-After from the previous response, if any
	for attempt := range attempts {
		if attempt > 0 {
			delay := wait
			if delay <= 0 {
				delay = backoffDelay(attempt, c.retryBaseDelay())
			}
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
			wait = 0
		}

		req, err := c.newRequest(ctx, method, path, body)
		if err != nil {
			return nil, err
		}
		resp, err := client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			// Client.Timeout and ResponseHeaderTimeout already spent the
			// request's timeout budget; retrying them would multiply the wait.
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				return nil, err
			}
			if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
				return nil, err
			}
			// Network/transport errors are transient; retry until exhausted.
			lastErr = err
			if attempt < attempts-1 {
				continue
			}
			return nil, err
		}
		if resp.StatusCode >= 400 {
			respErr := c.responseError(ctx, req, resp, path)
			if attempt < attempts-1 && isRetryableStatus(resp.StatusCode) {
				if apiErr, ok := errors.AsType[*APIError](respErr); ok && apiErr.RetryAfter > 0 {
					wait = apiErr.RetryAfter
				}
				lastErr = respErr
				continue
			}
			return nil, respErr
		}
		return resp, nil
	}
	return nil, lastErr
}

// isRetryableStatus reports whether a status warrants a retry for an idempotent
// request: rate limiting and transient gateway/service failures.
func isRetryableStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// backoffDelay returns the wait before the given 1-based retry attempt:
// exponential growth capped at maxRetryDelay, with equal jitter (half fixed,
// half random) to avoid synchronized retries.
func backoffDelay(attempt int, base time.Duration) time.Duration {
	d := base << (attempt - 1)
	if d <= 0 || d > maxRetryDelay { // growth or overflow past the cap
		d = maxRetryDelay
	}
	half := d / 2
	return half + time.Duration(rand.Int64N(int64(half)+1))
}

// retryAfterDelay parses a Retry-After header (delta-seconds or HTTP-date).
func retryAfterDelay(h http.Header) (time.Duration, bool) {
	v := h.Get("Retry-After")
	if v == "" {
		return 0, false
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs < 0 {
			secs = 0
		}
		return time.Duration(secs) * time.Second, true
	}
	if t, err := http.ParseTime(v); err == nil {
		return max(0, time.Until(t)), true
	}
	return 0, false
}

// Send posts a user message to the endpoint of the conversation that
// opts.ConversationID names, and invokes fn for every streamed
// AssistantResponse line until the stream ends. Empty server keepalive lines
// are not surfaced to fn. It returns the conversation id observed in the
// stream, or opts.ConversationID.
//
// Send is never retried on failure: the API has no idempotency key, so
// resending a turn would record the user message and run the agent twice.
// MaxRetries applies only to the idempotent non-streaming calls.
func (c *Client) Send(ctx context.Context, message any, opts SendOptions, fn func(AssistantResponse) error) (string, error) {
	// The path and the body must name the same conversation, or the service
	// rejects the turn, so the id has to fit in the path unchanged.
	id := opts.ConversationID
	if id == "" || url.PathEscape(id) != id {
		return id, fmt.Errorf("send turn: invalid conversation id %q", id)
	}
	profile := opts.Profile
	if profile == "" {
		profile = DefaultProfile
	}
	attrs := RequestAttributes{
		Message:                   message,
		ConversationID:            opts.ConversationID,
		Model:                     opts.Model,
		InferenceMode:             opts.InferenceMode,
		Referrer:                  opts.Referrer,
		ClientTools:               opts.ClientTools,
		SkillOverrides:            opts.SkillOverrides,
		Context:                   opts.Context,
		Profile:                   profile,
		CustomUserContext:         opts.CustomUserContext,
		EnableDebugMode:           opts.EnableDebugMode,
		DebugTag:                  opts.DebugTag,
		MessageHistory:            opts.MessageHistory,
		ExperimentalToolOverrides: opts.ExperimentalToolOverrides,
	}
	reqBody := Request{Data: RequestData{
		Type:       "assistant-request",
		ID:         "assistant-request",
		Attributes: attrs,
	}}

	// Sending to the conversation's own endpoint lets later requests for the
	// same conversation, like stopping or following its turn, reach it.
	return c.stream(ctx, http.MethodPost, "/api/v2/assistant/conversation/"+id, reqBody, id, fn)
}

// SubscribeOptions selects what a /subscribe stream carries.
type SubscribeOptions struct {
	// TaskID restricts the stream to one background task's messages; the
	// server then closes it once the task has ended.
	TaskID string
	// CloseAfterReplay asks the server to close the stream right after the
	// replay marker, so the caller gets one snapshot and no live messages.
	CloseAfterReplay bool
}

// Subscribe observes a conversation through GET .../subscribe: the server
// replays the persisted messages, sends one ContentReplayComplete marker, then
// live messages until it closes the stream (after 120s without one, at the
// end of the task with TaskID, or right after the marker with
// CloseAfterReplay). Each attachment replays everything again: a
// replay is a complete snapshot, never a continuation of a previous stream.
// fn sees every message, the marker included; returning an error stops the
// stream with that error.
func (c *Client) Subscribe(ctx context.Context, conversationID string, opts SubscribeOptions, fn func(Message) error) error {
	path := "/api/v2/assistant/conversation/" + url.PathEscape(conversationID) + "/subscribe"
	query := url.Values{}
	if opts.TaskID != "" {
		query.Set("subtask_id", opts.TaskID)
	}
	if opts.CloseAfterReplay {
		query.Set("close_after_replay", "true")
	}
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	_, err := c.stream(ctx, http.MethodGet, path, nil, conversationID, func(ar AssistantResponse) error {
		// A title update has no message to observe.
		if ar.Data.Attributes.ConversationTitle != "" {
			return nil
		}
		return fn(ar.Data.Attributes.StructuredMessage)
	})
	return err
}

// openStream applies the response policy before exposing a streaming body.
// The caller owns the body on success; rejected responses are closed here.
func (c *Client) openStream(req *http.Request) (*http.Response, error) {
	streamClient := c.streamClient()
	if c.RequiredStreamHeaderName != "" {
		// An acknowledgment from a redirected origin cannot attest to the
		// original server's behavior. Keep the original client unchanged.
		guardedClient := *streamClient
		guardedClient.CheckRedirect = func(*http.Request, []*http.Request) error {
			return fmt.Errorf("%w: redirect is not allowed for a stream requiring a response header", ErrStreamRejected)
		}
		streamClient = &guardedClient
	}
	resp, err := streamClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, c.responseError(req.Context(), req, resp, req.URL.EscapedPath())
	}
	if c.RequiredStreamHeaderName != "" && resp.Header.Get(c.RequiredStreamHeaderName) != c.RequiredStreamHeaderValue {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("%w: missing required header %q", ErrStreamRejected, c.RequiredStreamHeaderName)
	}
	return resp, nil
}

func (c *Client) responseError(
	ctx context.Context,
	req *http.Request,
	resp *http.Response,
	path string,
) error {
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	_ = resp.Body.Close()
	apiErr := httpError(snippet, resp.StatusCode, req.Method, path)
	if d, ok := retryAfterDelay(resp.Header); ok {
		apiErr.RetryAfter = d
	}
	var rejectErr error
	if resp.StatusCode == http.StatusUnauthorized {
		rejectErr = c.rejectAccessToken(ctx, req)
	}
	return errors.Join(apiErr, rejectErr)
}

// stream issues a streaming request and hands every non-keepalive line to fn.
// It returns the last conversation id the stream reported, or conversationID.
func (c *Client) stream(ctx context.Context, method, path string, body any, conversationID string, fn func(AssistantResponse) error) (string, error) {
	// Bound the gap between lines (not the total duration) by cancelling a
	// derived context when no data arrives for streamIdleTimeout (see
	// defaultStreamIdleTimeout for why the default outlasts the server's own).
	streamCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var idledOut atomic.Bool
	idle := c.streamIdleTimeout()

	req, err := c.newRequest(streamCtx, method, path, body)
	if err != nil {
		return conversationID, err
	}
	resp, err := c.openStream(req)
	if err != nil {
		return conversationID, err
	}
	defer func() { _ = resp.Body.Close() }()

	// Start the idle budget after authentication and response headers. A lock
	// wait or token refresh has its own timeout and must not consume the stream's
	// first-byte allowance.
	timer := time.AfterFunc(idle, func() {
		idledOut.Store(true)
		cancel()
	})
	defer timer.Stop()

	// The stream is newline-delimited JSON (records separated by "\n\n"). A
	// bounded Scanner caps per-line memory: the HTTP client won't limit the
	// body, so an endless line without a newline could otherwise grow
	// unbounded. The cap is generous and configurable via MaxLineBytes.
	maxLine := c.maxLineBytes()
	initial := min(64*1024, maxLine)
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, initial), maxLine)
	var unterminated bool
	scanner.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		advance, line, err := bufio.ScanLines(data, atEOF)
		unterminated = atEOF && advance > 0 && data[advance-1] != '\n'
		return advance, line, err
	})
	for scanner.Scan() {
		trimmed := bytes.TrimSpace(scanner.Bytes())
		timer.Reset(idle)
		if len(trimmed) == 0 {
			continue
		}
		var ar AssistantResponse
		if err := json.Unmarshal(trimmed, &ar); err != nil {
			// ScanLines can emit a partial last line after a read error.
			// Report the broken stream rather than treating it as a bad record.
			if unterminated && scanner.Err() != nil {
				break
			}
			return conversationID, fmt.Errorf("decode stream line: %w: %s", err, rawSnippet(trimmed))
		}
		// In-band errors arrive on a 200 as a JSON:API error document
		// ({"errors":[...]}) with no data; a normal line has no "errors".
		if len(ar.Errors) > 0 {
			return conversationID, newAPIError(ar.Errors, 0, method, path)
		}
		if id := ar.Data.Attributes.ConversationID; id != "" {
			conversationID = id
		}
		// The server emits empty keepalive lines (~every 30s) to hold the
		// connection open while the agent works. They reset the idle timer
		// above and can carry the conversation id, but have no message, so
		// don't surface them to the caller.
		if fn != nil && !isKeepalive(ar) {
			if err := fn(ar); err != nil {
				return conversationID, err
			}
		}
	}
	if err := scanner.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return conversationID, fmt.Errorf("stream line exceeds max size (%d bytes): %w", maxLine, err)
		}
		// The response had started, so the server took the request: say so,
		// letting the caller follow its work rather than repeat it.
		if idledOut.Load() {
			return conversationID, fmt.Errorf("%w: %w: no data received for %s", ErrStreamBroken, ErrStreamIdleTimeout, idle)
		}
		if e := ctx.Err(); e != nil {
			return conversationID, e
		}
		return conversationID, fmt.Errorf("%w: read stream: %w", ErrStreamBroken, err)
	}
	return conversationID, nil
}

// isKeepalive reports whether ar is a server keepalive: no message, no debug
// prompt, and no title. The server emits these while a turn is in flight to
// hold the connection open (structured_message is null). A real message always
// carries a message_id, a debug line a prompt, and a title update a title, so
// each is distinguishable without re-parsing the raw line.
func isKeepalive(ar AssistantResponse) bool {
	return ar.Data.Attributes.StructuredMessage.MessageID == "" &&
		ar.Data.Attributes.Prompt == "" &&
		ar.Data.Attributes.ConversationTitle == ""
}

// ConversationHistory fetches the full message history for a conversation.
func (c *Client) ConversationHistory(ctx context.Context, in ConversationHistoryInput) (*ConversationHistoryResponse, error) {
	resp, err := c.do(ctx, http.MethodGet, "/api/v2/assistant/conversation-history/"+in.ConversationID, nil)
	if err != nil {
		return nil, withInput(err, in)
	}
	defer func() { _ = resp.Body.Close() }()
	var out ConversationHistoryResponse
	if err := decodeJSONBody(&out, resp.Body, maxHistoryBodyBytes); err != nil {
		return nil, fmt.Errorf("decode history: %w", err)
	}
	return &out, nil
}

// CurrentOrganizationID returns the numeric ID of the authenticated organization.
// The v2 current-user document exposes only UUIDs and public IDs.
func (c *Client) CurrentOrganizationID(ctx context.Context) (int64, error) {
	resp, err := c.do(ctx, http.MethodGet, "/api/v1/legacy_current_user", nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	var document struct {
		Org struct {
			ID int64 `json:"id"`
		} `json:"org"`
	}
	if err := decodeJSONBody(&document, resp.Body, maxResponseBodyBytes); err != nil {
		return 0, fmt.Errorf("decode current organization: %w", err)
	}
	return document.Org.ID, nil
}

// CurrentUser fetches the authenticated Datadog user and their active
// organization from the JSON:API current-user document.
func (c *Client) CurrentUser(ctx context.Context) (CurrentUser, error) {
	resp, err := c.do(ctx, http.MethodGet, "/api/v2/current_user", nil)
	if err != nil {
		return CurrentUser{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	var document struct {
		Data struct {
			ID         string `json:"id"`
			Attributes struct {
				Name   string `json:"name"`
				Handle string `json:"handle"`
				Email  string `json:"email"`
			} `json:"attributes"`
			Relationships struct {
				Organization struct {
					Data struct {
						Type string `json:"type"`
						ID   string `json:"id"`
					} `json:"data"`
				} `json:"org"`
			} `json:"relationships"`
		} `json:"data"`
		Included []struct {
			Type       string `json:"type"`
			ID         string `json:"id"`
			Attributes struct {
				Name     string `json:"name"`
				PublicID string `json:"public_id"`
			} `json:"attributes"`
		} `json:"included"`
	}
	if err := decodeJSONBody(&document, resp.Body, maxResponseBodyBytes); err != nil {
		return CurrentUser{}, fmt.Errorf("decode current user: %w", err)
	}

	organizationRef := document.Data.Relationships.Organization.Data
	out := CurrentUser{
		ID:             document.Data.ID,
		Name:           document.Data.Attributes.Name,
		Handle:         document.Data.Attributes.Handle,
		Email:          document.Data.Attributes.Email,
		OrganizationID: organizationRef.ID,
	}
	for _, resource := range document.Included {
		if resource.Type != "orgs" || resource.ID != organizationRef.ID {
			continue
		}
		out.Organization = resource.Attributes.Name
		if resource.Attributes.PublicID != "" {
			out.OrganizationID = resource.Attributes.PublicID
		}
		break
	}
	return out, nil
}

// UserConversations lists the current user's conversations, newest first.
func (c *Client) UserConversations(ctx context.Context, in UserConversationsInput) (*UserConversationsResponse, error) {
	path := "/api/v2/assistant/user-conversations"
	if in.PageSize > 0 {
		path += "?" + url.Values{"page_size": {strconv.Itoa(in.PageSize)}}.Encode()
	}
	resp, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	var out UserConversationsResponse
	if err := decodeJSONBody(&out, resp.Body, maxResponseBodyBytes); err != nil {
		return nil, fmt.Errorf("decode conversations: %w", err)
	}
	return &out, nil
}

// ListSkills fetches the skills available to the caller's org from
// GET /api/v2/assistant/skills. Enable one for a turn via
// SendOptions.SkillOverrides.
func (c *Client) ListSkills(ctx context.Context) ([]Skill, error) {
	resp, err := c.do(ctx, http.MethodGet, "/api/v2/assistant/skills", nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	var out SkillsListResponse
	if err := decodeJSONBody(&out, resp.Body, maxResponseBodyBytes); err != nil {
		return nil, fmt.Errorf("decode skills: %w", err)
	}
	return out.Data.Attributes.Skills, nil
}

// ExperimentalToolFlags reports which feature flags are active for the org.
func (c *Client) ExperimentalToolFlags(ctx context.Context) (map[string]bool, error) {
	resp, err := c.do(ctx, http.MethodGet, "/api/v2/assistant/experimental-tool-flags", nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	var out ExperimentalToolFlagsResponse
	if err := decodeJSONBody(&out, resp.Body, maxResponseBodyBytes); err != nil {
		return nil, fmt.Errorf("decode flags: %w", err)
	}
	return out.Data.Attributes.Flags, nil
}

// DeleteConversation deletes a conversation by id.
func (c *Client) DeleteConversation(ctx context.Context, in DeleteConversationInput) error {
	resp, err := c.do(ctx, http.MethodDelete, "/api/v2/assistant/conversation/"+in.ConversationID, nil)
	if err != nil {
		return withInput(err, in)
	}
	_ = resp.Body.Close()
	return nil
}

// RenameConversation sets a conversation's title (1-200 chars) via
// PUT /api/v2/assistant/user-conversations/{id}/title. The server returns no
// body on success.
func (c *Client) RenameConversation(ctx context.Context, in RenameConversationInput) error {
	reqBody := updateConversationRequest{Data: updateConversationData{
		Type:       "update-conversation-request",
		Attributes: updateConversationAttributes{Title: in.Title},
	}}
	resp, err := c.do(ctx, http.MethodPut, "/api/v2/assistant/user-conversations/"+in.ConversationID+"/title", reqBody)
	if err != nil {
		return withInput(err, in)
	}
	_ = resp.Body.Close()
	return nil
}

// ShareConversation toggles sharing for a conversation via
// PUT /api/v2/assistant/conversation/{id}/is_shared. When in.Shared is true,
// in.TTLDays optionally sets the expiry window (1-1095 days); pass nil for the
// server default. When in.Shared is false, in.TTLDays is ignored. It returns
// the updated conversation summary.
func (c *Client) ShareConversation(ctx context.Context, in ShareConversationInput) (*ConversationSummary, error) {
	reqBody := updateSharingRequest{IsShared: in.Shared}
	if in.Shared {
		reqBody.TTLDays = in.TTLDays
	}
	resp, err := c.do(ctx, http.MethodPut, "/api/v2/assistant/conversation/"+in.ConversationID+"/is_shared", reqBody)
	if err != nil {
		return nil, withInput(err, in)
	}
	defer func() { _ = resp.Body.Close() }()
	var out struct {
		Data struct {
			Attributes ConversationSummary `json:"attributes"`
		} `json:"data"`
	}
	if err := decodeJSONBody(&out, resp.Body, maxResponseBodyBytes); err != nil {
		return nil, fmt.Errorf("decode sharing response: %w", err)
	}
	return &out.Data.Attributes, nil
}

// Stop is a POST, but stopping is idempotent, so it retries transient failures.
func (c *Client) Stop(ctx context.Context, conversationID string) error {
	resp, err := c.doWithClient(ctx, c.httpClient(), http.MethodPost, "/api/v2/assistant/conversation/"+url.PathEscape(conversationID)+"/stop", nil, true)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// ForkConversation creates a private copy without retrying the non-idempotent
// POST. It copies the conversation up to and including the answer messageID,
// which history must mark forkable, or all of it when messageID is empty.
func (c *Client) ForkConversation(ctx context.Context, conversationID, messageID string) (*ConversationSummary, error) {
	// Share the connection pool while allowing the server's 45-second fork RPC to finish.
	client := *c.httpClient()
	client.Timeout = 60 * time.Second
	var body any
	if messageID != "" {
		body = forkConversationRequest{Data: forkConversationData{
			Type:       "fork-conversation-request",
			Attributes: forkConversationAttributes{MessageID: messageID},
		}}
	}
	resp, err := c.doWithClient(ctx, &client, http.MethodPost, "/api/v2/assistant/conversation/"+conversationID+"/fork", body, false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusCreated {
		return nil, fmt.Errorf("unexpected fork status: %d", resp.StatusCode)
	}
	var out struct {
		Data struct {
			ID         string              `json:"id"`
			Type       string              `json:"type"`
			Attributes ConversationSummary `json:"attributes"`
		} `json:"data"`
	}
	if err := decodeJSONBody(&out, resp.Body, maxResponseBodyBytes); err != nil {
		return nil, fmt.Errorf("decode fork: %w", err)
	}
	if out.Data.Type != "conversation" || out.Data.ID == "" || out.Data.ID != out.Data.Attributes.ConversationID {
		return nil, fmt.Errorf("malformed fork response")
	}
	out.Data.Attributes.ID = out.Data.ID
	return &out.Data.Attributes, nil
}
