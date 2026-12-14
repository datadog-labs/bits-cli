package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/datadog-labs/bits-cli/internal/site"
	"github.com/zalando/go-keyring"
)

func TestValidateOrg(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{name: "default", input: "default"},
		{name: "hyphen and underscore", input: "prod_us3-admin2"},
		{name: "starts with digit", input: "1st-org"},
		{name: "max length", input: strings.Repeat("a", 64)},
		{name: "empty", input: "", wantErr: true},
		{name: "whitespace", input: "   ", wantErr: true},
		{name: "uppercase", input: "Staging", wantErr: true},
		{name: "too long", input: strings.Repeat("a", 65), wantErr: true},
		{name: "leading hyphen", input: "-staging", wantErr: true},
		{name: "path traversal", input: "../etc", wantErr: true},
		{name: "colon", input: "a:b", wantErr: true},
		{name: "control char", input: "staging\n", wantErr: true},
		{name: "bidi control", input: "staging\u202e", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ValidateOrg(tt.input)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("ValidateOrg(%q) = %q, want error", tt.input, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ValidateOrg(%q): %v", tt.input, err)
			}
			if got != tt.input {
				t.Fatalf("ValidateOrg(%q) = %q", tt.input, got)
			}
		})
	}
}

func newDirStore(t *testing.T, dir, org string, keyringUp bool) Store {
	t.Helper()
	return Store{
		org:       org,
		configDir: dir,
		available: func() bool { return keyringUp },
	}
}

func testSessionFor(id, site, access, refresh string) Session {
	return Session{
		LoginID:      id,
		Site:         site,
		WebOrigin:    strings.Replace(site, "https://api.", "https://app.", 1),
		ClientID:     ProductionClientID,
		AccessToken:  access,
		TokenType:    "Bearer",
		RefreshToken: refresh,
		Expiry:       time.Now().Add(time.Hour).UTC().Truncate(time.Second),
	}
}

