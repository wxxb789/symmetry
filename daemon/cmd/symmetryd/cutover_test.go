package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/cutover"
	"github.com/wxxb789/symmetry/daemon/internal/oslock"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

func TestCutoverCLIAttestAndGateRoundTrip(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "d1", "state.db")
	store, err := state.Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	const (
		drainID    = "0193bd00-0000-7000-8000-000000000010"
		instanceID = "0193bd00-0000-7000-8000-000000000110"
		controlURL = "http://127.0.0.1:4000"
	)
	digest := sha256.Sum256([]byte("sym_inst_cli_test"))
	if err := store.SaveEnrollment(context.Background(), state.Enrollment{
		InstanceID:   instanceID,
		SecretRef:    "symmetryd/" + instanceID,
		TokenSHA256:  digest[:],
		ExpiresAt:    time.Now().UTC().Add(time.Hour),
		ControlURL:   controlURL,
		InstanceKind: "member",
		EnrolledAt:   time.Now().UTC(),
	}); err != nil {
		t.Fatalf("save enrollment: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	// Simulate a stopped resident `serve` lock file left behind on disk (real Unix nanosecond mtime)
	// so the CLI round-trip exercises `resident_lock_present=true` + string-encoded `resident_lock_mtime_nano`
	// through `cutover attest --out` -> `cutover gate` raw JSON wire scanner!
	lockPath := filepath.Join(filepath.Dir(dbPath), "resident", "state.db.lock")
	lock, err := oslock.Acquire(lockPath, oslock.NonBlocking)
	if err != nil {
		t.Fatalf("acquire resident lock: %v", err)
	}
	if err := lock.Release(); err != nil {
		t.Fatalf("release resident lock: %v", err)
	}

	attFile := filepath.Join(dir, "attestations", "d1.json")
	var stdout, stderr bytes.Buffer
	if err := run([]string{
		"cutover", "attest",
		"--state", dbPath,
		"--drain-id", drainID,
		"--control", controlURL,
		"--out", attFile,
	}, &stdout, &stderr); err != nil {
		t.Fatalf("cutover attest failed: %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}

	var att cutover.Attestation
	if err := json.Unmarshal(stdout.Bytes(), &att); err != nil {
		t.Fatalf("decode attestation stdout: %v", err)
	}
	if !att.Passed || att.InstanceID != instanceID || att.DrainID != drainID {
		t.Fatalf("unexpected attestation: %+v", att)
	}

	dID := drainID
	inv := cutover.ControlInventory{
		Drain: cutover.DrainStatus{
			State:        "draining",
			DrainID:      &dID,
			DrainEpoch:   1,
			StateVersion: 1,
		},
		DrainID:        drainID,
		DrainEpoch:     1,
		Revision:       strings.Repeat("f", 64),
		ControlDrained: true,
		InstanceCount:  1,
		Instances: []cutover.AffectedInstance{
			{
				InstanceID:   instanceID,
				TeamID:       "0193bd00-0000-7000-8000-000000000999",
				InstanceKind: "member",
				Hostname:     "cli-host",
				Revoked:      false,
				Reasons:      []string{"unrevoked"},
			},
		},
		Residuals: cutover.ControlResiduals{
			WorktreeClaims:       []json.RawMessage{},
			ActiveRuns:           []json.RawMessage{},
			ActiveSwitchHandoffs: []json.RawMessage{},
			PausingTasks:         []json.RawMessage{},
			ActiveRelayTransfers: []json.RawMessage{},
			UnsettledGddIntents:  []json.RawMessage{},
			UnsettledPrReviews:   []json.RawMessage{},
		},
	}
	invFile := filepath.Join(dir, "inventory.json")
	invRaw, _ := json.MarshalIndent(inv, "", "  ")
	if err := os.WriteFile(invFile, invRaw, 0o600); err != nil {
		t.Fatalf("write inventory: %v", err)
	}

	verdictFile := filepath.Join(dir, "verdict.json")
	stdout.Reset()
	stderr.Reset()
	if err := run([]string{
		"cutover", "gate",
		"--inventory", invFile,
		"--attestations-dir", filepath.Join(dir, "attestations"),
		"--control", controlURL,
		"--live-reverify",
		"--out", verdictFile,
	}, &stdout, &stderr); err != nil {
		t.Fatalf("cutover gate failed: %v\nstdout=%s", err, stdout.String())
	}

	// Re-verifying with --prior-verdict WITHOUT live Control fetch must ALWAYS fail closed.
	stdout.Reset()
	err = run([]string{
		"cutover", "gate",
		"--inventory", invFile,
		"--attestation", attFile,
		"--control", controlURL,
		"--prior-verdict", verdictFile,
		"--live-reverify",
	}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "requires live Control inventory fetch") {
		t.Fatalf("expected --prior-verdict without live Control fetch to fail closed, got %v", err)
	}

	// Stray positional arguments must fail closed instead of silently dropping trailing flags.
	stdout.Reset()
	err = run([]string{"cutover", "attest", "--drain-id", drainID, "--state", dbPath, "stray-arg"}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "positional arguments") {
		t.Fatalf("expected positional argument rejection for attest, got %v", err)
	}
	stdout.Reset()
	err = run([]string{"cutover", "gate", "--inventory", invFile, "stray-arg", "--live-reverify"}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "positional arguments") {
		t.Fatalf("expected positional argument rejection for gate, got %v", err)
	}

	// --out must refuse to overwrite state.db, WAL, or protected gate inputs (--prior-verdict/--inventory).
	stdout.Reset()
	err = run([]string{"cutover", "attest", "--drain-id", drainID, "--state", dbPath, "--out", dbPath}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "refuses to overwrite protected") {
		t.Fatalf("expected --out state.db overwrite refusal, got %v", err)
	}
	// Case-alias sidecar creation (e.g. STATE.DB-WAL on Windows/macOS when absent) must also fail closed.
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		stdout.Reset()
		upperWAL := filepath.Join(filepath.Dir(dbPath), strings.ToUpper(filepath.Base(dbPath)+"-wal"))
		err = run([]string{"cutover", "attest", "--drain-id", drainID, "--state", dbPath, "--out", upperWAL}, &stdout, &stderr)
		if err == nil || !strings.Contains(err.Error(), "refuses to overwrite protected") {
			t.Fatalf("expected case-alias sidecar refusal for %s, got %v", upperWAL, err)
		}
	}
	stdout.Reset()
	err = run([]string{"cutover", "gate", "--inventory", invFile, "--attestation", attFile, "--control", controlURL, "--out", invFile}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "refuses to overwrite protected") {
		t.Fatalf("expected --out inventory overwrite refusal, got %v", err)
	}
	// --out inside --attestations-dir (including nested subdirectories) or targeting attested state.db MUST fail closed.
	stdout.Reset()
	err = run([]string{"cutover", "gate", "--inventory", invFile, "--attestations-dir", filepath.Join(dir, "attestations"), "--control", controlURL, "--out", filepath.Join(dir, "attestations", "verdict.json")}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "refuses to write inside protected attestations directory") {
		t.Fatalf("expected --out inside attestations-dir refusal, got %v", err)
	}
	stdout.Reset()
	err = run([]string{"cutover", "gate", "--inventory", invFile, "--attestations-dir", filepath.Join(dir, "attestations"), "--control", controlURL, "--out", filepath.Join(dir, "attestations", "nested", "verdict.json")}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "refuses to write inside protected attestations directory") {
		t.Fatalf("expected --out inside nested attestations-dir refusal, got %v", err)
	}
	stdout.Reset()
	err = run([]string{"cutover", "gate", "--inventory", invFile, "--attestations-dir", filepath.Join(dir, "attestations"), "--control", controlURL, "--out", dbPath}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "refuses to overwrite protected") {
		t.Fatalf("expected --out state.db refusal in gate, got %v", err)
	}

	// Live Control inventory fetch (`--control-cookie` / `--inventory-url`): fails closed if Control exits drain
	// even while local daemon DBs and attestation files are completely unchanged.
	var srvMu sync.Mutex
	drainActive := true
	exitAfterFirstFetch := false
	fetchCalls := 0
	inv.Revision = strings.Repeat("f", 64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v2/cutover/inventory" || r.Header.Get("cookie") != "sym_sess=tok" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		srvMu.Lock()
		fetchCalls++
		active := drainActive
		invSnap := inv
		if active && exitAfterFirstFetch {
			drainActive = false
		}
		srvMu.Unlock()
		if !active {
			http.Error(w, `{"error":"cutover_drain_inactive"}`, http.StatusConflict)
			return
		}
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(invSnap)
	}))
	defer srv.Close()

	stdout.Reset()
	if err := run([]string{
		"cutover", "gate",
		"--control", controlURL,
		"--inventory-url", srv.URL,
		"--control-cookie", "sym_sess=tok",
		"--attestations-dir", filepath.Join(dir, "attestations"),
		"--prior-verdict", verdictFile,
		"--live-reverify",
	}, &stdout, &stderr); err != nil {
		t.Fatalf("live Control gate should pass while drain active: %v\nstdout=%s", err, stdout.String())
	}
	// Mutating Control's live inventory revision between readiness and cutover MUST fail closed.
	srvMu.Lock()
	inv.Revision = strings.Repeat("e", 64)
	srvMu.Unlock()
	stdout.Reset()
	err = run([]string{
		"cutover", "gate",
		"--control", controlURL,
		"--inventory-url", srv.URL,
		"--control-cookie", "sym_sess=tok",
		"--attestations-dir", filepath.Join(dir, "attestations"),
		"--prior-verdict", verdictFile,
		"--live-reverify",
	}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "prior_verdict_control_revision_changed") {
		t.Fatalf("expected prior_verdict_control_revision_changed via live Control fetch, got err=%v stdout=%s", err, stdout.String())
	}
	// Mid-gate Control drain exit (drain active on pre-fetch, exited before post-evaluation recheck)
	// MUST fail closed and refuse to publish or authorize a passing verdict!
	srvMu.Lock()
	inv.Revision = strings.Repeat("f", 64)
	fetchCallsBeforeMid := fetchCalls
	exitAfterFirstFetch = true
	srvMu.Unlock()
	midGateOut := filepath.Join(dir, "mid-gate-should-not-exist.json")
	stdout.Reset()
	err = run([]string{
		"cutover", "gate",
		"--control", controlURL,
		"--inventory-url", srv.URL,
		"--control-cookie", "sym_sess=tok",
		"--attestations-dir", filepath.Join(dir, "attestations"),
		"--prior-verdict", verdictFile,
		"--live-reverify",
		"--out", midGateOut,
	}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "post-evaluation live Control recheck failed") {
		t.Fatalf("expected post-evaluation live Control recheck failure, got err=%v stdout=%s", err, stdout.String())
	}
	srvMu.Lock()
	gotCalls := fetchCalls - fetchCallsBeforeMid
	exitAfterFirstFetch = false
	drainActive = false
	srvMu.Unlock()
	if gotCalls != 2 {
		t.Fatalf("expected exactly 2 live inventory fetches during mid-gate recheck, got %d", gotCalls)
	}
	if stdout.Len() != 0 {
		t.Fatalf("mid-gate failure must not publish a passing verdict to stdout, got %s", stdout.String())
	}
	if _, statErr := os.Stat(midGateOut); !os.IsNotExist(statErr) {
		t.Fatalf("mid-gate failed verdict must not be written to --out %s", midGateOut)
	}
	stdout.Reset()
	if err := run([]string{
		"cutover", "gate",
		"--control", controlURL,
		"--inventory-url", srv.URL,
		"--control-cookie", "sym_sess=tok",
		"--attestations-dir", filepath.Join(dir, "attestations"),
		"--prior-verdict", verdictFile,
		"--live-reverify",
	}, &stdout, &stderr); err == nil {
		t.Fatalf("live Control gate MUST fail closed once Control exits drain")
	}
}
