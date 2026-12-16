package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type memoryStore struct {
	txMu sync.Mutex
	mu   sync.Mutex

	session         Session
	present         bool
	saves           int
	deletes         int
	saveFailures    int
	saveCommitErr   error
	deleteCommitErr error
	loadErr         error
	saveErr         error
	deleteErr       error
	afterLockErr    error
}

func newMemoryStore(session Session) *memoryStore {
	return &memoryStore{session: session, present: true}
}

func (s *memoryStore) Load() (Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loadErr != nil {
		return Session{}, s.loadErr
	}
	if !s.present {
		return Session{}, ErrNoSession
	}
	return s.session, nil
}

func (s *memoryStore) Save(session Session) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.saveFailures != 0 {
		if s.saveFailures > 0 {
			s.saveFailures--
		}
		return s.saveErr
	}
	s.session = session
	s.present = true
	s.saves++
	if s.saveCommitErr != nil {
		err := s.saveCommitErr
		s.saveCommitErr = nil
		return err
	}
	return nil
}

func (s *memoryStore) Delete() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deleteErr != nil {
		return s.deleteErr
	}
	s.session = Session{}
	s.present = false
	s.deletes++
	if s.deleteCommitErr != nil {
		err := s.deleteCommitErr
		s.deleteCommitErr = nil
		return err
	}
	return nil
}

func (s *memoryStore) WithSessionLock(ctx context.Context, fn func() error) error {
	s.txMu.Lock()
	defer s.txMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	return errors.Join(fn(), s.afterLockErr)
}

func expiredSession() Session {
	return Session{
		LoginID:      "login-1",
		Site:         "https://api.datadoghq.com",
		ClientID:     "client",
		AccessToken:  "old-access",
		RefreshToken: "old-refresh",
		TokenType:    "Bearer",
		Expiry:       time.Now().Add(-time.Minute),
	}
}

func refreshHandler(t *testing.T, requests *atomic.Int32) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if err := r.ParseForm(); err != nil {
			t.Errorf("ParseForm: %v", err)
		}
		if r.Form.Get("grant_type") != "refresh_token" || r.Form.Get("refresh_token") != "old-refresh" || r.Form.Get("client_id") != "client" {
			t.Errorf("refresh form = %v", r.Form)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"access_token":"new-access","refresh_token":"new-refresh","token_type":"Bearer","expires_in":3600}`)
	})
}

func refreshServer(t *testing.T, requests *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(refreshHandler(t, requests))
}

func inMemoryClient(h http.Handler) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Result(), nil
	})}
}

func testSource(t *testing.T, session Session, store CredentialStore, tokenURL string, client *http.Client) *Source {
	t.Helper()
	return &Source{
		gate:    make(chan struct{}, 1),
		loginID: session.LoginID,
		config: SiteConfig{
			Site:        "https://api.datadoghq.com",
			ClientID:    "client",
			TokenURL:    tokenURL,
			RedirectURI: DefaultRedirectURI,
		},
		store:      store,
		httpClient: client,
		session:    session,
	}
}

func TestSourceKeepsRefreshTokenWhenResponseOmitsReplacement(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if err := r.ParseForm(); err != nil {
			t.Errorf("ParseForm: %v", err)
		}
		if r.Form.Get("refresh_token") != "old-refresh" {
			t.Errorf("refresh_token = %q", r.Form.Get("refresh_token"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"access_token":"new-access","token_type":"Bearer","expires_in":3600}`)
	}))
	defer server.Close()

	initial := expiredSession()
	initial.WebOrigin = "https://demo.datadoghq.com"
	initial.OrgUUID = "11111111-2222-3333-4444-555555555555"
	initial.OrgName = "Demo Org"
	store := newMemoryStore(initial)
	source, err := NewSource(context.Background(), store, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	source.config.TokenURL = server.URL

	token, err := source.AccessToken(context.Background())
	if err != nil || token != "new-access" {
		t.Fatalf("AccessToken = %q, %v", token, err)
	}
	if store.session.LoginID != initial.LoginID {
		t.Fatal("refresh lost login ID")
	}
	if source.WebOrigin() != initial.WebOrigin || store.session.WebOrigin != initial.WebOrigin {
		t.Fatal("refresh lost org origin")
	}
	if store.session.OrgUUID != initial.OrgUUID || store.session.OrgName != initial.OrgName {
		t.Fatalf("refresh lost org metadata: got (%q, %q)", store.session.OrgUUID, store.session.OrgName)
	}
	if requests.Load() != 1 || store.session.RefreshToken != initial.RefreshToken {
		t.Fatalf("requests = %d, stored refresh token = %q", requests.Load(), store.session.RefreshToken)
	}
}