func TestStoreForIsolationKeyringAndFile(t *testing.T) {
	for _, keyringUp := range []bool{true, false} {
		mode := "file"
		if keyringUp {
			mode = "keyring"
		}
		t.Run(mode, func(t *testing.T) {
			keyring.MockInit()
			dir := t.TempDir()
			defStore := newDirStore(t, dir, DefaultOrg, keyringUp)
			stagingStore := newDirStore(t, dir, "staging", keyringUp)
			adminStore := newDirStore(t, dir, "prod-admin", keyringUp)

			defSess := testSessionFor("login-def", "https://api.datadoghq.com", "acc-def", "ref-def")
			stagingSess := testSessionFor("login-stg", "https://api.us3.datadoghq.com", "acc-stg", "ref-stg")
			adminSess := testSessionFor("login-adm", "https://api.datadoghq.com", "acc-adm", "ref-adm")

			for _, item := range []struct {
				store Store
				sess  Session
			}{
				{defStore, defSess},
				{stagingStore, stagingSess},
				{adminStore, adminSess},
			} {
				if err := item.store.Save(item.sess); err != nil {
					t.Fatalf("Save(%s): %v", item.store.Org(), err)
				}
			}

			if keyringUp {
				if _, err := keyring.Get(keyringService, "oauth-session"); err != nil {
					t.Fatalf("legacy default keyring entry missing: %v", err)
				}
				if _, err := keyring.Get(keyringService, "oauth-session:staging"); err != nil {
					t.Fatalf("named keyring entry missing: %v", err)
				}
			} else {
				if _, err := os.Stat(filepath.Join(dir, "oauth-session.json")); err != nil {
					t.Fatalf("legacy default fallback file missing: %v", err)
				}
				if _, err := os.Stat(filepath.Join(dir, "oauth-sessions", "session-staging.json")); err != nil {
					t.Fatalf("named fallback file missing: %v", err)
				}
			}

			// Corrupting staging must not affect default or prod-admin.
			if keyringUp {
				if err := keyring.Set(keyringService, "oauth-session:staging", "{corrupt"); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.WriteFile(filepath.Join(dir, "oauth-sessions", "session-staging.json"), []byte("{corrupt"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := stagingStore.Load(); !errors.Is(err, ErrSessionCorrupt) {
				t.Fatalf("corrupt staging Load = %v, want ErrSessionCorrupt", err)
			}
			if got, err := defStore.Load(); err != nil || !sameSession(got, defSess) {
				t.Fatalf("default Load after staging corruption = %+v, %v", got, err)
			}
			if got, err := adminStore.Load(); err != nil || !sameSession(got, adminSess) {
				t.Fatalf("prod-admin Load after staging corruption = %+v, %v", got, err)
			}

			// Deleting staging leaves default and prod-admin untouched.
			if err := stagingStore.Delete(); err != nil {
				t.Fatalf("Delete staging: %v", err)
			}
			if _, err := stagingStore.Load(); !errors.Is(err, ErrNoSession) {
				t.Fatalf("deleted staging Load = %v, want ErrNoSession", err)
			}
			if got, err := defStore.Load(); err != nil || !sameSession(got, defSess) {
				t.Fatalf("default Load after staging delete = %+v, %v", got, err)
			}
			if got, err := adminStore.Load(); err != nil || !sameSession(got, adminSess) {
				t.Fatalf("prod-admin Load after staging delete = %+v, %v", got, err)
			}
		})
	}
}

func TestStoreReconcileScopedToOneOrgAndReportsActualLocation(t *testing.T) {
	keyring.MockInit()
	dir := t.TempDir()
	defFile := newDirStore(t, dir, DefaultOrg, false)
	stgFile := newDirStore(t, dir, "staging", false)
	defSess := testSessionFor("login-def", "https://api.datadoghq.com", "acc-def", "ref-def")
	stgSess := testSessionFor("login-stg", "https://api.us3.datadoghq.com", "acc-stg", "ref-stg")
	if err := defFile.Save(defSess); err != nil {
		t.Fatal(err)
	}
	if err := stgFile.Save(stgSess); err != nil {
		t.Fatal(err)
	}

	// Before reconciliation, LoadWithLocation reports file fallback even if keyring is up.
	stgKeyring := newDirStore(t, dir, "staging", true)
	got, location, err := stgKeyring.LoadWithLocation()
	if err != nil || !sameSession(got, stgSess) || location != "file fallback" {
		t.Fatalf("LoadWithLocation before reconcile = %+v, %q, %v", got, location, err)
	}

	// Reconciling staging promotes only staging and leaves default's file untouched.
	if err := stgKeyring.reconcileLocked(); err != nil {
		t.Fatalf("reconcileLocked staging: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "oauth-sessions", "session-staging.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staging file should be removed after promotion: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "oauth-session.json")); err != nil {
		t.Fatalf("default file should remain untouched: %v", err)
	}
	got, location, err = stgKeyring.LoadWithLocation()
	if err != nil || !sameSession(got, stgSess) || location != "OS credential store" {
		t.Fatalf("LoadWithLocation after reconcile = %+v, %q, %v", got, location, err)
	}
}

func TestMultiOrgRefreshReplaceAndLogoutIsolation(t *testing.T) {
	keyring.MockInit()
	dir := t.TempDir()
	ctx := context.Background()

	defStore := newDirStore(t, dir, DefaultOrg, true)
	stgStore := newDirStore(t, dir, "staging", true)

	defSess := testSessionFor("login-def", "https://api.datadoghq.com", "acc-def", "ref-def")
	stgSess := testSessionFor("login-stg", "https://api.us3.datadoghq.com", "acc-stg", "ref-stg")
	stgSess.Expiry = time.Now().Add(-time.Minute)

	if err := defStore.Save(defSess); err != nil {
		t.Fatal(err)
	}
	if err := stgStore.Save(stgSess); err != nil {
		t.Fatal(err)
	}

	var refreshCalls atomic.Int32
	var revokedMu sync.Mutex
	var revoked []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/oauth2/token":
			if err := r.ParseForm(); err != nil {
				t.Errorf("ParseForm: %v", err)
			}
			switch r.Form.Get("grant_type") {
			case "refresh_token":
				refreshCalls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"access_token":"acc-stg-2","refresh_token":"ref-stg-2","token_type":"Bearer","expires_in":3600}`)
			case "authorization_code":
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"access_token":"acc-stg-new","refresh_token":"ref-stg-new","token_type":"Bearer","expires_in":3600}`)
			}
		case "/oauth2/v1/revoke":
			if err := r.ParseForm(); err != nil {
				t.Errorf("ParseForm: %v", err)
			}
			revokedMu.Lock()
			revoked = append(revoked, r.Form.Get("token"))
			revokedMu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		cloned := req.Clone(req.Context())
		target, _ := url.Parse(server.URL)
		cloned.URL.Scheme = target.Scheme
		cloned.URL.Host = target.Host
		return server.Client().Transport.RoundTrip(cloned)
	})}

	defSrc, err := NewSource(ctx, defStore, client)
	if err != nil {
		t.Fatalf("NewSource default: %v", err)
	}
	stgSrc1, err := NewSource(ctx, stgStore, client)
	if err != nil {
		t.Fatalf("NewSource staging 1: %v", err)
	}
	stgSrc2, err := NewSource(ctx, stgStore, client)
	if err != nil {
		t.Fatalf("NewSource staging 2: %v", err)
	}

	// Both staging sources share one refresh; default is unaffected.
	tok1, err := stgSrc1.AccessToken(ctx)
	if err != nil || tok1 != "acc-stg-2" {
		t.Fatalf("stgSrc1 AccessToken = %q, %v", tok1, err)
	}
	tok2, err := stgSrc2.AccessToken(ctx)
	if err != nil || tok2 != "acc-stg-2" {
		t.Fatalf("stgSrc2 AccessToken = %q, %v", tok2, err)
	}
	if refreshCalls.Load() != 1 {
		t.Fatalf("staging refresh calls = %d, want 1", refreshCalls.Load())
	}
	if defTok, err := defSrc.AccessToken(ctx); err != nil || defTok != "acc-def" {
		t.Fatalf("defSrc AccessToken = %q, %v", defTok, err)
	}

	// Replacement login on staging triggers ErrSessionReplaced ONLY on staging.
	cfg, err := ConfigForSite("https://us3.datadoghq.com", ProductionClientID)
	if err != nil {
		t.Fatal(err)
	}
	cfg.AuthorizeURL = server.URL + "/authorize"
	loggedIn, err := login(ctx, cfg, LoginOptions{
		Store:      stgStore,
		HTTPClient: client,
		OpenURL: func(raw string) error {
			u, _ := url.Parse(raw)
			q := u.Query()
			cb := q.Get("redirect_uri") + "?code=code-1&domain=us3.datadoghq.com&dd_oid=11111111-2222-3333-4444-555555555555&dd_org_name=Staging+Org&state=" + url.QueryEscape(q.Get("state"))
			resp, err := http.Get(cb) //nolint:gosec // loopback test callback
			if err != nil {
				return err
			}
			return resp.Body.Close()
		},
	})
	if err != nil {
		t.Fatalf("replacement login staging: %v", err)
	}
	if loggedIn.OrgUUID != "11111111-2222-3333-4444-555555555555" || loggedIn.OrgName != "Staging Org" {
		t.Fatalf("logged in org metadata = (%q, %q)", loggedIn.OrgUUID, loggedIn.OrgName)
	}
	if _, err := stgSrc1.AccessToken(ctx); !errors.Is(err, ErrSessionReplaced) {
		t.Fatalf("stgSrc1 after replacement = %v, want ErrSessionReplaced", err)
	}
	if defTok, err := defSrc.AccessToken(ctx); err != nil || defTok != "acc-def" {
		t.Fatalf("default affected by staging replacement: %q, %v", defTok, err)
	}
	revokedMu.Lock()
	gotRevoked := append([]string(nil), revoked...)
	revokedMu.Unlock()
	if len(gotRevoked) != 1 || gotRevoked[0] != "ref-stg-2" {
		t.Fatalf("revoked after staging replacement = %v, want [ref-stg-2]", gotRevoked)
	}

	// Logout staging leaves default intact and mentions --org staging on stale source.
	stgSrcNew, err := NewSource(ctx, stgStore, client)
	if err != nil {
		t.Fatalf("NewSource staging new: %v", err)
	}
	hadSession, revokeErr, err := Logout(ctx, stgStore, client)
	if err != nil || revokeErr != nil || !hadSession {
		t.Fatalf("Logout staging = had:%v revoke:%v err:%v", hadSession, revokeErr, err)
	}
	if _, err := stgSrcNew.AccessToken(ctx); !errors.Is(err, ErrReauthRequired) || !strings.Contains(err.Error(), "bits login --org staging") {
		t.Fatalf("stgSrcNew after logout = %v, want ErrReauthRequired mentioning bits login --org staging", err)
	}
	if defTok, err := defSrc.AccessToken(ctx); err != nil || defTok != "acc-def" {
		t.Fatalf("default affected by staging logout: %q, %v", defTok, err)
	}
}

func TestNamedSessionRefusesSymlinkDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX symlink test")
	}
	root := t.TempDir()
	target := t.TempDir()
	sessionsLink := filepath.Join(root, sessionsDirName)
	if err := os.Symlink(target, sessionsLink); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(sessionsLink, "session-staging.json")
	if err := saveSessionFileInRoot(path, root, true, fileTestSession()); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("saveSessionFileInRoot through symlink = %v, want symlink error", err)
	}
	if _, err := loadSessionFileInRoot(path, root, true); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("loadSessionFileInRoot through symlink = %v, want symlink error", err)
	}
}

func TestLoginCommandForSite(t *testing.T) {
	t.Setenv(EnvOrg, "")
	t.Setenv(site.EnvStagingSite, "https://login.staging.test")
	t.Setenv(site.EnvStagingDomain, "staging.test")
	t.Setenv(site.EnvStagingClientID, "staging-client")

	tests := []struct {
		name    string
		org     string
		siteURL string
		want    string
	}{
		{name: "empty site", org: "eu", siteURL: "", want: "bits login --org eu"},
		{name: "US1 omits site", org: "prod", siteURL: "https://api.datadoghq.com", want: "bits login --org prod"},
		{name: "EU1 uses app host", org: "eu", siteURL: "https://api.datadoghq.eu", want: "bits login --org eu --site app.datadoghq.eu"},
		{name: "US3 uses regional host", org: "us3", siteURL: "https://api.us3.datadoghq.com", want: "bits login --org us3 --site us3.datadoghq.com"},
		{name: "staging maps API host to login host", org: "stg", siteURL: "https://api.staging.test", want: "bits login --org stg --site login.staging.test"},
		{name: "default org with regional site", org: DefaultOrg, siteURL: "https://api.datadoghq.eu", want: "bits login --site app.datadoghq.eu"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := LoginCommandForSite(tt.org, tt.siteURL); got != tt.want {
				t.Fatalf("LoginCommandForSite(%q, %q) = %q, want %q", tt.org, tt.siteURL, got, tt.want)
			}
		})
	}
}

