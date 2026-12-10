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
// (`bits login`, `bits --resume <id>`). When BITS_ORG is set in the current
// shell, `--org default` is included so pasting the hint still targets the
// default slot. Machine-invoked ACP commands always pass `--org <alias>`.
// Pasting a default-slot hint from a shell without BITS_ORG into another shell
// that exports BITS_ORG is an accepted limit, matching standard env-var CLIs.
func LoginCommand(org string) string {
	if IsDefaultOrg(org) {
		if os.Getenv(EnvOrg) != "" {
			return "bits login --org " + DefaultOrg
		}
		return "bits login"
	}
	return "bits login --org " + org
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
// URL and returns its canonical lowercase hostname.
func ValidateSiteHost(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", errors.New("datadog site must not be empty")
	}
	staging, err := stagingSnapshot()
	if err != nil {
		return "", err
	}
	_, domain, err := normalizeSite(raw, staging)
	if err != nil {
		return "", err
	}
	if !validDNSHost(domain) {
		return "", errors.New("datadog site must use valid DNS labels")
	}
	return domain, nil
}

func validDNSHost(host string) bool {
	if len(host) == 0 || len(host) > 253 {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			isLetter := c >= 'a' && c <= 'z'
			isDigit := c >= '0' && c <= '9'
			if !isLetter && !isDigit && c != '-' {
				return false
			}
		}
	}
	return true
}

// ListCandidateOrgs returns the default alias followed by every valid named
// alias that has a lock or fallback file under the config directory.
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

// ResolveOrgForTarget resolves a Datadog site and/or org UUID to a saved local
// login alias. When multiple aliases match, preferredOrg (if set) and then
// DefaultOrg break the tie; otherwise ErrAmbiguousOrg is returned alongside all
// matching aliases.
func ResolveOrgForTarget(rawSite, orgUUID, preferredOrg string) (string, []string, error) {
	candidates, err := ListCandidateOrgs()
	if err != nil {
		return "", nil, err
	}
	return resolveOrgForTarget(rawSite, orgUUID, preferredOrg, candidates, func(org string) (Session, error) {
		store, err := StoreFor(org)
		if err != nil {
			return Session{}, err
		}
		return store.Load()
	})
}

func resolveOrgForTarget(rawSite, orgUUID, preferredOrg string, candidates []string, load func(string) (Session, error)) (string, []string, error) {
	var targetHost string
	var staging *site.StagingConfig
	if rawSite != "" {
		var err error
		staging, err = stagingSnapshot()
		if err != nil {
			return "", nil, err
		}
		_, targetHost, err = normalizeSite(rawSite, staging)
		if err != nil {
			return "", nil, err
		}
	}
	if orgUUID != "" && !ValidOrgUUID(orgUUID) {
		return "", nil, errors.New("invalid org uuid")
	}

	var matches []string
	sessions := make(map[string]Session, len(candidates))
	for _, alias := range candidates {
		sess, err := load(alias)
		if err != nil {
			continue
		}
		sessions[alias] = sess
		if targetHost != "" && !sessionMatchesSite(sess, targetHost, staging) {
			continue
		}
		if orgUUID != "" && !strings.EqualFold(sess.OrgUUID, orgUUID) {
			continue
		}
		matches = append(matches, alias)
	}

	// For site-only links, an exact saved customer origin beats a broader
	// regional suffix match.
	if orgUUID == "" && targetHost != "" && len(matches) > 1 {
		var exact []string
		for _, alias := range matches {
			if hostOfURL(sessions[alias].WebOrigin) == targetHost {
				exact = append(exact, alias)
			}
		}
		if len(exact) > 0 {
			matches = exact
		}
	}

	if len(matches) == 1 {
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

	// NOTE: Retro-compatibility fallback for sessions saved before Bits CLI
	// recorded dd_oid (OrgUUID) from the OAuth callback. If no slot carries a
	// matching OrgUUID, fall back to the active slot when it holds a legacy
	// session without OrgUUID on a matching site.
	if orgUUID != "" {
		fallback := DefaultOrg
		if preferredOrg != "" {
			fallback = preferredOrg
		}
		if sess, ok := sessions[fallback]; ok && sess.OrgUUID == "" {
			if targetHost == "" || sessionMatchesSite(sess, targetHost, staging) {
				return fallback, nil, nil
			}
		}
	}
	return "", nil, ErrNoMatchingOrg
}

func sessionMatchesSite(session Session, targetHost string, staging *site.StagingConfig) bool {
	sessionHost := hostOfURL(session.Site)
	if sessionHost == "" {
		return false
	}
	sessionDomain := strings.TrimPrefix(sessionHost, "api.")
	if targetHost == sessionHost || targetHost == sessionDomain {
		return true
	}
	if originHost := hostOfURL(session.WebOrigin); originHost != "" && targetHost == originHost {
		return true
	}
	if webHost, ok := site.WebHostForAssistantHost(sessionHost); ok && targetHost == webHost {
		return true
	}
	stripped := strings.TrimPrefix(strings.TrimPrefix(targetHost, "api."), "app.")
	if stripped == sessionDomain {
		return true
	}
	if staging != nil && sessionDomain == staging.Domain {
		if targetHost == staging.LoginHost || targetHost == staging.APIHost || targetHost == staging.Domain {
			return true
		}
	}
	// Customer subdomains (e.g. acme.us3.datadoghq.com or acme.datadoghq.com)
	// match their region's domain, but a distinct regional host (e.g.
	// us3.datadoghq.com) must not match the bare US1 family (datadoghq.com).
	if hasDomainSuffix(targetHost, sessionDomain) && !belongsToOtherRegion(targetHost, sessionDomain) {
		return true
	}
	return false
}

func belongsToOtherRegion(targetHost, sessionDomain string) bool {
	for _, region := range site.LoginRegions() {
		regionDomain := strings.TrimPrefix(region.WebHost, "app.")
		if regionDomain == sessionDomain {
			continue
		}
		if hasDomainSuffix(targetHost, regionDomain) && hasDomainSuffix(regionDomain, sessionDomain) {
			return true
		}
	}
	return false
}

func hostOfURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}