func TestIndependentSourcesRefreshOnceAndAdoptDurableRotation(t *testing.T) {
	noStagingEnv(t)
	// The empty ID is a login saved by a version that predates login IDs.
	for _, loginID := range []string{"login-1", ""} {
		t.Run(fmt.Sprintf("login ID %q", loginID), func(t *testing.T) {
			var requests atomic.Int32
			server := refreshServer(t, &requests)
			defer server.Close()

			initial := expiredSession()
			initial.LoginID = loginID
			store := newMemoryStore(initial)
			type started struct {
				source *Source
				err    error
			}
			const instances = 3
			start := make(chan struct{})
			results := make(chan started, instances)
			for range instances {
				go func() {
					<-start
					// Each startup races the others' upgrades and refreshes.
					source, err := NewSource(context.Background(), store, server.Client())
					if err == nil {
						source.config.TokenURL = server.URL
						var token string
						if token, err = source.AccessToken(context.Background()); err == nil && token != "new-access" {
							err = fmt.Errorf("token = %q", token)
						}
					}
					results <- started{source, err}
				}()
			}
			close(start)
			var sources []*Source
			for range instances {
				result := <-results
				if result.err != nil {
					t.Fatal(result.err)
				}
				sources = append(sources, result.source)
			}
			if got := requests.Load(); got != 1 {
				t.Fatalf("refresh requests = %d, want 1", got)
			}
			durable := store.session
			wantSaves := 1
			if loginID == "" {
				wantSaves = 2 // One new ID, then one rotation.
			} else if durable.LoginID != loginID {
				t.Fatalf("stored login ID = %q, want %q", durable.LoginID, loginID)
			}
			if store.saves != wantSaves || durable.RefreshToken != "new-refresh" || durable.LoginID == "" {
				t.Fatalf("stored session = %#v, saves = %d", durable, store.saves)
			}
			for _, source := range sources {
				if source.loginID != durable.LoginID {
					t.Fatalf("source login ID = %q, stored %q", source.loginID, durable.LoginID)
				}
			}

			replacement := durable
			replacement.LoginID = "login-2"
			replacement.AccessToken = "replacement-access"
			store.session = replacement
			for _, source := range sources {
				if token, err := source.AccessToken(context.Background()); !errors.Is(err, ErrSessionReplaced) || token != "" {
					t.Fatalf("AccessToken = %q, %v; want session replaced", token, err)
				}
			}
			if requests.Load() != 1 || store.saves != wantSaves || !sameSession(store.session, replacement) {
				t.Fatal("replacement login was refreshed or mutated")
			}
		})
	}
}

