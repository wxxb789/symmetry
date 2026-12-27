package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/secrets"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

func TestVersionOutput(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := run([]string{"version"}, &stdout, &stderr); err != nil {
		t.Fatalf("version: %v", err)
	}
	if !strings.Contains(stdout.String(), "symmetryd 0.3.0-dev") {
		t.Fatalf("unexpected version output %q", stdout.String())
	}
}

func TestVersionOutputCarriesInjectedBuildMetadata(t *testing.T) {
	originalVersion, originalCommit, originalBuildDate := version, commit, buildDate
	t.Cleanup(func() {
		version, commit, buildDate = originalVersion, originalCommit, originalBuildDate
	})
	version, commit, buildDate = "2.0.0", "abc1234", "2026-12-11T00:00:00Z"

	var stdout, stderr bytes.Buffer
	if err := run([]string{"--version"}, &stdout, &stderr); err != nil {
		t.Fatalf("--version: %v", err)
	}
	const want = "symmetryd 2.0.0 (commit abc1234, built 2026-12-11T00:00:00Z)\n"
	if stdout.String() != want {
		t.Fatalf("version output %q, want %q", stdout.String(), want)
	}
}

func TestVersionTextOmitsEmptyBuildMetadata(t *testing.T) {
	originalVersion, originalCommit, originalBuildDate := version, commit, buildDate
	t.Cleanup(func() {
		version, commit, buildDate = originalVersion, originalCommit, originalBuildDate
	})

	cases := []struct {
		name      string
		commit    string
		buildDate string
		want      string
	}{
		{"empty ldflags", "", "", "symmetryd 2.0.0"},
		{"unknown defaults", "unknown", "unknown", "symmetryd 2.0.0"},
		{"commit only", "abc1234", "", "symmetryd 2.0.0 (commit abc1234)"},
		{"build date only", "", "2026-12-11T00:00:00Z", "symmetryd 2.0.0 (built 2026-12-11T00:00:00Z)"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			version, commit, buildDate = "2.0.0", tc.commit, tc.buildDate
			if got := versionText(); got != tc.want {
				t.Fatalf("versionText() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestMissingSubcommandFails(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := run(nil, &stdout, &stderr); err == nil {
		t.Fatal("expected usage error")
	}
	if !strings.Contains(stderr.String(), "Usage:") {
		t.Fatalf("expected usage text, got %q", stderr.String())
	}
}

func TestStatusReportsNotEnrolled(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.db")

	var stdout, stderr bytes.Buffer
	if err := run([]string{"status", "--state", statePath}, &stdout, &stderr); err != nil {
		t.Fatalf("status: %v", err)
	}
	if !strings.Contains(stdout.String(), "not enrolled") {
		t.Fatalf("unexpected status output %q", stdout.String())
	}
}

func TestMachineFingerprintMatchesContractPattern(t *testing.T) {
	pattern := regexp.MustCompile(`^[A-Za-z0-9:_-]{8,256}$`)
	fingerprint := machineFingerprint("eng-ws", "windows", "amd64")
	if !pattern.MatchString(fingerprint) {
		t.Fatalf("fingerprint %q does not match the wire contract", fingerprint)
	}
	second := machineFingerprint("eng-ws", "windows", "amd64")
	if fingerprint != second {
		t.Fatal("fingerprint must be stable for the same machine identity")
	}
}

func TestUnknownSubcommandFails(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := run([]string{"nope"}, &stdout, &stderr); err == nil {
		t.Fatal("expected unknown subcommand error")
	}
	for _, removed := range []string{"cutover"} {
		var removedOut, removedErr bytes.Buffer
		err := run([]string{removed}, &removedOut, &removedErr)
		if err == nil || !strings.Contains(err.Error(), "unknown subcommand") {
			t.Fatalf("removed bridge subcommand %q must fail as unknown, got %v", removed, err)
		}
	}
}

func TestRecoverReportsNotEnrolled(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.db")

	var stdout, stderr bytes.Buffer
	err := run([]string{"recover", "--state", statePath, "--control", "http://127.0.0.1:4000"}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "not enrolled") {
		t.Fatalf("expected a not-enrolled error, got %v", err)
	}
}

func TestRecoverRejectsConflictingControlOverrideWithoutSendingRequests(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.db")
	store, err := state.Open(statePath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}

	var hits int
	rogue := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		w.WriteHeader(http.StatusOK)
	}))
	defer rogue.Close()

	const enrolledURL = "https://enrolled.control.example"
	const instanceID = "0193ac10-1234-7abc-8def-0123456789ab"
	digest := sha256.Sum256([]byte("sym_inst_never_sent"))
	if err := store.SaveEnrollment(context.Background(), state.Enrollment{
		InstanceID:   instanceID,
		SecretRef:    secrets.Ref(enrolledURL, instanceID),
		TokenSHA256:  digest[:],
		ExpiresAt:    time.Now().Add(time.Hour),
		ControlURL:   enrolledURL,
		InstanceKind: "member",
		EnrolledAt:   time.Now(),
	}); err != nil {
		t.Fatalf("save enrollment: %v", err)
	}
	_ = store.Close()

	var stdout, stderr bytes.Buffer
	err = run([]string{"recover", "--state", statePath, "--control", rogue.URL}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "does not match enrolled control URL") {
		t.Fatalf("expected destination conflict error, got %v", err)
	}
	if hits != 0 {
		t.Fatalf("rogue destination must receive zero requests, got %d", hits)
	}
}

func TestReEnrollUsesPersistedKindAndControlURLByDefault(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.db")
	store, err := state.Open(statePath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}

	var authConfigHits int
	persistedServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/auth/config" {
			authConfigHits++
			// Return 503 after recording that bare --re-enroll targeted the persisted Control URL.
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		http.NotFound(w, r)
	}))
	defer persistedServer.Close()

	const instanceID = "0193ac10-1234-7abc-8def-0123456789ab"
	digest := sha256.Sum256([]byte("sym_inst_old"))
	if err := store.SaveEnrollment(context.Background(), state.Enrollment{
		InstanceID:   instanceID,
		SecretRef:    secrets.Ref(persistedServer.URL, instanceID),
		TokenSHA256:  digest[:],
		ExpiresAt:    time.Now().Add(time.Hour),
		ControlURL:   persistedServer.URL,
		InstanceKind: "automation",
		EnrolledAt:   time.Now(),
	}); err != nil {
		t.Fatalf("save enrollment: %v", err)
	}
	_ = store.Close()

	// Running bare `enroll --re-enroll` without --control or --automation MUST contact the
	// persisted Control URL rather than falling back to the default localhost:4000 config.
	var stdout, stderr bytes.Buffer
	_ = run([]string{"enroll", "--re-enroll", "--state", statePath}, &stdout, &stderr)
	if authConfigHits != 1 {
		t.Fatalf("expected bare --re-enroll to target persisted Control URL once, got %d hits", authConfigHits)
	}
}

func TestUsageMentionsRecover(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := run([]string{"help"}, &stdout, &stderr); err != nil {
		t.Fatalf("help: %v", err)
	}
	if !strings.Contains(stdout.String(), "symmetryd recover") {
		t.Fatalf("usage must document recovery: %q", stdout.String())
	}
	if !strings.Contains(stdout.String(), "--re-enroll") {
		t.Fatalf("usage must document --re-enroll: %q", stdout.String())
	}
	for _, removed := range []string{"symmetryd launch", "symmetryd claim", "symmetryd release", "symmetryd cutover"} {
		if strings.Contains(stdout.String(), removed) {
			t.Fatalf("usage still dispatches removed legacy command %q: %q", removed, stdout.String())
		}
	}
}
