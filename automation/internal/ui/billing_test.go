package ui

import (
	"strings"
	"testing"
)

// routeWithParams must preserve ?team_id=&project_id= (bare routes render
// shell-only) and fail fast when params are absent (never bare-nav).
func TestRouteWithParams(t *testing.T) {
	const q = "?team_id=1465734152086217&project_id=2368328570665139"
	cases := []struct {
		name  string
		loc   string
		route string
		want  string
	}{
		{"dashboard to billing", "https://omegameta.ge:8443/" + q, "/billing", "https://omegameta.ge:8443/billing" + q},
		{"billing to api-keys", "https://omegameta.ge:8443/billing" + q, "/api-keys", "https://omegameta.ge:8443/api-keys" + q},
		{"status to billing", "https://omegameta.ge:8443/status" + q, "/billing", "https://omegameta.ge:8443/billing" + q},
		{"usage to api-keys", "https://omegameta.ge:8443/usage" + q, "/api-keys", "https://omegameta.ge:8443/api-keys" + q},
		{"api-keys to billing", "https://omegameta.ge:8443/api-keys" + q, "/billing", "https://omegameta.ge:8443/billing" + q},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := routeWithParams(c.loc, c.route)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != c.want {
				t.Fatalf("got %q want %q", got, c.want)
			}
		})
	}
}

func TestRouteWithParamsBareFails(t *testing.T) {
	for _, loc := range []string{
		"https://omegameta.ge:8443/",
		"https://omegameta.ge:8443/billing",
		"https://omegameta.ge:8443/?team_id=1", // partial edge: still has query, must not error
	} {
		_, err := routeWithParams(loc, "/billing")
		if strings.Contains(loc, "?") && err != nil {
			t.Fatalf("loc %q has query but errored: %v", loc, err)
		}
		if !strings.Contains(loc, "?") && err == nil {
			t.Fatalf("bare loc %q must fail fast, got no error", loc)
		}
	}
}

// mask must never leak more than a prefix (log-scrub guard).
func TestMaskPrefixOnly(t *testing.T) {
	full := "mmeta-mock-key-16-eda7e4e2"
	m := mask(full)
	if len(m) > 12 {
		t.Fatalf("mask leaks %d chars", len(m))
	}
	if !strings.HasPrefix(full, m) {
		t.Fatalf("mask %q not a prefix of key", m)
	}
}
