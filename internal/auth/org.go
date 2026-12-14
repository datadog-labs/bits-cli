package auth

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/datadog-labs/bits-cli/internal/config"
	"github.com/datadog-labs/bits-cli/internal/site"
)

var (
	// ErrNoMatchingOrg reports that no saved OAuth login matches the requested
	// Datadog site and/or org UUID.
	ErrNoMatchingOrg = errors.New("no saved login matches the requested Datadog org")
	// ErrAmbiguousOrg reports that multiple saved OAuth logins match the
	// requested Datadog site and/or org UUID.
	ErrAmbiguousOrg = errors.New("multiple saved logins match the requested Datadog org")
)

const (
	// EnvOrg selects the saved OAuth login session when --org is not passed.
	EnvOrg = "BITS_ORG"

	// DefaultOrg names the default OAuth login slot. It maps to the legacy
	// single-login credential entry so existing users upgrade without signing
	// in again.
	DefaultOrg = "default"

	maxOrgLength      = 64
	sessionsDirName   = "oauth-sessions"
	sessionFilePrefix = "session-"
)

// IsDefaultOrg reports whether org names the default login slot.
func IsDefaultOrg(org string) bool {
	return org == "" || org == DefaultOrg
}

// ValidateOrg checks that raw is a valid login alias: 1 to 64 lowercase ASCII
// letters, digits, hyphens, or underscores, starting with a letter or digit.
// "default" is valid and addresses the default login slot.
func ValidateOrg(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("org name must not be empty")
	}
	if len(raw) > maxOrgLength {
		return "", fmt.Errorf("org name %q must be at most %d characters", raw, maxOrgLength)
	}
	for i := range len(raw) {
		c := raw[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isLower && !isDigit {
				return "", fmt.Errorf("org name %q must start with a lowercase letter or digit (use lowercase letters, digits, hyphens, and underscores)", raw)
			}
			continue
		}
		if !isLower && !isDigit && c != '-' && c != '_' {
			return "", fmt.Errorf("org name %q may contain only lowercase letters, digits, hyphens, and underscores", raw)
		}
	}
	return raw, nil
}

// LoginCommand formats the user-facing login command for org.
//
// NOTE: Suggested commands for the default slot omit `--org default` when
// BITS_ORG is unset so single-login users keep seeing short commands
// (`bits login`, `bits logout`, `bits --conversation <id>`). When BITS_ORG is
// set in the current shell, `--org default` is included so pasting the hint
// still targets the default slot. Machine-invoked commands (ACP, terminal
// resume) always pass `--org <alias>`. Pasting a default-slot hint from a
// shell without BITS_ORG (including `BITS_ORG= bits ...`) into a shell that
// exports BITS_ORG is an accepted limit, matching standard env-var CLIs.
func LoginCommand(org string) string {
	if IsDefaultOrg(org) {
		if os.Getenv(EnvOrg) != "" {
			return "bits login --org " + DefaultOrg
		}
		return "bits login"
	}
	return "bits login --org " + org
}

// LoginCommandForSite formats the user-facing login command for org and, when
// siteURL identifies a non-US1 Datadog site (such as EU1, US3, or a configured
// staging host), appends `--site <login-host>` so pasting the command does not
// overwrite the slot with a US1 production login.
//
// NOTE: When siteURL is empty (for example a missing or corrupt session whose
// site is unknown), `--site` is omitted; custom `--client-id` overrides (such
// as GovCloud or staging without BITS_STAGING_CLIENT_ID) are also intentionally
// omitted as an accepted limit.
func LoginCommandForSite(org, siteURL string) string {
	cmd := LoginCommand(org)
	loginHost := LoginHintSite(siteURL)
	if loginHost == "" || loginHost == "app.datadoghq.com" {
		return cmd
	}
	return cmd + " --site " + loginHost
}

// LoginHintSite maps a Datadog API URL, callback domain, or login host to the
// `--site` hostname expected by `bits login`. It returns "" when rawSite is
// empty or malformed.
func LoginHintSite(rawSite string) string {
	raw := strings.TrimSpace(rawSite)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return ""
	}
	if staging, ok, err := site.StagingFromEnv(); err == nil && ok &&
		(host == staging.LoginHost || host == staging.Domain || host == staging.APIHost) {
		return staging.LoginHost
	}
	if webHost, ok := site.WebHostForAssistantHost(host); ok {
		return webHost
	}
	if !strings.HasPrefix(host, "api.") {
		if webHost, ok := site.WebHostForAssistantHost("api." + host); ok {
			return webHost
		}
		return host
	}
	return strings.TrimPrefix(host, "api.")
}

// LogoutCommand formats the user-facing logout command for org.
func LogoutCommand(org string) string {
	if IsDefaultOrg(org) {
		if os.Getenv(EnvOrg) != "" {
			return "bits logout --org " + DefaultOrg
		}
		return "bits logout"
	}
	return "bits logout --org " + org
}

func storeOrg(store CredentialStore) string {
	if builtIn, ok := store.(Store); ok {
		return builtIn.Org()
	}
	return DefaultOrg
}

// ValidOrgUUID reports whether id is a canonical lowercase UUID.
func ValidOrgUUID(id string) bool {
	if len(id) != 36 || id[8] != '-' || id[13] != '-' || id[18] != '-' || id[23] != '-' || id != strings.ToLower(id) {
		return false
	}
	for i, r := range id {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			continue
		}
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// ValidateSiteHost validates raw as a non-empty Datadog site hostname or https
// URL (including the configured staging callback domain) and returns its
// canonical lowercase hostname.
func ValidateSiteHost(raw string) (string, error) {
	staging, err := stagingSnapshot()
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrSiteConfiguration, err)
	}
	return normalizeTargetSiteHost(raw, staging)
}

