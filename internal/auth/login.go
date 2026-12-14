package auth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/datadog-labs/bits-cli/internal/browser"
	"github.com/datadog-labs/bits-cli/internal/textsafe"
	"golang.org/x/oauth2"
)

// html/template escapes interpolated fields, so the callback page stays
// XSS-safe as the markup grows.
//
//go:embed login_callback.html
var loginCallbackHTML string

var loginCallbackPage = template.Must(template.New("login-callback").Parse(loginCallbackHTML))

// The success page interpolates nothing, so it is served as static bytes
// rather than through html/template. Keeping it free of user-controlled
// values is what makes that safe; add no interpolation here.
//
//go:embed login_callback_success.html
var loginCallbackSuccessHTML string

const (
	loginTimeout          = 5 * time.Minute
	sessionLockTimeout    = 45 * time.Second
	sessionPersistTimeout = 5 * time.Second
)

// ErrLoginTimedOut means the authorization callback did not arrive before the
// sign-in window expired. A new attempt creates a fresh authorization URL.
var ErrLoginTimedOut = errors.New("sign-in timed out; please retry")

// LoginOptions contains the testable dependencies for an interactive login.
type LoginOptions struct {
	Site          string
	ClientID      string
	Store         CredentialStore
	HTTPClient    *http.Client
	OpenURL       func(string) error
	OnBrowserOpen func(url string, err error)
	Out           io.Writer
	// CallbackURLs supplies pasted URLs from the caller's terminal interface.
	CallbackURLs    <-chan string
	OnCallbackError func(error)
}

// printf writes a best-effort status message to the configured output. Output
// is advisory, so write failures are intentionally ignored.
func (o LoginOptions) printf(format string, args ...any) {
	_, _ = fmt.Fprintf(o.Out, format, args...)
}

// Login runs Authorization Code + PKCE through the registered loopback
// callback and stores the resulting tokens in the OS credential manager.
func Login(ctx context.Context, opts LoginOptions) (Session, error) {
	cfg, err := ConfigForSite(opts.Site, opts.ClientID)
	if err != nil {
		return Session{}, err
	}
	return login(ctx, cfg, opts)
}

func login(ctx context.Context, cfg SiteConfig, opts LoginOptions) (Session, error) {
	if opts.Store == nil {
		opts.Store = DefaultStore()
	}
	opts.HTTPClient = defaultOAuthClient(opts.HTTPClient, loginHTTPTimeout)
	if opts.Out == nil {
		opts.Out = io.Discard
	}

	verifier := oauth2.GenerateVerifier()
	state := oauth2.GenerateVerifier()
	listener, callback, err := listenForCallback(cfg.RedirectURI, state)
	if err != nil {
		return Session{}, err
	}
	cfg.RedirectURI = listener.redirectURI
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = listener.server.Shutdown(shutdownCtx)
	}()

	authURL := cfg.OAuth2Config().AuthCodeURL(
		state,
		oauth2.S256ChallengeOption(verifier),
	)
	waitCtx, cancel := context.WithTimeout(ctx, loginTimeout)
	defer cancel()
	openURL := opts.OpenURL
	if openURL == nil {
		openURL = func(target string) error { return browser.Open(waitCtx, target) }
	}
	opts.printf("Open this link to sign in to Datadog:\n%s\n", authURL)
	if opts.OnBrowserOpen != nil {
		opts.OnBrowserOpen(authURL, nil)
	}
	openErr := openURL(authURL)
	if openErr != nil && opts.OnBrowserOpen != nil {
		opts.OnBrowserOpen(authURL, openErr)
	}
	if openErr != nil {
		opts.printf("Could not open a browser automatically: %v\n", openErr)
	}
	pastedURLs := opts.CallbackURLs

	var cb callbackResult