// A source exists only once its login ID is durable, so no running instance can
// pin an ID that the next one would not load.
func TestNewSourceRequiresDurableLoginID(t *testing.T) {
	noStagingEnv(t)
	for _, tt := range []struct {
		name          string
		saveFailures  int
		saveCommitErr error
		durable       bool
	}{
		{name: "saved", durable: true},
		{name: "retried", saveFailures: 2, durable: true},
		{name: "lost acknowledgement", saveCommitErr: errors.New("keyring reply lost"), durable: true},
		{name: "not saved", saveFailures: -1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				legacy := expiredSession()
				legacy.LoginID = ""
				store := newMemoryStore(legacy)
				store.saveFailures = tt.saveFailures
				store.saveErr = errors.New("keyring unavailable")
				store.saveCommitErr = tt.saveCommitErr
				source, err := NewSource(context.Background(), store, nil)
				if !tt.durable {
					if !errors.Is(err, ErrSessionNotDurable) || source != nil {
						t.Fatalf("NewSource error = %v, want ErrSessionNotDurable without a source", err)
					}
					if !sameSession(store.session, legacy) {
						t.Fatalf("stored session = %#v, want the legacy login unchanged", store.session)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if source.loginID == "" || store.session.LoginID != source.loginID || store.saves != 1 {
					t.Fatalf("source login ID = %q, stored = %#v, saves = %d", source.loginID, store.session, store.saves)
				}
			})
		})
	}
}

func TestSourceSerializesConcurrentCallsInOneProcess(t *testing.T) {
	var requests atomic.Int32
	server := refreshServer(t, &requests)
	defer server.Close()

	initial := expiredSession()
	store := newMemoryStore(initial)
	source := testSource(t, initial, store, server.URL, server.Client())
	const callers = 12
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			token, err := source.AccessToken(context.Background())
			if err != nil {
				errs <- err
			} else if token != "new-access" {
				errs <- fmt.Errorf("token = %q", token)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if requests.Load() != 1 {
		t.Fatalf("refresh requests = %d, want 1", requests.Load())
	}
}

func TestSourceRetriesRotatedTokenPersistence(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var requests atomic.Int32
		client := inMemoryClient(refreshHandler(t, &requests))

		initial := expiredSession()
		store := newMemoryStore(initial)
		store.saveFailures = 2
		store.saveErr = errors.New("keyring unavailable")
		source := testSource(t, initial, store, "https://auth.test/token", client)

		token, err := source.AccessToken(context.Background())
		if err != nil || token != "new-access" {
			t.Fatalf("AccessToken = %q, %v", token, err)
		}
		if requests.Load() != 1 || source.dirty || store.session.RefreshToken != "new-refresh" {
			t.Fatalf("requests = %d, dirty = %v, stored = %#v", requests.Load(), source.dirty, store.session)
		}
	})
}

func TestSourceKeepsRotatedTokenAndRetriesWithoutSecondRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var requests atomic.Int32
		client := inMemoryClient(refreshHandler(t, &requests))

		initial := expiredSession()
		store := newMemoryStore(initial)
		store.saveFailures = -1
		store.saveErr = errors.New("keyring unavailable")
		source := testSource(t, initial, store, "https://auth.test/token", client)

		if _, err := source.AccessToken(context.Background()); !errors.Is(err, ErrSessionNotDurable) {
			t.Fatalf("first error = %v, want ErrSessionNotDurable", err)
		}
		if !source.dirty || source.session.RefreshToken != "new-refresh" || !sameSession(store.session, initial) {
			t.Fatalf("dirty source = %#v, durable = %#v", source.session, store.session)
		}

		store.mu.Lock()
		store.saveFailures = 0
		store.mu.Unlock()
		token, err := source.AccessToken(context.Background())
		if err != nil || token != "new-access" {
			t.Fatalf("second AccessToken = %q, %v", token, err)
		}
		if requests.Load() != 1 || source.dirty || store.session.RefreshToken != "new-refresh" {
			t.Fatalf("requests = %d, dirty = %v, stored = %#v", requests.Load(), source.dirty, store.session)
		}
	})
}

