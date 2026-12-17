package viz

import (
	"strings"
	"testing"
)

func TestRenderHostHTML(t *testing.T) {
	suffixes := trustedDomainSuffixes(nil)
	cfg := browserConfig{
		FrameURL: "https://api.datadoghq.com/api/unstable/dataviz-mcp-ui",
		Version:  "1.2.3",
	}
	first, err := renderHostHTML(cfg, tabTheme{Dark: true, Background: "#22252f"}, suffixes)
	if err != nil {
		t.Fatal(err)
	}
	second, err := renderHostHTML(cfg, tabTheme{Dark: false}, suffixes)
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("expected distinct CSP nonces across renders")
	}
	for _, want := range []string{
		`src="https://api.datadoghq.com/api/unstable/dataviz-mcp-ui"`,
		`frame-src https://api.datadoghq.com https://*.datadoghq.com https://*.ddog-gov.com https://*.datadoghq.eu;`,
		`window.nativeBridge(serialized)`,
		`let theme = "dark";`,
		`let backgroundColor = "#22252f";`,
		`name: "bits-viz"`,
		`version: "1.2.3"`,
		`openLinks: {},`,
		`serverTools: {},`,
		`availableDisplayModes: ['inline'],`,
		`containerDimensions: { width: frame.clientWidth, maxHeight: frame.clientHeight },`,
		`sendResponse(id, { mode: 'inline' });`,
		`'datadog/inline-chart-presentation': 'expanded',`,
	} {
		if !strings.Contains(first, want) {
			t.Errorf("host HTML missing %q", want)
		}
	}
	if !strings.Contains(second, `let theme = "light";`) || !strings.Contains(second, `let backgroundColor = "transparent";`) {
		t.Errorf("light host HTML missing light theme or default transparent background")
	}
	for _, unwanted := range []string{
		"window.webkit", "clipboard-read", "clipboard-write", "hideChrome", "{{",
		"DEBUG", "debug(", "BIDIRECTIONAL", "height: frame.clientHeight",
		"handleDisplayModeChanged", "handleFixedHeightChanged", "handleWindowFocusChanged", "updateModelContext",
	} {
		if strings.Contains(first, unwanted) {
			t.Errorf("host HTML unexpectedly contains %q", unwanted)
		}
	}

	// Host version is JSON-encoded so quotes and </script> cannot break out of JS.
	tricky, err := renderHostHTML(browserConfig{FrameURL: cfg.FrameURL, Version: "1.0';alert(1)//</script>"}, tabTheme{Dark: true}, suffixes)
	if err != nil {
		t.Fatalf("unexpected error for tricky version: %v", err)
	}
	if !strings.Contains(tricky, `version: "1.0';alert(1)//\u003c/script\u003e"`) {
		t.Errorf("version was not safely JSON-encoded in host HTML")
	}

	staging, err := renderHostHTML(browserConfig{FrameURL: "https://api.staging.test/app", TrustedHosts: []string{"API.staging.test"}}, tabTheme{}, suffixes)
	if err != nil {
		t.Fatalf("exact trusted host: %v", err)
	}
	if !strings.Contains(staging, `const TRUSTED_HOSTS = ["api.staging.test"];`) ||
		!strings.Contains(staging, `frame-src https://api.staging.test https://*.datadoghq.com`) ||
		strings.Contains(staging, "*.staging.test") {
		t.Errorf("staging host HTML does not trust only the exact host")
	}

	for _, bad := range []browserConfig{
		{FrameURL: "http://api.datadoghq.com/app"},
		{FrameURL: "https://evil.example.com/app"},
		{FrameURL: "https://user:pass@api.datadoghq.com/app"},
		{FrameURL: `https://api.datadoghq.com/app"onload="alert(1)`},
		{FrameURL: `https://api.datadoghq.com/app;script-src *`},
		{FrameURL: "https://api.datadoghq.com/app", TrustedHosts: []string{"*.staging.test"}},
	} {
		if _, err := renderHostHTML(bad, tabTheme{Dark: true}, suffixes); err == nil {
			t.Errorf("renderHostHTML(%+v) unexpectedly succeeded", bad)
		}
	}
}

func TestTrustedURLAndHostPageURL(t *testing.T) {
	suffixes := trustedDomainSuffixes(nil)
	for raw, want := range map[string]bool{
		"https://api.datadoghq.com/api/unstable/dataviz-mcp-ui": true,
		"https://datadoghq.com/":                                true,
		"https://app.datadoghq.eu/path":                         true,
		"https://app.ddog-gov.com/path":                         true,
		"http://api.datadoghq.com/":                             false,
		"https://notdatadoghq.com/":                             false,
		"https://datadoghq.com.evil.test/":                      false,
		"https://user@api.datadoghq.com/":                       false,
		"https://app.datad0g.com/":                              false,
	} {
		if got := isTrustedURL(raw, suffixes, nil); got != want {
			t.Errorf("isTrustedURL(%q) = %v, want %v", raw, got, want)
		}
	}
	if !isTrustedURL("https://api.staging.test/app", suffixes, []string{"api.staging.test"}) {
		t.Error("exact trusted host should be allowed")
	}
	if isTrustedURL("https://other.staging.test/app", suffixes, []string{"api.staging.test"}) {
		t.Error("unrelated host in same staging domain must not be allowed")
	}

	for raw, want := range map[string]bool{
		hostPageURL:                     true,
		"https://DDVIZ.localhost/":      true,
		"https://user@ddviz.localhost/": false,
		"https://ddviz.localhost":       true,
		"http://ddviz.localhost/":       false,
		"https://ddviz.localhost/other": false,
		"https://ddviz.localhost/?q=1":  false,
		"https://ddviz.localhost:8443/": false,
	} {
		if got := isHostPageURL(raw); got != want {
			t.Errorf("isHostPageURL(%q) = %v, want %v", raw, got, want)
		}
	}
}
