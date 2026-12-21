package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/cutover"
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

	// Re-verifying with --prior-verdict passes while unchanged.
	stdout.Reset()
	if err := run([]string{
		"cutover", "gate",
		"--inventory", invFile,
		"--attestation", attFile,
		"--control", controlURL,
		"--prior-verdict", verdictFile,
		"--live-reverify",
	}, &stdout, &stderr); err != nil {
		t.Fatalf("re-verify cutover gate failed: %v\nstdout=%s", err, stdout.String())
	}

	// Mutating inventory revision between readiness and cutover fails closed.
	inv.Revision = strings.Repeat("e", 64)
	invRaw, _ = json.MarshalIndent(inv, "", "  ")
	if err := os.WriteFile(invFile, invRaw, 0o600); err != nil {
		t.Fatalf("rewrite inventory: %v", err)
	}
	stdout.Reset()
	err = run([]string{
		"cutover", "gate",
		"--inventory", invFile,
		"--attestation", attFile,
		"--control", controlURL,
		"--prior-verdict", verdictFile,
	}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "prior_verdict_control_revision_changed") {
		t.Fatalf("expected prior_verdict_control_revision_changed failure, got err=%v stdout=%s", err, stdout.String())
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
	stdout.Reset()
	err = run([]string{"cutover", "gate", "--inventory", invFile, "--attestation", attFile, "--prior-verdict", verdictFile, "--out", verdictFile}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "refuses to overwrite protected") {
		t.Fatalf("expected --out prior-verdict overwrite refusal, got %v", err)
	}
}
