package main

import (
	"errors"
	"net/url"
	"os"
	"path/filepath"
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

func TestInterruptedInitIsDiscardedBeforeReinitialization(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, pgMajor)
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatalf("mkdir data dir: %v", err)
	}
	abandoned := filepath.Join(root, pgMajor+".init-interrupted")
	if err := os.MkdirAll(filepath.Join(abandoned, "base"), 0o700); err != nil {
		t.Fatalf("mkdir abandoned staging: %v", err)
	}
	if err := os.WriteFile(filepath.Join(abandoned, "PG_VERSION"), []byte(pgMajor+"\n"), 0o600); err != nil {
		t.Fatalf("write abandoned PG_VERSION: %v", err)
	}
	if err := removeStaleClusterStages(root, pgMajor); err != nil {
		t.Fatalf("removeStaleClusterStages: %v", err)
	}
	if _, err := os.Stat(abandoned); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("interrupted staging directory survived: %v", err)
	}
	if clusterExists(dataDir) {
		t.Fatal("an interrupted initdb must not count as an initialized cluster")
	}

	complete := filepath.Join(root, pgMajor+".init-complete")
	if err := os.MkdirAll(complete, 0o700); err != nil {
		t.Fatalf("mkdir complete staging: %v", err)
	}
	if err := os.WriteFile(filepath.Join(complete, "PG_VERSION"), []byte(pgMajor+"\n"), 0o600); err != nil {
		t.Fatalf("write staged PG_VERSION: %v", err)
	}
	if err := commitCluster(complete, dataDir); err != nil {
		t.Fatalf("commitCluster: %v", err)
	}
	if !clusterExists(dataDir) {
		t.Fatal("commitCluster did not install the staged cluster")
	}
	if _, err := os.Stat(complete); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staging directory was not renamed away: %v", err)
	}
}

func TestCommitClusterRefusesToReplaceInitializedCluster(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, pgMajor)
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatalf("mkdir data dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "PG_VERSION"), []byte(pgMajor+"\n"), 0o600); err != nil {
		t.Fatalf("write PG_VERSION: %v", err)
	}
	staging := filepath.Join(root, pgMajor+".init-live")
	if err := os.MkdirAll(staging, 0o700); err != nil {
		t.Fatalf("mkdir staging: %v", err)
	}
	if err := commitCluster(staging, dataDir); err == nil {
		t.Fatal("commitCluster replaced an initialized cluster")
	}
	if !clusterExists(dataDir) {
		t.Fatal("refused commitCluster damaged the initialized cluster")
	}
}

func TestRemoveStaleClusterStagesLeavesUnrelatedDirectories(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{pgMajor, pgMajor + ".init-one", "17", "18.backup"} {
		if err := os.MkdirAll(filepath.Join(root, name), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", name, err)
		}
	}
	if err := removeStaleClusterStages(root, pgMajor); err != nil {
		t.Fatalf("removeStaleClusterStages: %v", err)
	}
	for _, name := range []string{pgMajor, "17", "18.backup"} {
		if _, err := os.Stat(filepath.Join(root, name)); err != nil {
			t.Fatalf("removeStaleClusterStages removed %s: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, pgMajor+".init-one")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staging directory survived: %v", err)
	}
}