func TestListCandidateOrgsAndResolveByUUID(t *testing.T) {
	noStagingEnv(t)
	dir := t.TempDir()
	sessionsDir := filepath.Join(dir, sessionsDirName)
	if err := os.MkdirAll(sessionsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"session-staging.lock",
		"session-staging.json",
		"session-alpha.json",
		"session-Invalid.lock",
		"other.txt",
	} {
		if err := os.WriteFile(filepath.Join(sessionsDir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got, err := listCandidateOrgsInDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{DefaultOrg, "alpha", "staging"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("listCandidateOrgsInDir = %v, want %v", got, want)
	}

	const (
		us1Org  = "11111111-2222-3333-4444-555555555555"
		us3Org  = "22222222-3333-4444-aaaa-666666666666"
		sameOrg = "33333333-4444-5555-6666-777777777777"
		missing = "99999999-9999-9999-9999-999999999999"
	)
	base := map[string]Session{
		DefaultOrg: {Site: "https://api.datadoghq.com", OrgUUID: us1Org},
		"staging":  {Site: "https://api.us3.datadoghq.com", OrgUUID: us3Org},
		"admin":    {Site: "https://api.datadoghq.com", OrgUUID: sameOrg},
		"readonly": {Site: "https://api.datadoghq.com", OrgUUID: sameOrg},
	}
	candidates := []string{DefaultOrg, "admin", "readonly", "staging"}
	load := func(org string) (Session, error) {
		s, ok := base[org]
		if !ok {
			return Session{}, ErrNoSession
		}
		return s, nil
	}

	tests := []struct {
		name      string
		orgUUID   string
		preferred string
		wantOrg   string
		wantErr   error
	}{
		{name: "single match", orgUUID: us3Org, wantOrg: "staging"},
		{name: "uppercase uuid match", orgUUID: strings.ToUpper(us3Org), wantOrg: "staging"},
		{name: "default match", orgUUID: us1Org, wantOrg: DefaultOrg},
		{name: "ambiguous org without preference", orgUUID: sameOrg, wantErr: ErrAmbiguousOrg},
		{name: "ambiguous org broken by preferred", orgUUID: sameOrg, preferred: "readonly", wantOrg: "readonly"},
		{name: "no match", orgUUID: missing, wantErr: ErrNoMatchingOrg},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			org, _, err := resolveOrgByUUID(tt.orgUUID, tt.preferred, candidates, load)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("got (%q, %v), want error %v", org, err, tt.wantErr)
				}
				return
			}
			if err != nil || org != tt.wantOrg {
				t.Fatalf("got (%q, %v), want %q", org, err, tt.wantOrg)
			}
		})
	}

	// Unreadable default or preferred alias surfaces instead of switching accounts.
	readErr := errors.New("keyring unavailable")
	if _, _, err := resolveOrgByUUID(us1Org, "", []string{DefaultOrg, "staging"}, func(org string) (Session, error) {
		if org == DefaultOrg {
			return Session{}, readErr
		}
		return Session{Site: "https://api.datadoghq.com", OrgUUID: us1Org}, nil
	}); !errors.Is(err, readErr) {
		t.Fatalf("unreadable default = %v, want %v", err, readErr)
	}
	if _, _, err := resolveOrgByUUID(us1Org, "staging", []string{DefaultOrg, "staging"}, func(org string) (Session, error) {
		if org == "staging" {
			return Session{}, readErr
		}
		return Session{Site: "https://api.datadoghq.com", OrgUUID: us1Org}, nil
	}); !errors.Is(err, readErr) {
		t.Fatalf("unreadable preferred = %v, want %v", err, readErr)
	}

	// Configured staging callback domain is accepted as bare host or https URL.
	t.Setenv(site.EnvStagingSite, "https://login.staging.test")
	t.Setenv(site.EnvStagingDomain, "staging.test")
	t.Setenv(site.EnvStagingClientID, "staging-client")
	for _, raw := range []string{"staging.test", "https://staging.test"} {
		if host, err := ValidateSiteHost(raw); err != nil || host != "staging.test" {
			t.Fatalf("ValidateSiteHost(%q) = (%q, %v), want staging.test", raw, host, err)
		}
	}

	if got := sanitizeOrgName("bad\xffutf8"); got != "" {
		t.Fatalf("sanitizeOrgName accepted invalid UTF-8: %q", got)
	}

	nonRegular := filepath.Join(t.TempDir(), "not-a-regular-file")
	if err := os.Mkdir(nonRegular, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := loadSessionFile(nonRegular, true); err == nil || errors.Is(err, ErrSessionCorrupt) || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("loadSessionFile(dir) = %v, want non-corrupt read error", err)
	}
}