func normalizeTargetSiteHost(raw string, staging *site.StagingConfig) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("datadog site must not be empty")
	}
	candidate := trimmed
	if !strings.Contains(candidate, "://") {
		candidate = "https://" + candidate
	}
	u, err := url.Parse(candidate)
	if err != nil {
		return "", fmt.Errorf("parse Datadog site: %w", err)
	}
	if u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Port() != "" ||
		strings.HasSuffix(u.Host, ":") || strings.ContainsAny(candidate, "?#") ||
		(u.Path != "" && u.Path != "/") || u.EscapedPath() != u.Path {
		return "", errors.New("datadog site must be an https URL or hostname without credentials, port, path, query, or fragment")
	}
	domain := strings.ToLower(u.Hostname())
	if err := site.ValidHostnameLabels(domain); err != nil {
		return "", err
	}
	if isDatadogDomain(domain) || isStagingHost(domain, staging) || (staging != nil && domain == staging.Domain) {
		return domain, nil
	}
	return "", fmt.Errorf("datadog site must use a Datadog-owned hostname; a staging host is reachable only by configuring %s and %s", site.EnvStagingSite, site.EnvStagingDomain)
}

// ListCandidateOrgs returns the default alias followed by every valid named
// alias that has a lock or fallback file under the config directory.
//
// NOTE: Discovery uses the local oauth-sessions directory rather than native OS
// keyring enumeration, so named credentials saved under a different
// BITS_CONFIG_DIR are only discovered if passed explicitly as preferredOrg.
func ListCandidateOrgs() ([]string, error) {
	dir, err := config.Dir()
	if err != nil {
		return nil, err
	}
	return listCandidateOrgsInDir(dir)
}

func listCandidateOrgsInDir(configDir string) ([]string, error) {
	seen := map[string]struct{}{DefaultOrg: {}}
	entries, err := os.ReadDir(filepath.Join(configDir, sessionsDirName))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, sessionFilePrefix) {
			continue
		}
		alias, ok := strings.CutSuffix(strings.TrimPrefix(name, sessionFilePrefix), ".lock")
		if !ok {
			alias, ok = strings.CutSuffix(strings.TrimPrefix(name, sessionFilePrefix), ".json")
		}
		if !ok {
			continue
		}
		if _, err := ValidateOrg(alias); err != nil {
			continue
		}
		seen[alias] = struct{}{}
	}
	orgs := make([]string, 0, len(seen))
	for alias := range seen {
		if alias != DefaultOrg {
			orgs = append(orgs, alias)
		}
	}
	slices.Sort(orgs)
	return append([]string{DefaultOrg}, orgs...), nil
}

// ResolveOrgByUUID resolves a Datadog org UUID to a saved local login alias.
// When multiple aliases match, preferredOrg (if set) and then DefaultOrg break
// the tie; otherwise ErrAmbiguousOrg is returned alongside all matching aliases.
func ResolveOrgByUUID(orgUUID, preferredOrg string) (string, []string, error) {
	candidates, err := ListCandidateOrgs()
	if err != nil {
		return "", nil, err
	}
	if preferredOrg != "" && !slices.Contains(candidates, preferredOrg) {
		if _, err := ValidateOrg(preferredOrg); err == nil {
			candidates = append(candidates, preferredOrg)
		}
	}
	return resolveOrgByUUID(orgUUID, preferredOrg, candidates, func(org string) (Session, error) {
		store, err := StoreFor(org)
		if err != nil {
			return Session{}, err
		}
		return store.Load()
	})
}

func resolveOrgByUUID(orgUUID, preferredOrg string, candidates []string, load func(string) (Session, error)) (string, []string, error) {
	orgUUID = normalizeOrgUUID(orgUUID)
	if orgUUID == "" {
		return "", nil, errors.New("invalid org uuid")
	}

	var matches []string
	var firstReadErr, preferredReadErr, defaultReadErr error
	for _, alias := range candidates {
		sess, err := load(alias)
		if err != nil {
			if !errors.Is(err, ErrNoSession) {
				if firstReadErr == nil {
					firstReadErr = err
				}
				if alias == preferredOrg {
					preferredReadErr = err
				}
				if alias == DefaultOrg {
					defaultReadErr = err
				}
			}
			continue
		}
		if strings.EqualFold(sess.OrgUUID, orgUUID) {
			matches = append(matches, alias)
		}
	}

	if preferredReadErr != nil {
		return "", nil, preferredReadErr
	}
	if defaultReadErr != nil && (preferredOrg == "" || !slices.Contains(matches, preferredOrg)) {
		return "", nil, defaultReadErr
	}
	if len(matches) == 1 {
		if firstReadErr != nil && matches[0] != preferredOrg && matches[0] != DefaultOrg {
			return "", nil, firstReadErr
		}
		return matches[0], matches, nil
	}
	if len(matches) > 1 {
		if preferredOrg != "" && slices.Contains(matches, preferredOrg) {
			return preferredOrg, matches, nil
		}
		if slices.Contains(matches, DefaultOrg) {
			return DefaultOrg, matches, nil
		}
		return "", matches, ErrAmbiguousOrg
	}
	if firstReadErr != nil {
		return "", nil, firstReadErr
	}
	return "", nil, ErrNoMatchingOrg
}
