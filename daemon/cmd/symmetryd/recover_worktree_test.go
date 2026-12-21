package main

import (
	"bytes"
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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/secrets"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

const recoverFixtureToken = "sym_inst_worktree_recover_fixture"

func TestRecoverWorktreeReleaseRequiresAcceptedACK(t *testing.T) {
	proof := recoverWorktreeProof()
	instanceID := recoverFixtureInstanceID()
	wantRequest := releaseBody{
		SchemaVersion: "symmetry.v2.worktree_release", LocalWorktreeID: proof.WorktreeID,
		OwnerRunID: proof.OwnerRunID, OwnerSessionID: proof.OwnerSessionID,
		ClaimID: proof.ClaimID, Generation: proof.Generation, RuntimeEpoch: &proof.RuntimeEpoch,
		LaunchID:  proof.LaunchID,
		StopProof: stopProofBody{WaitStopped: true, OSMechanism: proof.OSMechanism, LaunchID: proof.LaunchID, ReceiptID: proof.ReceiptID},
	}
	var requests atomic.Int32
	// This loopback HTTP fixture supplies responses; it does not run Control or check its state.
	fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempt := requests.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/api/v2/instances/"+instanceID+"/worktree-claims/release" ||
			r.Header.Get("Authorization") != "Bearer "+recoverFixtureToken {
			t.Errorf("unexpected HTTP fixture request or credential: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		var got releaseBody
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil || !reflect.DeepEqual(got, wantRequest) {
			t.Errorf("HTTP fixture received a different stop proof or fence: %+v (decode: %v)", got, err)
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
		if attempt >= 3 {
			ack["state"], ack["outcome"] = "unclaimed", "released"
			ack["owner_run_id"], ack["owner_session_id"] = nil, nil
		}
		_ = json.NewEncoder(w).Encode(ack)
	}))
	t.Cleanup(fixture.Close)

	path := seedRecoverWorktree(t, fixture.URL, instanceID, proof, true)
	before := readRecoverWorktree(t, path)
	if len(before.locks) != 1 || len(before.ready) != 1 || before.release == nil || *before.release != proof {
		t.Fatalf("expected a writer lock and exact unacknowledged stop receipt: locks=%+v receipt=%+v pending=%+v", before.locks, before.release, before.ready)
	}
	for i, rejection := range []string{"409 worktree_claim_conflict", `worktree release ack state "writer" is not unclaimed`} {
		out, err := runRecoverWorktree(path)
		if err == nil || !strings.Contains(err.Error(), rejection) || requests.Load() != int32(i+1) {
			t.Fatalf("recover with %q: %v (HTTP requests: %d)", rejection, err, requests.Load())
		}
		assertNoRecoveredRelease(t, out)
		got := readRecoverWorktree(t, path)
		if !reflect.DeepEqual(got.locks, before.locks) || got.release == nil || *got.release != proof ||
			len(got.ready) != 1 || got.ready[0].ReceiptID != proof.ReceiptID || len(got.waiting) != 0 {
			t.Fatalf("%q changed the lock or lost the pending receipt: locks=%+v receipt=%+v pending=%+v waiting=%+v", rejection, got.locks, got.release, got.ready, got.waiting)
		}
	}

	out, err := runRecoverWorktree(path)
	if err != nil || requests.Load() != 3 || !strings.Contains(out, "replayed 1 worktree release(s)") {
		t.Fatalf("recover with accepted ACK: %v (HTTP requests: %d), stdout=%q", err, requests.Load(), out)
	}
	settled := readRecoverWorktree(t, path)
	if settled.release == nil || settled.release.AcknowledgedAt.IsZero() {
		t.Fatalf("exact stop receipt was not durably acknowledged: %+v", settled.release)
	}
	wantAck := proof
	wantAck.AcknowledgedAt = settled.release.AcknowledgedAt
	if *settled.release != wantAck || len(settled.locks)+len(settled.ready)+len(settled.waiting) != 0 {
		t.Fatalf("ACK did not settle the exact receipt and lock: receipt=%+v locks=%+v pending=%+v waiting=%+v", settled.release, settled.locks, settled.ready, settled.waiting)
	}

	out, err = runRecoverWorktree(path)
	if err != nil || requests.Load() != 3 {
		t.Fatalf("repeat recover: %v (HTTP requests: %d)", err, requests.Load())
	}
	assertNoRecoveredRelease(t, out)
	if got := readRecoverWorktree(t, path); !reflect.DeepEqual(got, settled) {
		t.Fatalf("repeat recover changed settled state: receipt=%+v locks=%+v pending=%+v waiting=%+v", got.release, got.locks, got.ready, got.waiting)
	}
}

func TestRecoverWorktreeWithoutReadyReceipt(t *testing.T) {
	for _, tc := range []struct {
		name     string
		evidence bool
	}{
		{name: "LockOnly"},
		{name: "MissingEvidence", evidence: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("unexpected request to HTTP fixture: %s %s", r.Method, r.URL.Path)
				http.NotFound(w, r)
			}))
			t.Cleanup(fixture.Close)
			proof := recoverWorktreeProof()
			proof.EvidencePending = tc.evidence // No registered worktree or path to reconcile.
			path := seedRecoverWorktree(t, fixture.URL, recoverFixtureInstanceID(), proof, tc.evidence)
			before := readRecoverWorktree(t, path)
			if len(before.locks) != 1 || len(before.ready) != 0 {
				t.Fatalf("expected a writer lock but no ready stop receipt: locks=%+v pending=%+v", before.locks, before.ready)
			}

			out, err := runRecoverWorktree(path)
			if tc.evidence {
				if err == nil || !strings.Contains(err.Error(), "worktree_path unknown") {
					t.Fatalf("recover without a path to reconcile evidence: %v", err)
				}
				if before.release == nil || *before.release != proof || len(before.waiting) != 1 || before.waiting[0] != proof {
					t.Fatalf("expected the exact unacknowledged receipt to be waiting for evidence: receipt=%+v waiting=%+v", before.release, before.waiting)
				}
			} else {
				// A successful exit is not proof that the daemon has no writer locks.
				if err != nil || before.release != nil || len(before.waiting) != 0 {
					t.Fatalf("recover with lock only: %v, receipt=%+v waiting=%+v", err, before.release, before.waiting)
				}
			}
			assertNoRecoveredRelease(t, out)
			if got := readRecoverWorktree(t, path); !reflect.DeepEqual(got, before) {
				t.Fatalf("recover changed worktree state with no releasable receipt: locks=%+v receipt=%+v pending=%+v waiting=%+v", got.locks, got.release, got.ready, got.waiting)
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
	// The Windows credential store is shared by the user; never reuse an enrollment key.
	var suffix [6]byte
	rand.Read(suffix[:])
	return fmt.Sprintf("0193ac10-1234-7abc-8def-%x", suffix)
}

func seedRecoverWorktree(t *testing.T, fixtureURL, instanceID string, proof state.WorktreeRelease, withRelease bool) string {
	t.Helper()
	dataDir := t.TempDir()
	path := filepath.Join(dataDir, "state.db")
	t.Setenv("SYMMETRY_CONTROL_URL", fixtureURL)
	t.Setenv("SYMMETRY_STATE_DB", path)
	t.Setenv("SYMMETRY_DATA_DIR", dataDir)
	t.Setenv("SYMMETRY_COLLECT_CONFIG", "")
	t.Setenv("SYMMETRY_COLLECT_ROOTS", "")
	useHeadlessSecretStore(t)

	ctx := context.Background()
	ref := secrets.Ref(fixtureURL, instanceID)
	credentials := secrets.Default()
	if err := credentials.Set(ctx, ref, recoverFixtureToken); err != nil {
		t.Fatalf("store fixture credential: %v", err)
	}
	t.Cleanup(func() {
		if err := credentials.Delete(ctx, ref); err != nil {
			t.Errorf("delete fixture credential: %v", err)
		}
	})

	store := openRecoverWorktreeStore(t, path)
	defer store.Close()
	digest := sha256.Sum256([]byte(recoverFixtureToken))
	now := time.Now().UTC()
	if err := store.SaveEnrollment(ctx, state.Enrollment{
		InstanceID: instanceID, SecretRef: ref, TokenSHA256: digest[:], ControlURL: fixtureURL,
		InstanceKind: "member", EnrolledAt: now, ExpiresAt: now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("save fixture enrollment: %v", err)
	}
	if err := store.AcquireWorktreeLock(ctx, state.WorktreeLock{
		WorktreeID: proof.WorktreeID, OwnerRunID: proof.OwnerRunID, OwnerSessionID: proof.OwnerSessionID,
		LaunchID: proof.LaunchID, ReceiptID: proof.ReceiptID, ClaimID: proof.ClaimID,
		Generation: proof.Generation, RuntimeEpoch: proof.RuntimeEpoch, LaunchState: state.LaunchStateStarted,
	}); err != nil {
		t.Fatalf("acquire fixture writer lock: %v", err)
	}
	if withRelease {
		if err := store.RecordWorktreeRelease(ctx, proof); err != nil {
			t.Fatalf("journal fixture stop receipt: %v", err)
		}
	}
	return path
}

func runRecoverWorktree(path string) (string, error) {
	var stdout bytes.Buffer
	err := run([]string{"recover", "--state", path}, &stdout, io.Discard)
	return stdout.String(), err
}

func assertNoRecoveredRelease(t *testing.T, stdout string) {
	t.Helper()
	if strings.Contains(stdout, "released ") || strings.Contains(stdout, "worktree release(s)") {
		t.Fatalf("recover reported a worktree release: %q", stdout)
	}
}

type recoverWorktreeSnapshot struct {
	locks          []state.WorktreeLock
	release        *state.WorktreeRelease
	ready, waiting []state.WorktreeRelease
}

func openRecoverWorktreeStore(t *testing.T, path string) *state.Store {
	t.Helper()
	store, err := state.Open(path)
	if err != nil {
		t.Fatalf("open fixture state.db: %v", err)
	}
	return store
}

func readRecoverWorktree(t *testing.T, path string) recoverWorktreeSnapshot {
	t.Helper()
	store := openRecoverWorktreeStore(t, path)
	defer store.Close()
	ctx := context.Background()
	locks, err := store.WorktreeLocks(ctx)
	if err != nil {
		t.Fatalf("read writer locks: %v", err)
	}
	release, err := store.WorktreeReleaseFor(ctx, testWorktreeID, testRunID)
	if err != nil {
		t.Fatalf("read stop receipt: %v", err)
	}
	ready, err := store.PendingWorktreeReleases(ctx)
	if err != nil {
		t.Fatalf("read pending worktree releases: %v", err)
	}
	waiting, err := store.PendingEvidenceWorktreeReleases(ctx)
	if err != nil {
		t.Fatalf("read worktree releases waiting for evidence: %v", err)
	}
	return recoverWorktreeSnapshot{locks: locks, release: release, ready: ready, waiting: waiting}
}