waiting:
	for {
		select {
		case <-waitCtx.Done():
			if errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
				return Session{}, ErrLoginTimedOut
			}
			return Session{}, fmt.Errorf("wait for OAuth callback: %w", waitCtx.Err())
		case result := <-callback:
			if result.err != nil {
				return Session{}, result.err
			}
			cb = result
			break waiting
		case raw, ok := <-pastedURLs:
			if !ok {
				// Closed stdin must not prevent a forwarded HTTP callback.
				pastedURLs = nil
				continue
			}
			result, err := parseCallbackURL(raw, cfg.RedirectURI, state)
			if err != nil {
				opts.printf("%v. Copy the full address from your browser’s address bar and try again:\n", err)
				if opts.OnCallbackError != nil {
					opts.OnCallbackError(err)
				}
				continue
			}
			if result.err != nil {
				return Session{}, result.err
			}
			cb = result
			break waiting
		}
	}
	cfg, err = cfg.WithCallbackDomain(cb.domain, cb.site)
	if err != nil {
		return Session{}, err
	}
	opts.printf("Datadog OAuth callback domain: %s\n", cfg.Domain)

	exchangeCtx, exchangeCancel := context.WithTimeout(ctx, 30*time.Second)
	defer exchangeCancel()
	exchangeCtx = context.WithValue(exchangeCtx, oauth2.HTTPClient, opts.HTTPClient)
	token, err := cfg.OAuth2Config().Exchange(exchangeCtx, cb.code, oauth2.VerifierOption(verifier))
	if err != nil {
		return Session{}, sanitizedOAuthError("exchange Datadog OAuth code", err)
	}
	session := sessionFromToken(cfg, token)
	session.LoginID = rand.Text()
	session.OrgUUID = cb.orgUUID
	session.OrgName = cb.orgName
	var previous Session
	var hadPrevious, saveCommitted bool
	lockCtx, lockCancel := context.WithTimeout(ctx, sessionLockTimeout)
	defer lockCancel()
	persistErr := withSessionLock(lockCtx, opts.Store, func() error {
		if err := reconcileStoreLocked(opts.Store); err != nil {
			return err
		}
		stored, loadErr := opts.Store.Load()
		if loadErr == nil {
			previous, hadPrevious = stored, true
		} else if errors.Is(loadErr, ErrNoSession) || errors.Is(loadErr, ErrSessionCorrupt) {
			// Continue and replace the missing or corrupt session.
		} else {
			return loadErr
		}
		persistCtx, persistCancel := context.WithTimeout(ctx, sessionPersistTimeout)
		defer persistCancel()
		if err := saveWithRetry(persistCtx, opts.Store, session); err != nil {
			storedAfter, verifyErr := opts.Store.Load()
			if verifyErr == nil && sameSession(storedAfter, session) {
				saveCommitted = true
				return nil
			}
			if verifyErr != nil && !errors.Is(verifyErr, ErrNoSession) {
				return fmt.Errorf("%w: %w", ErrSessionMutationUnknown, errors.Join(err, verifyErr))
			}
			return err
		}
		saveCommitted = true
		return nil
	})
	if persistErr != nil && saveCommitted && errors.Is(persistErr, ErrSessionUnlock) {
		opts.printf("Login saved, but releasing the session lock failed; restart Bits before continuing: %v\n", persistErr)
		persistErr = nil
	}
	if persistErr != nil && errors.Is(persistErr, ErrSessionMutationUnknown) {
		return Session{}, fmt.Errorf("persist new OAuth session: %w; not revoking because the durable outcome could not be verified", persistErr)
	}
	if persistErr != nil {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		revokeErr := Revoke(cleanupCtx, session, opts.HTTPClient)
		cleanupCancel()
		if revokeErr != nil {
			cleanupErr := fmt.Errorf("cleanup revocation failed: %w", revokeErr)
			return Session{}, fmt.Errorf("persist new OAuth session: %w", errors.Join(persistErr, cleanupErr))
		}
		return Session{}, fmt.Errorf("persist new OAuth session: %w; the unpersisted grant was revoked", persistErr)
	}

	// Replacement login is commit-then-cleanup: the new grant is durable before
	// the old one is revoked, so a revocation outage cannot destroy the login.
	if hadPrevious && sessionRevocationCredential(previous) != sessionRevocationCredential(session) {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		revokeErr := Revoke(cleanupCtx, previous, opts.HTTPClient)
		cleanupCancel()
		if revokeErr != nil {
			opts.printf("New login saved; previous token revocation failed: %v\n", revokeErr)
		}
	}
	return session, nil
}

type callbackResult struct {
	code    string
	domain  string
	site    string
	orgUUID string
	orgName string
	err     error
}

func parseCallbackURL(raw, redirectURI, wantState string) (callbackResult, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.User != nil || u.Fragment != "" || u.Scheme+"://"+u.Host+u.EscapedPath() != redirectURI {
		return callbackResult{}, errors.New("paste the full browser address after signing in")
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return callbackResult{}, errors.New("the pasted address is incomplete or invalid")
	}
	return validateCallbackQuery(query, wantState)
}

var (
	errCallbackState = errors.New("this address does not match the current sign-in attempt")
	errCallbackCode  = errors.New("the address is missing sign-in details")
)

