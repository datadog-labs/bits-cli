package viz

import (
	"cmp"
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"net/url"
	"slices"
	"strings"
)

//go:embed mcp-host.html
var hostHTMLTemplate string

// Each tab's main frame loads only the host page, which the browser's request
// interception serves from memory at this origin.
const (
	hostOrigin  = "https://ddviz.localhost"
	hostPageURL = hostOrigin + "/"
)

var defaultTrustedDomainSuffixes = []string{".datadoghq.com", ".ddog-gov.com", ".datadoghq.eu"}

// trustedDomainSuffixes are the production suffixes, and the extra ones tests
// trust for a local fixture server.
func trustedDomainSuffixes(extra []string) []string {
	return append(slices.Clone(defaultTrustedDomainSuffixes), extra...)
}

// tabTheme is the terminal surface a tab matches.
type tabTheme struct {
	Dark       bool
	Background string // CSS color for --color-background-primary; "" is transparent
}

func (t tabTheme) cssBackground() string {
	return cmp.Or(strings.TrimSpace(t.Background), "transparent")
}

func themeName(dark bool) string {
	if dark {
		return "dark"
	}
	return "light"
}

func normalizeTrustedHosts(hosts []string) ([]string, error) {
	if len(hosts) == 0 {
		return nil, nil
	}
	normalized := make([]string, 0, len(hosts))
	for _, raw := range hosts {
		if raw == "" {
			continue
		}
		host := strings.ToLower(raw)
		if !isValidTrustedHost(host) {
			return nil, fmt.Errorf("trusted host %q is not a valid hostname", raw)
		}
		if !slices.Contains(normalized, host) {
			normalized = append(normalized, host)
		}
	}
	return normalized, nil
}

func isValidTrustedHost(host string) bool {
	if host == "" || !isSafeHTMLAttr(host) || strings.ContainsAny(host, " \t\r\n/*:?#@") {
		return false
	}
	u, err := url.Parse("https://" + host)
	if err != nil {
		return false
	}
	return u.Host == host && u.Hostname() == host &&
		u.Port() == "" && u.User == nil &&
		u.Path == "" && u.RawQuery == "" && u.Fragment == ""
}

func isTrustedURL(rawURL string, suffixes, hosts []string) bool {
	u, err := url.Parse(rawURL)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.User != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return false
	}
	for _, h := range hosts {
		if h != "" && host == strings.ToLower(h) {
			return true
		}
	}
	for _, suffix := range suffixes {
		suffix = strings.ToLower(suffix)
		domain := strings.TrimPrefix(suffix, ".")
		if host == domain || strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

func isHostPageURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	return err == nil && u.User == nil &&
		strings.EqualFold(u.Scheme+"://"+u.Host, hostOrigin) &&
		(u.Path == "" || u.Path == "/") && u.RawQuery == ""
}

func deriveCSPFrameSrc(frameSrc string, suffixes, hosts []string) (string, error) {
	u, err := url.Parse(frameSrc)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("cannot derive CSP frame-src origin from %q", frameSrc)
	}
	origin := u.Scheme + "://" + u.Host
	sources := make([]string, 0, 1+len(suffixes)+len(hosts))
	sources = append(sources, origin)
	for _, suffix := range suffixes {
		sources = append(sources, "https://*"+suffix)
	}
	for _, host := range hosts {
		host = strings.ToLower(host)
		if host == "" {
			continue
		}
		src := "https://" + host
		if !slices.Contains(sources, src) {
			sources = append(sources, src)
		}
	}
	return strings.Join(sources, " "), nil
}

// renderHostHTML renders a tab's host page, with a fresh CSP nonce, framing
// config.FrameURL.
func renderHostHTML(config browserConfig, theme tabTheme, suffixes []string) (string, error) {
	hosts, err := normalizeTrustedHosts(config.TrustedHosts)
	if err != nil {
		return "", err
	}
	if !isTrustedURL(config.FrameURL, suffixes, hosts) {
		return "", fmt.Errorf("frame URL %q is not a trusted HTTPS origin", config.FrameURL)
	}
	if hosts == nil {
		hosts = []string{}
	}
	nonce, err := generateCSPNonce()
	if err != nil {
		return "", err
	}
	cspFrameSrc, err := deriveCSPFrameSrc(config.FrameURL, suffixes, hosts)
	if err != nil {
		return "", err
	}
	attrValues := [][2]string{
		{"FRAME_SRC", config.FrameURL},
		{"CSP_FRAME_SRC", cspFrameSrc},
		{"CSP_NONCE", nonce},
	}
	result := hostHTMLTemplate
	for _, kv := range attrValues {
		key, val := kv[0], kv[1]
		if !isSafeHTMLAttr(val) {
			return "", fmt.Errorf("template attribute {{%s}} contains unsafe characters", key)
		}
		result = strings.ReplaceAll(result, "{{"+key+"}}", html.EscapeString(val))
	}

	jsValues := []struct {
		key string
		val any
	}{
		{"FRAME_SRC_JS", config.FrameURL},
		{"TRUSTED_DOMAIN_SUFFIXES", suffixes},
		{"TRUSTED_HOSTS", hosts},
		// Apps turn on in-Datadog behavior for "Datadog Bits"; Bits is not
		// Datadog's web UI.
		{"HOST_NAME", "bits-viz"},
		{"HOST_VERSION", cmp.Or(config.Version, "dev")},
		{"THEME", themeName(theme.Dark)},
		{"BACKGROUND_COLOR", theme.cssBackground()},
	}
	for _, item := range jsValues {
		encoded, err := json.Marshal(item.val)
		if err != nil {
			return "", err
		}
		result = strings.ReplaceAll(result, "{{"+item.key+"}}", string(encoded))
	}
	return result, nil
}

func generateCSPNonce() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(b[:]), nil
}

// isSafeHTMLAttr rejects quotes, angle brackets, semicolons (CSP delimiters),
// and control characters from HTML attribute and CSP directive placeholders.
func isSafeHTMLAttr(s string) bool {
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			continue
		}
		if strings.ContainsRune("-._~:/?#@=&+!,%()* ", r) {
			continue
		}
		return false
	}
	return true
}
