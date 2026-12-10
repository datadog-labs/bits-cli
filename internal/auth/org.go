package auth

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/datadog-labs/bits-cli/internal/site"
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
