package main

import (
	"strings"
	"testing"
)

func TestVerifyHealthzAcceptsOnlyOKStatus(t *testing.T) {
	if err := verifyHealthz([]byte(`{"status":"ok","version":"0.2.0"}`)); err != nil {
		t.Fatalf("verifyHealthz rejected a healthy payload: %v", err)
	}
	for name, body := range map[string]string{
		"degraded":     `{"status":"degraded"}`,
		"missing":      `{}`,
		"invalid json": `not-json`,
	} {
		if err := verifyHealthz([]byte(body)); err == nil {
			t.Fatalf("verifyHealthz accepted the %s payload %s", name, body)
		}
	}
}

func TestParsePortBounds(t *testing.T) {
	if port, err := parsePort("4000"); err != nil || port != 4000 {
		t.Fatalf("parsePort(4000) = %d, %v", port, err)
	}
	for _, value := range []string{"", "0", "65536", "abc"} {
		if _, err := parsePort(value); err == nil || !strings.Contains(err.Error(), "PORT") {
			t.Fatalf("parsePort(%q) error = %v", value, err)
		}
	}
}
