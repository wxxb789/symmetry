package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/secrets"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

const recoverFixtureToken = "sym_inst_worktree_recover_fixture"

func TestRecoverWorktreeRequiresValidReleaseACK(t *testing.T) {
	proof := recoverWorktreeProof()
	instanceID := recoverFixtureInstanceID()
	want := releaseBody{
		SchemaVersion: "symmetry.v2.worktree_release", LocalWorktreeID: proof.WorktreeID,
		OwnerRunID: proof.OwnerRunID, OwnerSessionID: proof.OwnerSessionID,
		ClaimID: proof.ClaimID, Generation: proof.Generation, RuntimeEpoch: &proof.RuntimeEpoch,
		LaunchID:  proof.LaunchID,
		StopProof: stopProofBody{WaitStopped: true, OSMechanism: proof.OSMechanism, LaunchID: proof.LaunchID, ReceiptID: proof.ReceiptID},
	}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempt := requests.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/api/v2/instances/"+instanceID+"/worktree-claims/release" || r.Header.Get("Authorization") != "Bearer "+recoverFixtureToken {
			t.Errorf("unexpected recovery request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		var body releaseBody
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !reflect.DeepEqual(body, want) {
			t.Errorf("release request did not carry the journaled fence and proof: %+v (decode: %v)", body, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if attempt == 1 {
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"error":"worktree_claim_conflict"}`)
			return
		}
		ack := worktreeAck()
		ack["instance_id"] = instanceID
		if attempt > 2 {
			ack["state"], ack["outcome"] = "unclaimed", "released"
			ack["owner_run_id"], ack["owner_session_id"] = nil, nil
		}
		_ = json.NewEncoder(w).Encode(ack)
	}))
	t.Cleanup(server.Close)
	path := seedRecoverWorktree(t, server.URL, instanceID, proof, true)
	before := readRecoverWorktree(t, path)
	if len(before.locks) != 1 || before.release == nil || *before.release != proof || len(before.ready) != 1 {
		t.Fatalf("expected the writer lock and exact pending release: %+v", before)
	}
	commands := []string{"recover", "--state", path}
	for i, rejection := range []string{"HTTP conflict", "retained ACK"} {
		if err := run(commands, io.Discard, io.Discard); err == nil || requests.Load() != int32(i+1) {
			t.Fatalf("%s did not reject recovery after one attempt: err=%v, requests=%d", rejection, err, requests.Load())
		}
		got := readRecoverWorktree(t, path)
		if got.release == nil || *got.release != proof || len(got.ready) != 1 || got.ready[0].LastAttemptAt.IsZero() {
			t.Fatalf("%s did not retain the release and record its retry attempt: %+v", rejection, got)
		}
		pending := proof
		pending.LastAttemptAt = got.ready[0].LastAttemptAt
		if !reflect.DeepEqual(got.locks, before.locks) || got.ready[0] != pending || len(got.waiting) != 0 {
			t.Fatalf("%s changed the pending fence, proof, or lock: %+v", rejection, got)
		}
	}
	if err := run(commands, io.Discard, io.Discard); err != nil || requests.Load() != 3 {
		t.Fatalf("valid ACK did not complete recovery: err=%v, requests=%d", err, requests.Load())
	}
	settled := readRecoverWorktree(t, path)
	if settled.release == nil || settled.release.AcknowledgedAt.IsZero() {
		t.Fatalf("successful recovery did not durably acknowledge the release: %+v", settled.release)
	}
	proof.AcknowledgedAt = settled.release.AcknowledgedAt
	if *settled.release != proof || len(settled.locks)+len(settled.ready)+len(settled.waiting) != 0 {
		t.Fatalf("successful recovery did not settle the exact release and lock: %+v", settled)
	}
	if err := run(commands, io.Discard, io.Discard); err != nil || requests.Load() != 3 {
		t.Fatalf("recover retried an acknowledged release: err=%v, requests=%d", err, requests.Load())
	}
	if got := readRecoverWorktree(t, path); !reflect.DeepEqual(got, settled) {
		t.Fatalf("repeat recover changed settled state: got %+v, want %+v", got, settled)
	}
}

func TestRecoverWorktreeWithoutReadyReceipt(t *testing.T) {
	for _, tc := range []struct {
		name      string
		withProof bool
	}{{"LockOnly", false}, {"MissingEvidence", true}} {
		t.Run(tc.name, func(t *testing.T) {
			instanceID := recoverFixtureInstanceID()
			var releaseCalls int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.withProof && r.Method == http.MethodPost &&
					r.URL.Path == "/api/v2/instances/"+instanceID+"/worktree-claims/release" {
					releaseCalls++
					w.Header().Set("content-type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{
						"schema_version": "symmetry.v2.worktree_ack", "instance_id": instanceID,
						"worktree_id": "0193ac10-9999-7abc-8def-0123456789ab", "local_worktree_id": testWorktreeID,
						"owner_run_id": nil, "state": "unclaimed", "lock_version": 2, "outcome": "released",
					})
					return
				}
				t.Errorf("unexpected recovery request: %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
			}))
			t.Cleanup(server.Close)
			proof := recoverWorktreeProof()
			proof.EvidencePending = tc.withProof
			path := seedRecoverWorktree(t, server.URL, instanceID, proof, tc.withProof)
			before := readRecoverWorktree(t, path)
			wantReady := 0
			if tc.withProof {
				wantReady = 1
			}
			if len(before.locks) != 1 || len(before.ready) != wantReady {
				t.Fatalf("expected a writer lock and no ready release: %+v", before)
			}
			if tc.withProof {
				if before.release == nil || *before.release != proof || len(before.waiting) != 1 || before.waiting[0] != proof {
					t.Fatalf("expected the exact release to be waiting for evidence: %+v", before)
				}
			} else if before.release != nil || len(before.waiting) != 0 {
				t.Fatalf("expected no stop receipt in the lock-only case: %+v", before)
			}
			err := run([]string{"recover", "--state", path}, io.Discard, io.Discard)
			if (err != nil) != tc.withProof {
				t.Fatalf("unexpected recover result: %v", err)
			}
			got := readRecoverWorktree(t, path)
			if tc.withProof {
				if releaseCalls != 1 || got.release == nil || got.release.AcknowledgedAt.IsZero() ||
					len(got.locks) != 0 || len(got.ready) != 0 || len(got.waiting) != 1 {
					t.Fatalf("pending evidence suppressed stop delivery: calls=%d state=%+v", releaseCalls, got)
				}
				if err := run([]string{"recover", "--state", path}, io.Discard, io.Discard); err != nil || releaseCalls != 1 {
					t.Fatalf("acknowledged evidence capture did not retire: calls=%d err=%v", releaseCalls, err)
				}
				clean := readRecoverWorktree(t, path)
				if len(clean.waiting) != 0 || len(clean.ready) != 0 || clean.release == nil || clean.release.AcknowledgedAt.IsZero() {
					t.Fatalf("retired evidence left pending worktree state: %+v", clean)
				}
				return
			}
			if got.release != nil || len(got.waiting) != 0 || releaseCalls != 0 || !reflect.DeepEqual(got, before) {
				t.Fatalf("recover changed worktree state with no releasable receipt: got %+v, want %+v", got, before)
			}
		})
	}
}

func recoverWorktreeProof() state.WorktreeRelease {
	return state.WorktreeRelease{
		WorktreeID: testWorktreeID, OwnerRunID: testRunID, OwnerSessionID: "session-recover",
		LaunchID: "launch-recover", ReceiptID: "receipt-recover", ClaimID: testInstanceID,
		Generation: 2, RuntimeEpoch: 3, OSMechanism: "linux_process_group", Pid: 101,
		ProvenAt: time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC),
	}
}

func recoverFixtureInstanceID() string {
	// The per-user Windows credential store must not reuse enrollment keys across tests.
	var unique [6]byte
	rand.Read(unique[:])
	return fmt.Sprintf("0193ac10-1234-7abc-8def-%x", unique)
}

func seedRecoverWorktree(t *testing.T, controlURL, instanceID string, proof state.WorktreeRelease, withRelease bool) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "state.db")
	t.Setenv("SYMMETRY_CONTROL_URL", controlURL)
	t.Setenv("SYMMETRY_STATE_DB", path)
	t.Setenv("SYMMETRY_DATA_DIR", dir)
	t.Setenv("SYMMETRY_COLLECT_CONFIG", "")
	t.Setenv("SYMMETRY_COLLECT_ROOTS", "")
	useHeadlessSecretStore(t)

	ctx := context.Background()
	ref := secrets.Ref(controlURL, instanceID)
	credentials := secrets.Default()
	if err := credentials.Set(ctx, ref, recoverFixtureToken); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := credentials.Delete(ctx, ref); err != nil {
			t.Errorf("delete fixture credential: %v", err)
		}
	})
	store, err := state.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	digest := sha256.Sum256([]byte(recoverFixtureToken))
	now := time.Now().UTC()
	if err := store.SaveEnrollment(ctx, state.Enrollment{
		InstanceID: instanceID, SecretRef: ref, TokenSHA256: digest[:], ControlURL: controlURL,
		InstanceKind: "member", EnrolledAt: now, ExpiresAt: now.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.AcquireWorktreeLock(ctx, state.WorktreeLock{
		WorktreeID: proof.WorktreeID, OwnerRunID: proof.OwnerRunID, OwnerSessionID: proof.OwnerSessionID,
		LaunchID: proof.LaunchID, ReceiptID: proof.ReceiptID, ClaimID: proof.ClaimID,
		Generation: proof.Generation, RuntimeEpoch: proof.RuntimeEpoch, LaunchState: state.LaunchStateStarted,
	}); err != nil {
		t.Fatal(err)
	}
	if withRelease {
		if err := store.RecordWorktreeRelease(ctx, proof); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

type recoverWorktreeState struct {
	locks          []state.WorktreeLock
	release        *state.WorktreeRelease
	ready, waiting []state.WorktreeRelease
}

func readRecoverWorktree(t *testing.T, path string) recoverWorktreeState {
	t.Helper()
	store, err := state.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	locks, err := store.WorktreeLocks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	release, err := store.WorktreeReleaseFor(ctx, testWorktreeID, testRunID)
	if err != nil {
		t.Fatal(err)
	}
	ready, err := store.PendingWorktreeReleases(ctx)
	if err != nil {
		t.Fatal(err)
	}
	waiting, err := store.PendingEvidenceWorktreeReleases(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return recoverWorktreeState{locks: locks, release: release, ready: ready, waiting: waiting}
}