func TestDirtySourceNeverOverwritesReplacementOrDeletion(t *testing.T) {
	cleanupServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer cleanupServer.Close()
	cleanupClient := cleanupServer.Client()
	cleanupClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		clone := req.Clone(req.Context())
		clone.URL.Scheme = "http"
		clone.URL.Host = strings.TrimPrefix(cleanupServer.URL, "http://")
		return http.DefaultTransport.RoundTrip(clone)
	})

	initial := expiredSession()
	rotated := initial
	rotated.AccessToken = "rotated-access"
	rotated.RefreshToken = "rotated-refresh"
	rotated.Expiry = time.Now().Add(time.Hour)
	replacement := initial
	replacement.AccessToken = "replacement-access"
	replacement.RefreshToken = "replacement-refresh"
	replacement.Expiry = time.Now().Add(time.Hour)

	t.Run("adopts newer rotation", func(t *testing.T) {
		store := newMemoryStore(replacement)
		source := testSource(t, rotated, store, "", cleanupClient)
		source.dirty = true
		source.persistBase = initial
		token, err := source.AccessToken(context.Background())
		if err != nil || token != "replacement-access" {
			t.Fatalf("AccessToken = %q, %v", token, err)
		}
		if store.saves != 0 || !sameSession(store.session, replacement) {
			t.Fatalf("replacement overwritten: %#v", store.session)
		}
	})

	t.Run("does not resurrect deletion", func(t *testing.T) {
		store := &memoryStore{}
		source := testSource(t, rotated, store, "", cleanupClient)
		source.dirty = true
		source.persistBase = initial
		if _, err := source.AccessToken(context.Background()); !errors.Is(err, ErrReauthRequired) {
			t.Fatalf("error = %v, want ErrReauthRequired", err)
		}
		if store.present || store.saves != 0 {
			t.Fatalf("deleted session was resurrected: %#v", store.session)
		}
	})
}

func TestLogoutWaitsForRefreshAndDeletesRotatedSession(t *testing.T) {
	noStagingEnv(t)
	started := make(chan struct{})
	release := make(chan struct{})
	var revokedToken string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			close(started)
			<-release
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"access_token":"new-access","refresh_token":"new-refresh","token_type":"Bearer","expires_in":3600}`)
		case "/oauth2/v1/revoke":
			if err := r.ParseForm(); err != nil {
				t.Errorf("ParseForm: %v", err)
			}
			revokedToken = r.Form.Get("token")
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	}))
	defer server.Close()
	client := server.Client()
	client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		clone := req.Clone(req.Context())
		clone.URL.Scheme = "http"
		clone.URL.Host = strings.TrimPrefix(server.URL, "http://")
		return http.DefaultTransport.RoundTrip(clone)
	})

	initial := expiredSession()
	store := newMemoryStore(initial)
	source := testSource(t, initial, store, server.URL+"/token", client)
	refreshDone := make(chan error, 1)
	go func() {
		_, err := source.AccessToken(context.Background())
		refreshDone <- err
	}()
	<-started

	type logoutResult struct {
		had       bool
		revokeErr error
		err       error
	}
	logoutDone := make(chan logoutResult, 1)
	go func() {
		had, revokeErr, err := Logout(context.Background(), store, client)
		logoutDone <- logoutResult{had: had, revokeErr: revokeErr, err: err}
	}()
	select {
	case result := <-logoutDone:
		t.Fatalf("logout bypassed refresh transaction: %#v", result)
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	if err := <-refreshDone; err != nil {
		t.Fatalf("refresh: %v", err)
	}
	result := <-logoutDone
	if result.err != nil || result.revokeErr != nil || !result.had {
		t.Fatalf("logout result = %#v", result)
	}
	if store.present || revokedToken != "new-refresh" {
		t.Fatalf("store present = %v, revoked = %q", store.present, revokedToken)
	}
}

func TestSourceSurfacesLockReleaseFailureWithoutInvalidatingSession(t *testing.T) {
	session := expiredSession()
	session.Expiry = time.Now().Add(time.Hour)
	store := newMemoryStore(session)
	store.afterLockErr = fmt.Errorf("%w: injected", ErrSessionUnlock)
	source := testSource(t, session, store, "", http.DefaultClient)
	if _, err := source.AccessToken(context.Background()); !errors.Is(err, ErrSessionUnlock) {
		t.Fatalf("error = %v, want ErrSessionUnlock", err)
	}
	if !store.present || !sameSession(store.session, session) {
		t.Fatal("unlock error changed the durable session")
	}
}

func TestSourceGateHonorsCancellationWhileAnotherRefreshRuns(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"access_token":"new-access","refresh_token":"new-refresh","expires_in":3600}`)
	}))
	defer server.Close()
	initial := expiredSession()
	store := newMemoryStore(initial)
	source := testSource(t, initial, store, server.URL, server.Client())
	firstDone := make(chan error, 1)
	go func() {
		_, err := source.AccessToken(context.Background())
		firstDone <- err
	}()
	<-started

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	startedWait := time.Now()
	if _, err := source.AccessToken(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second error = %v, want deadline exceeded", err)
	}
	if elapsed := time.Since(startedWait); elapsed > 200*time.Millisecond {
		t.Fatalf("gate cancellation took %s", elapsed)
	}
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
}