func validateCallbackQuery(query url.Values, wantState string) (callbackResult, error) {
	if subtle.ConstantTimeCompare([]byte(query.Get("state")), []byte(wantState)) != 1 {
		return callbackResult{}, errCallbackState
	}
	if oauthErr := query.Get("error"); oauthErr != "" {
		code := safeOAuthErrorCode(oauthErr)
		if code == "" {
			code = "authorization_error"
		}
		return callbackResult{err: fmt.Errorf("datadog OAuth authorization failed: %s", code)}, nil
	}
	if query.Get("code") == "" {
		return callbackResult{}, errCallbackCode
	}
	return callbackResult{
		code:    query.Get("code"),
		domain:  strings.TrimSpace(query.Get("domain")),
		site:    query.Get("site"),
		orgUUID: normalizeOrgUUID(query.Get("dd_oid")),
		orgName: sanitizeOrgName(query.Get("dd_org_name")),
	}, nil
}

func normalizeOrgUUID(raw string) string {
	id := strings.ToLower(strings.TrimSpace(raw))
	if !ValidOrgUUID(id) {
		return ""
	}
	return id
}

func sanitizeOrgName(raw string) string {
	name := strings.TrimSpace(raw)
	if name == "" || len(name) > 128 || !utf8.ValidString(name) {
		return ""
	}
	for _, r := range name {
		if unicode.IsControl(r) || textsafe.IsBidiControl(r) {
			return ""
		}
	}
	return name
}

type callbackListener struct {
	server      *http.Server
	redirectURI string
}

func listenForCallback(redirectURI, wantState string) (*callbackListener, <-chan callbackResult, error) {
	u, err := url.Parse(redirectURI)
	if err != nil {
		return nil, nil, fmt.Errorf("parse OAuth redirect URI: %w", err)
	}
	if u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path == "" || !strings.HasPrefix(u.Path, "/") {
		return nil, nil, fmt.Errorf("OAuth redirect must use an IPv4 loopback literal, explicit port, and absolute path")
	}
	ln, err := net.Listen("tcp4", net.JoinHostPort(u.Hostname(), u.Port()))
	if err != nil {
		return nil, nil, fmt.Errorf("listen for OAuth callback on %s: %w", u.Host, err)
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || !tcpAddr.IP.IsLoopback() || tcpAddr.Port < 1 {
		_ = ln.Close()
		return nil, nil, fmt.Errorf("OAuth callback listener did not bind an IPv4 loopback port")
	}
	u.Host = net.JoinHostPort("127.0.0.1", strconv.Itoa(tcpAddr.Port))
	actualRedirectURI := u.String()

	results := make(chan callbackResult, 1)
	mux := http.NewServeMux()
	mux.HandleFunc(u.Path, func(w http.ResponseWriter, r *http.Request) {
		if !validCallbackHost(r.Host, tcpAddr.Port) {
			writeLoginError(w, http.StatusBadRequest, "The login callback was sent to an unexpected host. Return to the terminal and try again.")
			return
		}
		result, err := validateCallbackQuery(r.URL.Query(), wantState)
		if errors.Is(err, errCallbackState) {
			// Unsolicited probes must not cancel the real login.
			writeLoginError(w, http.StatusBadRequest, "OAuth state did not match. Return to the terminal and try again.")
			return
		}
		switch {
		case err != nil:
			writeLoginError(w, http.StatusBadRequest, "Missing OAuth authorization code.")
			result.err = err
		case result.err != nil:
			writeLoginError(w, http.StatusBadRequest, "Datadog login was not completed. Return to the terminal.")
		default:
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_ = renderLoginComplete(w)
		}
		select {
		case results <- result:
		default:
		}
	})
	server := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       10 * time.Second,
	}
	go func() {
		if err := server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			select {
			case results <- callbackResult{err: fmt.Errorf("serve OAuth callback: %w", err)}:
			default:
			}
		}
	}()
	return &callbackListener{server: server, redirectURI: actualRedirectURI}, results, nil
}

// validCallbackHost reports whether host is 127.0.0.1 or localhost on the
// listener's exact port. The listener binds tcp4, so the IPv6 loopback
// literal cannot reach it and is rejected like any other host form.
func validCallbackHost(host string, port int) bool {
	hostname, portText, err := net.SplitHostPort(host)
	if err != nil || portText != strconv.Itoa(port) {
		return false
	}
	switch hostname {
	case "127.0.0.1", "localhost":
		return true
	}
	return false
}

type revocationCredential struct {
	token string
	hint  string
}

func sessionRevocationCredential(session Session) revocationCredential {
	if session.RefreshToken != "" {
		return revocationCredential{token: session.RefreshToken, hint: "refresh_token"}
	}
	return revocationCredential{token: session.AccessToken, hint: "access_token"}
}

