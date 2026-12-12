package main

import (
	"net/url"
	"testing"
)

func TestDatabaseURLUsesLoopbackWithoutTLSAndKeepsPasswordVerbatim(t *testing.T) {
	const password = "p@ss:w/rd?#1"
	parsed, err := url.Parse(databaseURL(password))
	if err != nil {
		t.Fatalf("parse database URL: %v", err)
	}
	if parsed.Scheme != "postgresql" {
		t.Fatalf("scheme = %q, want postgresql", parsed.Scheme)
	}
	if parsed.Host != "127.0.0.1:"+pgPort {
		t.Fatalf("host = %q, want loopback:%s", parsed.Host, pgPort)
	}
	if parsed.Path != "/"+pgDatabase {
		t.Fatalf("path = %q, want /%s", parsed.Path, pgDatabase)
	}
	if got := parsed.Query().Get("sslmode"); got != "disable" {
		t.Fatalf("sslmode = %q, want disable", got)
	}
	if parsed.User == nil || parsed.User.Username() != pgUser {
		t.Fatalf("user = %v, want %s", parsed.User, pgUser)
	}
	if decoded, ok := parsed.User.Password(); !ok || decoded != password {
		t.Fatalf("password round-trip = %q/%v, want %q", decoded, ok, password)
	}
}

func TestChildEnvironmentAppendsDatabaseURL(t *testing.T) {
	env := childEnvironment([]string{"PATH=/usr/bin", "DATABASE_URL=", "PGSSLMODE=   ", "PHX_SERVER=true"}, "postgresql://example")
	if len(env) != 3 || env[0] != "PATH=/usr/bin" || env[1] != "PHX_SERVER=true" || env[2] != "DATABASE_URL=postgresql://example" {
		t.Fatalf("childEnvironment = %v", env)
	}
}