func TestRejectedAccessTokenRefreshesOnNextRequestWithoutReplay(t *testing.T) {
	var requests atomic.Int32
	server := refreshServer(t, &requests)
	defer server.Close()
	initial := expiredSession()
	initial.Expiry = time.Now().Add(time.Hour)
	store := newMemoryStore(initial)
	source := testSource(t, initial, store, server.URL, server.Client())
	if err := source.RejectAccessToken(context.Background(), "old-access"); err != nil {
		t.Fatal(err)
	}
	if !store.session.NeedsRefresh(time.Now()) {
		t.Fatal("rejected access token was not marked stale durably")
	}
	token, err := source.AccessToken(context.Background())
	if err != nil || token != "new-access" {
		t.Fatalf("AccessToken = %q, %v", token, err)
	}
	if requests.Load() != 1 {
		t.Fatalf("refresh requests = %d", requests.Load())
	}
}

func TestRefreshedExpiryUsesWallClock(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"server expiry", `{"access_token":"new-access","refresh_token":"new-refresh","token_type":"Bearer","expires_in":3600}`},
		{"default expiry", `{"access_token":"new-access","refresh_token":"new-refresh","token_type":"Bearer"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			initial := expiredSession()
			store := newMemoryStore(initial)
			source := testSource(t, initial, store, server.URL, server.Client())
			if _, err := source.AccessToken(context.Background()); err != nil {
				t.Fatal(err)
			}
			if expiry := source.session.Expiry.String(); strings.Contains(expiry, "m=") {
				t.Fatalf("in-memory expiry keeps a monotonic clock reading: %s", expiry)
			}
		})
	}
}

func TestRefreshWithoutExpiryDoesNotRotateOnEveryRequest(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"access_token":"new-access","refresh_token":"new-refresh","token_type":"Bearer"}`)
	}))
	defer server.Close()
	initial := expiredSession()
	store := newMemoryStore(initial)
	source := testSource(t, initial, store, server.URL, server.Client())
	for range 2 {
		if token, err := source.AccessToken(context.Background()); err != nil || token != "new-access" {
			t.Fatalf("AccessToken = %q, %v", token, err)
		}
	}
	if requests.Load() != 1 {
		t.Fatalf("refresh requests = %d, want 1", requests.Load())
	}
}

func TestSourceInvalidGrantDeletesSessionAndRequiresLogin(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprint(w, `{"error":"invalid_grant","error_description":"secret server detail"}`)
	}))
	defer server.Close()

	initial := expiredSession()
	store := newMemoryStore(initial)
	source := testSource(t, initial, store, server.URL, server.Client())
	_, err := source.AccessToken(context.Background())
	if !errors.Is(err, ErrReauthRequired) {
		t.Fatalf("error = %v, want ErrReauthRequired", err)
	}
	if store.present || store.deletes != 1 {
		t.Fatalf("store present = %v, deletes = %d", store.present, store.deletes)
	}
	if strings.Contains(err.Error(), "secret server detail") {
		t.Fatalf("error leaked server detail: %v", err)
	}

	replacement := initial
	replacement.LoginID = "replacement-login"
	replacement.AccessToken = "replacement-access"
	replacement.RefreshToken = "replacement-refresh"
	replacement.Expiry = time.Now().Add(time.Hour)
	if err := store.Save(replacement); err != nil {
		t.Fatal(err)
	}
	if token, adoptErr := source.AccessToken(context.Background()); !errors.Is(adoptErr, ErrSessionReplaced) || token != "" {
		t.Fatalf("same-route replacement = %q, %v", token, adoptErr)
	}
}

