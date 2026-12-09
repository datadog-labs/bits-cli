package auth

import (
	"errors"
	"fmt"
)

const (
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

// LoginCommand formats the user-facing login command for org. When pinDefault
// is true, the default slot emits "--org default" so the command still targets
// the default slot when BITS_ORG is set in the shell.
func LoginCommand(org string, pinDefault bool) string {
	if IsDefaultOrg(org) {
		if pinDefault {
			return "bits login --org " + DefaultOrg
		}
		return "bits login"
	}
	return "bits login --org " + org
}

// LogoutCommand formats the user-facing logout command for org.
func LogoutCommand(org string, pinDefault bool) string {
	if IsDefaultOrg(org) {
		if pinDefault {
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