// Revoke invalidates the refresh token when available, otherwise the access
// token. Callers should delete the local session even if this best-effort call
// fails.
func Revoke(ctx context.Context, session Session, httpClient *http.Client) error {
	cfg, err := ConfigForSite(session.Site, session.ClientID)
	if err != nil {
		return err
	}
	httpClient = defaultOAuthClient(httpClient, revokeHTTPTimeout)
	if session.RefreshToken != "" && !session.token().Valid() {
		refreshCtx := context.WithValue(ctx, oauth2.HTTPClient, httpClient)
		refreshed, refreshErr := cfg.OAuth2Config().TokenSource(refreshCtx, session.token()).Token()
		if refreshErr != nil {
			// invalid_grant means the grant is already gone server-side
			if isInvalidGrant(refreshErr) {
				return nil
			}
			return sanitizedOAuthError("refresh Datadog OAuth token for revocation", refreshErr)
		}
		session = sessionFromToken(cfg, refreshed)
	}
	target := sessionRevocationCredential(session)
	form := url.Values{
		"client_id":       {cfg.ClientID},
		"token":           {target.token},
		"token_type_hint": {target.hint},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.RevokeURL, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Authorization", "Bearer "+session.AccessToken)
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("revoke Datadog OAuth token: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		var oauthErr struct {
			Code string `json:"error"`
		}
		if json.Unmarshal(body, &oauthErr) == nil {
			if code := safeOAuthErrorCode(oauthErr.Code); code != "" {
				return fmt.Errorf("revoke Datadog OAuth token: HTTP %d (%s)", resp.StatusCode, code)
			}
		}
		return fmt.Errorf("revoke Datadog OAuth token: HTTP %d", resp.StatusCode)
	}
	return nil
}

// Logout atomically removes the current local session before best-effort
// remote revocation. A refreshing process that was waiting on the same lock
// will observe deletion and cannot resurrect the session.
func Logout(ctx context.Context, store CredentialStore, httpClient *http.Client) (bool, error, error) {
	if store == nil {
		store = DefaultStore()
	}
	var sessions []Session
	var hadSession, localDeleted bool
	err := withSessionLock(ctx, store, func() error {
		stored, loadErr := loadSessionsForDeleteLocked(store)
		if errors.Is(loadErr, ErrNoSession) {
			return nil
		}
		if errors.Is(loadErr, ErrSessionCorrupt) {
			hadSession = true
			sessions = stored
			if err := deleteWithRetry(ctx, store); err != nil {
				return err
			}
			localDeleted = true
			return nil
		}
		if loadErr != nil {
			return loadErr
		}
		sessions, hadSession = stored, true
		if err := deleteWithRetry(ctx, store); err != nil {
			return err
		}
		localDeleted = true
		return nil
	})
	if err != nil && (!localDeleted || !errors.Is(err, ErrSessionUnlock)) {
		return hadSession, nil, err
	}
	if !hadSession {
		return false, nil, nil
	}
	var revokeErrs []error
	for _, session := range sessions {
		if session.AccessToken == "" {
			// A corrupt credential was removed but cannot be safely revoked because
			// its token/client/routing fields were not trusted.
			continue
		}
		if err := Revoke(ctx, session, httpClient); err != nil {
			revokeErrs = append(revokeErrs, err)
		}
	}
	return true, errors.Join(revokeErrs...), nil
}

func sanitizedOAuthError(operation string, err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%s: %w", operation, err)
	}
	var retrieveErr *oauth2.RetrieveError
	if !errors.As(err, &retrieveErr) {
		return fmt.Errorf("%s: %w", operation, err)
	}
	status := 0
	if retrieveErr.Response != nil {
		status = retrieveErr.Response.StatusCode
	}
	if code := safeOAuthErrorCode(retrieveErr.ErrorCode); code != "" {
		return fmt.Errorf("%s: HTTP %d (%s)", operation, status, code)
	}
	return fmt.Errorf("%s: HTTP %d", operation, status)
}

func safeOAuthErrorCode(code string) string {
	code = strings.TrimSpace(code)
	if code == "" || len(code) > 64 {
		return ""
	}
	for _, r := range code {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' && r != '-' && r != '.' {
			return ""
		}
	}
	return code
}

type callbackPage struct {
	Title   string
	Heading string
	Message string
	Host    string
	Error   bool
}

func renderLoginComplete(w io.Writer) error {
	_, err := io.WriteString(w, loginCallbackSuccessHTML)
	return err
}

// writeLoginError renders an HTML error page with the given status code.
func writeLoginError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = loginCallbackPage.Execute(w, callbackPage{
		Title:   "Bits CLI login failed",
		Heading: "Login failed",
		Message: message,
		Error:   true,
	})
}