func TestSourceSanitizesRefreshServerErrors(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = fmt.Fprint(w, `{"error":"temporarily_unavailable","error_description":"do not leak server-secret"}`)
	}))
	defer server.Close()
	initial := expiredSession()
	store := newMemoryStore(initial)
	source := testSource(t, initial, store, server.URL, server.Client())
	_, err := source.AccessToken(context.Background())
	if err == nil || !strings.Contains(err.Error(), "HTTP 503 (temporarily_unavailable)") || strings.Contains(err.Error(), "server-secret") {
		t.Fatalf("error = %v", err)
	}
	if !store.present || store.deletes != 0 {
		t.Fatal("transient refresh error removed the stored session")
	}
}

func TestSourceRequiresReauthWithoutRefreshToken(t *testing.T) {
	initial := expiredSession()
	initial.RefreshToken = ""
	store := newMemoryStore(initial)
	source := testSource(t, initial, store, "", http.DefaultClient)
	if _, err := source.AccessToken(context.Background()); !errors.Is(err, ErrReauthRequired) {
		t.Fatalf("error = %v, want ErrReauthRequired", err)
	}
	if store.present {
		t.Fatal("unusable session remains stored")
	}
}

func TestSourceCompletesInFlightRotationAfterCallerCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		var responded atomic.Bool
		client := inMemoryClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-release
			if err := r.Context().Err(); err != nil {
				t.Errorf("refresh request canceled with caller: %v", err)
			}
			responded.Store(true)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"access_token":"late","refresh_token":"late-refresh","expires_in":3600}`)
		}))
		initial := expiredSession()
		store := newMemoryStore(initial)
		store.saveFailures = 1
		store.saveErr = errors.New("transient keyring failure")
		source := testSource(t, initial, store, "https://auth.test/token", client)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			<-started
			cancel()
			close(release)
		}()
		token, err := source.AccessToken(ctx)
		if err != nil || token != "late" {
			t.Fatalf("AccessToken = %q, %v", token, err)
		}
		if !responded.Load() {
			t.Fatal("rotation returned before server response")
		}
		if store.session.RefreshToken != "late-refresh" {
			t.Fatalf("rotated session was not persisted: %#v", store.session)
		}
	})
}

func TestSourceRejectsReplacementLogin(t *testing.T) {
	for _, tt := range []struct {
		name          string
		replacementID string
		changeToken   bool
	}{
		{"new login", "login-2", true},
		{"new login with unchanged tokens", "login-2", false},
		{"older binary drops ID", "", true},
	} {
		for _, dirty := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/dirty=%t", tt.name, dirty), func(t *testing.T) {
				var requests atomic.Int32
				server := refreshServer(t, &requests)
				defer server.Close()
				initial := expiredSession()
				initial.WebOrigin = "https://first.datadoghq.com"
				store := newMemoryStore(initial)
				source, err := NewSource(context.Background(), store, server.Client())
				if err != nil {
					t.Fatal(err)
				}
				source.config.TokenURL = server.URL
				if dirty {
					source.dirty = true
					source.persistBase = initial
					source.session.AccessToken = "pending-access"
					source.session.RefreshToken = "pending-refresh"
				}
				replacement := initial
				replacement.LoginID = tt.replacementID
				if tt.changeToken {
					replacement.AccessToken = "replacement-access"
				}
				// The same org must also require a restart for a fresh login.
				store.session = replacement
				for range 2 {
					if token, err := source.AccessToken(context.Background()); !errors.Is(err, ErrSessionReplaced) || token != "" {
						t.Fatalf("AccessToken = %q, %v; want session replaced", token, err)
					}
				}
				if requests.Load() != 0 || store.saves != 0 || store.deletes != 0 || !sameSession(store.session, replacement) {
					t.Fatal("replacement login was refreshed or mutated")
				}
			})
		}
	}
}

func TestRejectAccessTokenDoesNotMutateReplacementLogin(t *testing.T) {
	initial := expiredSession()
	store := newMemoryStore(initial)
	source := testSource(t, initial, store, "", http.DefaultClient)
	replacement := initial
	replacement.LoginID = "replacement-login"
	store.session = replacement
	if err := source.RejectAccessToken(context.Background(), initial.AccessToken); !errors.Is(err, ErrSessionReplaced) {
		t.Fatalf("RejectAccessToken = %v, want session replaced", err)
	}
	if store.saves != 0 || !sameSession(store.session, replacement) {
		t.Fatal("replacement login was mutated")
	}
}

func TestRejectAccessTokenReconcilesDirtySession(t *testing.T) {
	noStagingEnv(t)
	tests := []struct {
		name             string
		setupStore       func(initial Session) *memoryStore
		setupDirty       func(initial Session) Session
		wantErr          error
		wantDirty        bool
		wantAccess       string
		wantRefresh      string
		wantNeedsRefresh bool
		wantRevoked      string
	}{
		{
			name: "persists pending rotation and ignores stale 401",
			setupStore: func(initial Session) *memoryStore {
				return newMemoryStore(initial)
			},
			setupDirty: func(initial Session) Session {
				rotated := initial
				rotated.AccessToken = "new-access"
				rotated.RefreshToken = "new-refresh"
				rotated.Expiry = time.Now().Add(time.Hour)
				return rotated
			},
			wantDirty:        false,
			wantAccess:       "new-access",
			wantRefresh:      "new-refresh",
			wantNeedsRefresh: false,
		},
		{
			name: "preserves pending rotation when store still fails",
			setupStore: func(initial Session) *memoryStore {
				store := newMemoryStore(initial)
				store.saveFailures = -1
				store.saveErr = errors.New("keyring unavailable")
				return store
			},
			setupDirty: func(initial Session) Session {
				rotated := initial
				rotated.AccessToken = "new-access"
				rotated.RefreshToken = "new-refresh"
				rotated.Expiry = time.Now().Add(time.Hour)
				return rotated
			},
			wantErr:     ErrSessionNotDurable,
			wantDirty:   true,
			wantAccess:  "new-access",
			wantRefresh: "new-refresh",
		},
		{
			name: "clears dirty state when retrying failed rejection",
			setupStore: func(initial Session) *memoryStore {
				return newMemoryStore(initial)
			},
			setupDirty: func(initial Session) Session {
				stale := initial
				stale.Expiry = time.Now().Add(-time.Minute)
				return stale
			},
			wantDirty:        false,
			wantAccess:       "old-access",
			wantRefresh:      "old-refresh",
			wantNeedsRefresh: true,
		},
		{
			name: "revokes orphaned rotation when session was deleted",
			setupStore: func(Session) *memoryStore {
				return &memoryStore{}
			},
			setupDirty: func(initial Session) Session {
				rotated := initial
				rotated.AccessToken = "new-access"
				rotated.RefreshToken = "new-refresh"
				rotated.Expiry = time.Now().Add(time.Hour)
				return rotated
			},
			wantErr:     ErrReauthRequired,
			wantDirty:   false,
			wantRevoked: "new-refresh",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var revoked string
				client := inMemoryClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if err := r.ParseForm(); err != nil {
						t.Errorf("ParseForm: %v", err)
					}
					revoked = r.Form.Get("token")
					w.WriteHeader(http.StatusOK)
				}))

				initial := expiredSession()
				initial.Expiry = time.Now().Add(time.Hour)
				store := tt.setupStore(initial)
				dirtySession := tt.setupDirty(initial)
				source := testSource(t, dirtySession, store, "", client)
				source.dirty = true
				source.persistBase = initial

				err := source.RejectAccessToken(context.Background(), "old-access")
				if tt.wantErr != nil {
					if !errors.Is(err, tt.wantErr) {
						t.Fatalf("RejectAccessToken = %v, want %v", err, tt.wantErr)
					}
				} else if err != nil {
					t.Fatalf("RejectAccessToken: %v", err)
				}
				if source.dirty != tt.wantDirty {
					t.Fatalf("source.dirty = %v, want %v", source.dirty, tt.wantDirty)
				}
				if tt.wantAccess != "" && source.session.AccessToken != tt.wantAccess {
					t.Fatalf("source access = %q, want %q", source.session.AccessToken, tt.wantAccess)
				}
				if tt.wantRefresh != "" && source.session.RefreshToken != tt.wantRefresh {
					t.Fatalf("source refresh = %q, want %q", source.session.RefreshToken, tt.wantRefresh)
				}
				if tt.wantErr == nil {
					if store.session.AccessToken != tt.wantAccess || store.session.RefreshToken != tt.wantRefresh {
						t.Fatalf("stored session = (%q, %q), want (%q, %q)",
							store.session.AccessToken, store.session.RefreshToken, tt.wantAccess, tt.wantRefresh)
					}
					if got := store.session.NeedsRefresh(time.Now()); got != tt.wantNeedsRefresh {
						t.Fatalf("stored NeedsRefresh = %v, want %v", got, tt.wantNeedsRefresh)
					}
				}
				if revoked != tt.wantRevoked {
					t.Fatalf("revoked = %q, want %q", revoked, tt.wantRevoked)
				}
			})
		})
	}
}

func TestSourceReleasesGateBeforeRevokingDirtyGrant(t *testing.T) {
	noStagingEnv(t)
	synctest.Test(t, func(t *testing.T) {
		revokeStarted := make(chan struct{})
		releaseRevoke := make(chan struct{})
		var releaseOnce sync.Once
		release := func() {
			releaseOnce.Do(func() { close(releaseRevoke) })
		}
		client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			close(revokeStarted)
			select {
			case <-releaseRevoke:
				rec := httptest.NewRecorder()
				rec.WriteHeader(http.StatusOK)
				return rec.Result(), nil
			case <-req.Context().Done():
				return nil, req.Context().Err()
			}
		})}

		initial := expiredSession()
		rotated := initial
		rotated.AccessToken = "rotated-access"
		rotated.RefreshToken = "rotated-refresh"
		rotated.Expiry = time.Now().Add(time.Hour)

		store := &memoryStore{}
		source := testSource(t, rotated, store, "", client)
		source.dirty = true
		source.persistBase = initial

		firstDone := make(chan struct{})
		var firstErr error
		t.Cleanup(func() {
			release()
			<-firstDone
		})
		go func() {
			defer close(firstDone)
			_, firstErr = source.AccessToken(context.Background())
		}()
		<-revokeStarted

		// While the first caller is blocked in best-effort revocation, a second
		// caller must be able to acquire s.gate immediately instead of waiting on
		// the revoke request.
		secondCtx, cancelSecond := context.WithTimeout(context.Background(), time.Second)
		defer cancelSecond()
		if _, err := source.AccessToken(secondCtx); !errors.Is(err, ErrReauthRequired) {
			t.Fatalf("second AccessToken = %v, want ErrReauthRequired", err)
		}

		release()
		<-firstDone
		if !errors.Is(firstErr, ErrReauthRequired) {
			t.Fatalf("first AccessToken = %v, want ErrReauthRequired", firstErr)
		}
	})
}
