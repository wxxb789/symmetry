package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/egress"
	"github.com/wxxb789/symmetry/daemon/internal/harnesssync"
	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

type mergeApplyFixture struct {
	runtime    *daemonRuntime
	proposalID string
	previewSHA string
	targetPath string
	baseBytes  []byte
	dataDir    string
}

func setupMergeApplyFixture(t *testing.T, server *httptest.Server) *mergeApplyFixture {
	t.Helper()

	dataDir := t.TempDir()
	t.Setenv("SYMMETRY_DATA_DIR", dataDir)

	rt := newTestRuntime(t, server, "sym_instance_token_1234567890")
	ctx := context.Background()

	managedRoot := filepath.Join(dataDir, "harness", rt.enrollment.Scope())
	targetPath := filepath.Join(managedRoot, ".codex", "settings.json")
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o700); err != nil {
		t.Fatalf("mkdir managed: %v", err)
	}
	baseBytes := []byte("{\"local\":true,\"model\":\"personal\"}\n")
	if err := os.WriteFile(targetPath, baseBytes, 0o600); err != nil {
		t.Fatalf("write base: %v", err)
	}

	teamContent := []byte(`{"model":"team-v1"}`)
	rev := harnesssync.BundleRevision{
		ID:       "0193ac10-1111-7abc-8def-0123456789ab",
		Revision: 1,
		Artifacts: []harnesssync.Artifact{{
			ID:          "codex-settings",
			Kind:        harnesssync.ArtifactProfile,
			Scope:       "team",
			TargetPath:  ".codex/settings.json",
			MixedConfig: true,
			ManagedKeys: []string{"model"},
			Files:       []harnesssync.ArtifactFile{{Path: "settings.json", Mode: 0o600, Content: teamContent}},
		}},
	}
	if err := harnesssync.SealBundle(&rev); err != nil {
		t.Fatalf("seal bundle: %v", err)
	}

	wire := control.HarnessBundleRevision{
		RevisionID:     rev.ID,
		Revision:       rev.Revision,
		ManifestSHA256: rev.ManifestSHA256,
		Artifacts: []control.HarnessBundleArtifact{{
			ID:            rev.Artifacts[0].ID,
			Kind:          string(rev.Artifacts[0].Kind),
			Scope:         rev.Artifacts[0].Scope,
			TargetPath:    rev.Artifacts[0].TargetPath,
			MixedConfig:   true,
			ManagedKeys:   []string{"model"},
			ContentSHA256: rev.Artifacts[0].ContentSHA256,
			Files: []control.HarnessBundleFile{{
				Path:          "settings.json",
				Mode:          0o600,
				ContentBase64: base64.StdEncoding.EncodeToString(teamContent),
			}},
		}},
	}
	if err := cacheBundle(ctx, rt.store, &control.HarnessBundleResponse{Bundle: &wire}); err != nil {
		t.Fatalf("cache bundle: %v", err)
	}

	engine, err := harnessEngine(ctx, rt.store, rt.enrollment, utcNow)
	if err != nil {
		t.Fatalf("harnessEngine: %v", err)
	}
	plan, err := engine.Plan(rev, harnesssync.NewManagedState())
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	var mp *harnesssync.MergeProposal
	for _, action := range plan.Actions {
		if action.Action == harnesssync.ActionMergeRequired && action.Merge != nil {
			mp = action.Merge
			break
		}
	}
	if mp == nil {
		t.Fatal("expected merge_required proposal")
	}

	proposalID := "prop-" + mp.ContentSHA256[:12]
	previewSHA := previewSHA256([]string{
		mp.ArtifactID,
		mp.TargetPath,
		mp.ContentSHA256,
		mp.BaseContentSHA256,
		mp.UnifiedDiff,
		string(mp.ManagedPatch),
	})
	if err := rt.store.SaveProposal(ctx, state.Proposal{
		ProposalID:        proposalID,
		ArtifactID:        mp.ArtifactID,
		TargetPath:        mp.TargetPath,
		BundleRevisionID:  mp.BundleRevisionID,
		ManifestSHA256:    mp.ManifestSHA256,
		ContentSHA256:     mp.ContentSHA256,
		BaseContentSHA256: mp.BaseContentSHA256,
		UnifiedDiff:       mp.UnifiedDiff,
		ManagedKeys:       mp.ManagedKeys,
		ManagedPatch:      mp.ManagedPatch,
		PreviewSHA256:     previewSHA,
		State:             "consented",
	}); err != nil {
		t.Fatalf("save proposal: %v", err)
	}

	return &mergeApplyFixture{
		runtime:    rt,
		proposalID: proposalID,
		previewSHA: previewSHA,
		targetPath: targetPath,
		baseBytes:  baseBytes,
		dataDir:    dataDir,
	}
}

// P2-3: Two concurrent live applyMerge invocations on the same proposal MUST
// enforce atomic exclusive local ownership: invocation B receives
// ErrMergeApplyInFlight immediately without overwriting A's durable attempt_id
// and without calling Control's admit or release endpoints.
func TestApplyMergeConcurrentInvocationCannotOverwriteOrReleaseOwnerAttempt(t *testing.T) {
	var (
		mu             sync.Mutex
		admitAttempts  []string
		releaseCalls   int
		appliedAttempt string
		admitEntered   = make(chan struct{})
		releaseAdmit   = make(chan struct{})
		admitOnce      sync.Once
		releaseOnce    sync.Once
	)
	const rendezvousTimeout = 5 * time.Second
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(releaseAdmit) })
	})

	var fixture *mergeApplyFixture
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		nowStr := time.Now().UTC().Format(time.RFC3339Nano)
		attempt := r.URL.Query().Get("attempt_id")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/harness/merge-proposals/"):
			mu.Lock()
			admitAttempts = append(admitAttempts, attempt)
			mu.Unlock()
			admitOnce.Do(func() { close(admitEntered) })
			select {
			case <-releaseAdmit:
			case <-r.Context().Done():
				w.WriteHeader(http.StatusRequestTimeout)
				return
			case <-time.After(rendezvousTimeout):
				w.WriteHeader(http.StatusGatewayTimeout)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version": "symmetry.v2.harness_merge_proposal_ack",
				"proposal_id":    fixture.proposalID,
				"artifact_id":    "codex-settings",
				"state":          "consented",
				"preview_sha256": fixture.previewSHA,
				"updated_at":     nowStr,
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/release-admission"):
			mu.Lock()
			releaseCalls++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version": "symmetry.v2.harness_merge_proposal_ack",
				"proposal_id":    fixture.proposalID,
				"artifact_id":    "codex-settings",
				"state":          "consented",
				"preview_sha256": fixture.previewSHA,
				"updated_at":     nowStr,
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/applied"):
			mu.Lock()
			appliedAttempt = attempt
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version": "symmetry.v2.harness_merge_proposal_ack",
				"proposal_id":    fixture.proposalID,
				"artifact_id":    "codex-settings",
				"state":          "applied",
				"preview_sha256": fixture.previewSHA,
				"updated_at":     nowStr,
			})
		default:
			t.Logf("unexpected request: %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	fixture = setupMergeApplyFixture(t, server)
	ctx := context.Background()

	var errA error
	var bufA bytes.Buffer
	doneA := make(chan struct{})
	go func() {
		defer close(doneA)
		errA = applyMerge(ctx, fixture.runtime, fixture.proposalID, &bufA)
	}()

	// Wait until invocation A has acquired exclusive local ownership and is
	// mid-flight on Control's admit endpoint.
	select {
	case <-admitEntered:
	case <-time.After(rendezvousTimeout):
		t.Fatal("timed out waiting for invocation A to enter Control admit")
	}

	// Record A's durable attempt_id while A is in flight.
	intentBeforeB, err := fixture.runtime.store.MergeApplyIntentFor(ctx, fixture.proposalID)
	if err != nil || intentBeforeB == nil || !intentBeforeB.InFlight || intentBeforeB.AttemptID == "" {
		t.Fatalf("expected live in-flight intent for A, got %+v err=%v", intentBeforeB, err)
	}

	// Invocation B arrives concurrently (even if the file changed under B or
	// not): B MUST immediately fail with ErrMergeApplyInFlight, MUST NOT
	// overwrite A's attempt_id, and MUST NOT call Control release/admit.
	var bufB bytes.Buffer
	errB := applyMerge(ctx, fixture.runtime, fixture.proposalID, &bufB)
	if !errors.Is(errB, state.ErrMergeApplyInFlight) {
		t.Fatalf("concurrent invocation B err = %v, want ErrMergeApplyInFlight", errB)
	}

	intentAfterB, err := fixture.runtime.store.MergeApplyIntentFor(ctx, fixture.proposalID)
	if err != nil || intentAfterB == nil || intentAfterB.AttemptID != intentBeforeB.AttemptID || !intentAfterB.InFlight {
		t.Fatalf("invocation B corrupted owner A's durable intent: before=%+v after=%+v err=%v", intentBeforeB, intentAfterB, err)
	}

	// Unblock A so it finishes applying and acking with its exact attempt_id.
	releaseOnce.Do(func() { close(releaseAdmit) })
	select {
	case <-doneA:
	case <-time.After(rendezvousTimeout):
		t.Fatal("timed out waiting for owner invocation A to finish")
	}
	if errA != nil {
		t.Fatalf("owner A failed: %v", errA)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(admitAttempts) != 1 || admitAttempts[0] != intentBeforeB.AttemptID {
		t.Fatalf("admitAttempts = %v, want single owner attempt %q", admitAttempts, intentBeforeB.AttemptID)
	}
	if releaseCalls != 0 {
		t.Fatalf("concurrent invocation B unexpectedly called release-admission %d times", releaseCalls)
	}
	if appliedAttempt != intentBeforeB.AttemptID {
		t.Fatalf("appliedAttempt = %q, want %q", appliedAttempt, intentBeforeB.AttemptID)
	}
}

// P2-3: Cold-start recovery after a lost Control admit ACK + concurrent base
// file change MUST recover the persisted attempt_id and cleanly release Control
// admission with that exact attempt_id.
func TestApplyMergeColdStartRecoveryLostAckPlusBaseChangeReleasesPersistedAttempt(t *testing.T) {
	var (
		admitCount      atomic.Int32
		admittedAttempt string
		releasedAttempt string
		mu              sync.Mutex
	)

	var fixture *mergeApplyFixture
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		nowStr := time.Now().UTC().Format(time.RFC3339Nano)
		attempt := r.URL.Query().Get("attempt_id")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/harness/merge-proposals/"):
			if admitCount.Add(1) == 1 {
				// Simulate Control committing admission, then losing the HTTP response (502).
				mu.Lock()
				admittedAttempt = attempt
				mu.Unlock()
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`{"error":"bad_gateway"}`))
				return
			}
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"error":"merge_proposal_apply_in_flight"}`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/release-admission"):
			mu.Lock()
			releasedAttempt = attempt
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version": "symmetry.v2.harness_merge_proposal_ack",
				"proposal_id":    fixture.proposalID,
				"artifact_id":    "codex-settings",
				"state":          "consented",
				"preview_sha256": fixture.previewSHA,
				"updated_at":     nowStr,
			})
		default:
			t.Logf("unexpected request: %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	fixture = setupMergeApplyFixture(t, server)
	ctx := context.Background()

	// Step 1: First invocation gets a lost ACK (502) after Control reserved
	// admittedAttempt.
	var buf1 bytes.Buffer
	if err := applyMerge(ctx, fixture.runtime, fixture.proposalID, &buf1); err == nil {
		t.Fatal("expected 502 error on lost admit ACK")
	}

	// Simulate an external editor changing the target file BEFORE cold-start recovery.
	if err := os.WriteFile(fixture.targetPath, []byte("{\"local\":true,\"model\":\"edited-externally\"}\n"), 0o600); err != nil {
		t.Fatalf("mutate target file: %v", err)
	}
	sum := sha256.Sum256([]byte("{\"local\":true,\"model\":\"edited-externally\"}\n"))
	_ = hex.EncodeToString(sum[:])

	// Step 2: Cold-start recovery (previous invocation exited cleanly, or even
	// if we open a fresh store/runtime) reads the persisted attempt_id, detects
	// base divergence before local write, and releases Control admission with
	// the EXACT persisted attempt_id.
	var buf2 bytes.Buffer
	err2 := applyMerge(ctx, fixture.runtime, fixture.proposalID, &buf2)
	if !errors.Is(err2, harnesssync.ErrStaleMergeProposal) {
		t.Fatalf("cold-start recovery err = %v, want ErrStaleMergeProposal", err2)
	}

	mu.Lock()
	defer mu.Unlock()
	if admittedAttempt == "" || releasedAttempt != admittedAttempt {
		t.Fatalf("releasedAttempt = %q, want persisted admittedAttempt %q", releasedAttempt, admittedAttempt)
	}
	intent, err := fixture.runtime.store.MergeApplyIntentFor(ctx, fixture.proposalID)
	if err != nil || intent == nil || intent.Outcome != "released" || intent.InFlight {
		t.Fatalf("post-release intent = %+v err=%v, want outcome=released in_flight=false", intent, err)
	}
}

// P2-3: Running applyMerge on preview A while Control reports `pending` (no
// admission granted) MUST mark the local intent released immediately so a
// replacement preview B under the SAME proposal ID succeeds without being
// blocked as merge_proposal_apply_in_flight.
func TestApplyMergePendingPreviewADoesNotBlockReplacementPreviewB(t *testing.T) {
	var (
		mu          sync.Mutex
		activeSHA   string
		activeState = "pending"
		appliedSHA  string
	)

	var fixture *mergeApplyFixture
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		nowStr := time.Now().UTC().Format(time.RFC3339Nano)
		mu.Lock()
		curSHA := activeSHA
		curState := activeState
		mu.Unlock()
		reqSHA := r.URL.Query().Get("proposal_sha256")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/harness/merge-proposals/"):
			if reqSHA != curSHA {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`{"error":"merge_proposal_preview_mismatch"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version": "symmetry.v2.harness_merge_proposal_ack",
				"proposal_id":    fixture.proposalID,
				"artifact_id":    "codex-settings",
				"state":          curState,
				"preview_sha256": curSHA,
				"updated_at":     nowStr,
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/applied"):
			mu.Lock()
			appliedSHA = reqSHA
			activeState = "applied"
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version": "symmetry.v2.harness_merge_proposal_ack",
				"proposal_id":    fixture.proposalID,
				"artifact_id":    "codex-settings",
				"state":          "applied",
				"preview_sha256": reqSHA,
				"updated_at":     nowStr,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	fixture = setupMergeApplyFixture(t, server)
	ctx := context.Background()
	mu.Lock()
	activeSHA = fixture.previewSHA
	mu.Unlock()

	// Step 1: Apply preview A while Control reports `pending` (no admission).
	var bufA bytes.Buffer
	errA := applyMerge(ctx, fixture.runtime, fixture.proposalID, &bufA)
	if errA == nil || !strings.Contains(errA.Error(), "pending") {
		t.Fatalf("pending apply err = %v, want pending consent error", errA)
	}
	intentA, err := fixture.runtime.store.MergeApplyIntentFor(ctx, fixture.proposalID)
	if err != nil || intentA == nil || intentA.Outcome != "released" || intentA.InFlight {
		t.Fatalf("after proven non-admission, intent = %+v err=%v, want outcome=released in_flight=false", intentA, err)
	}

	// Step 2: Edit local file and replace proposal with consented preview B
	// under the SAME proposal ID.
	previewB := replaceProposalWithNewBase(t, fixture, []byte("{\"local\":true,\"extra\":2,\"model\":\"personal-v2\"}\n"))
	mu.Lock()
	activeSHA = previewB
	activeState = "consented"
	mu.Unlock()

	// Step 3: Apply preview B MUST succeed cleanly.
	var bufB bytes.Buffer
	if err := applyMerge(ctx, fixture.runtime, fixture.proposalID, &bufB); err != nil {
		t.Fatalf("replacement preview B apply failed: %v", err)
	}
	mu.Lock()
	gotApplied := appliedSHA
	mu.Unlock()
	if gotApplied != previewB {
		t.Fatalf("appliedSHA = %q, want previewB %q", gotApplied, previewB)
	}
}

// P2-3: If the daemon crashed AFTER remote release (or after Control replaced
// preview A with preview B) BEFORE the local SQLite row was marked `released`,
// applying replacement preview B MUST reconcile via authoritative Control
// readback, clear the stale local journal, and apply preview B cleanly.
func TestApplyMergeCrashAfterRemoteReleaseReconcilesReplacementPreviewB(t *testing.T) {
	var (
		mu          sync.Mutex
		activeSHA   string
		activeState = "consented"
		readbackHit atomic.Int32
		appliedSHA  string
	)

	var fixture *mergeApplyFixture
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		nowStr := time.Now().UTC().Format(time.RFC3339Nano)
		mu.Lock()
		curSHA := activeSHA
		curState := activeState
		mu.Unlock()
		reqSHA := r.URL.Query().Get("proposal_sha256")
		admitFlag := r.URL.Query().Get("admit")
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/harness/merge-proposals/"):
			if admitFlag == "false" {
				readbackHit.Add(1)
			}
			if reqSHA != curSHA {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`{"error":"merge_proposal_preview_mismatch"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version": "symmetry.v2.harness_merge_proposal_ack",
				"proposal_id":    fixture.proposalID,
				"artifact_id":    "codex-settings",
				"state":          curState,
				"preview_sha256": curSHA,
				"updated_at":     nowStr,
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/applied"):
			mu.Lock()
			appliedSHA = reqSHA
			activeState = "applied"
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version": "symmetry.v2.harness_merge_proposal_ack",
				"proposal_id":    fixture.proposalID,
				"artifact_id":    "codex-settings",
				"state":          "applied",
				"preview_sha256": reqSHA,
				"updated_at":     nowStr,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	fixture = setupMergeApplyFixture(t, server)
	ctx := context.Background()

	// Seed a stale un-released local journal row for preview A (simulating a
	// crash after remote release/replacement BEFORE local update to `released`,
	// with in_flight=1 left behind by a dead process whose PID could even be
	// reused by an unrelated process like our own PID).
	staleOwner := "999999-dead:stale-incarnation"
	if _, _, err := fixture.runtime.store.AcquireMergeApplyIntent(ctx, state.MergeApplyIntent{
		ProposalID:       fixture.proposalID,
		PreviewSHA256:    fixture.previewSHA,
		AttemptID:        "attempt-stale-A",
		BundleRevisionID: "0193ac10-1111-7abc-8def-0123456789ab",
		ArtifactID:       "codex-settings",
		TargetPath:       ".codex/settings.json",
		UpdatedAt:        utcNow(),
	}, staleOwner, func(string) bool { return false }); err != nil {
		t.Fatalf("seed stale preview A intent: %v", err)
	}

	// Replace proposal with consented preview B under the same proposal ID.
	previewB := replaceProposalWithNewBase(t, fixture, []byte("{\"local\":true,\"reconciled\":true,\"model\":\"personal-v3\"}\n"))
	mu.Lock()
	activeSHA = previewB
	activeState = "consented"
	mu.Unlock()

	var buf bytes.Buffer
	if err := applyMerge(ctx, fixture.runtime, fixture.proposalID, &buf); err != nil {
		t.Fatalf("reconcile + apply preview B failed: %v", err)
	}
	if readbackHit.Load() == 0 {
		t.Fatal("expected authoritative Control readback (admit=false) before clearing stale preview A journal")
	}
	mu.Lock()
	gotApplied := appliedSHA
	mu.Unlock()
	if gotApplied != previewB {
		t.Fatalf("appliedSHA = %q, want previewB %q", gotApplied, previewB)
	}
}

// P2-R7-2: Cross-process OS lock enforcement and kernel-automatic release on
// process exit/crash, with ZERO PID-reuse blocking. A child process acquires
// the OS lock for proposal P; while alive, the parent receives
// ErrMergeApplyInFlight. Once the child exits, the OS releases the lock and
// recovery succeeds even if SQLite still records a live-looking PID in owner_id.
func TestMergeApplyOSLockCrossProcessExclusionAndExitRecovery(t *testing.T) {
	if os.Getenv("SYMMETRY_OS_LOCK_HELPER") == "1" {
		dbPath := os.Getenv("SYMMETRY_OS_LOCK_DB")
		proposalID := os.Getenv("SYMMETRY_OS_LOCK_PROPOSAL")
		readyFile := os.Getenv("SYMMETRY_OS_LOCK_READY")
		lock, err := acquireMergeApplyOSLock(dbPath, proposalID)
		if err != nil {
			os.Exit(2)
		}
		if err := os.WriteFile(readyFile, []byte("locked"), 0o600); err != nil {
			lock.Release()
			os.Exit(3)
		}
		// Hold the OS lock until killed/stdin closed (simulating crash on exit
		// without calling Release when killed, or normal exit).
		_, _ = os.Stdin.Read(make([]byte, 1))
		os.Exit(0)
	}

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "state.db")
	readyFile := filepath.Join(tmpDir, "ready")
	proposalID := "prop-cross-proc-lock"

	cmd := exec.Command(os.Args[0], "-test.run=^TestMergeApplyOSLockCrossProcessExclusionAndExitRecovery$")
	cmd.Env = append(os.Environ(),
		"SYMMETRY_OS_LOCK_HELPER=1",
		"SYMMETRY_OS_LOCK_DB="+dbPath,
		"SYMMETRY_OS_LOCK_PROPOSAL="+proposalID,
		"SYMMETRY_OS_LOCK_READY="+readyFile,
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start lock helper: %v", err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	})

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(readyFile); err == nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, err := os.Stat(readyFile); err != nil {
		t.Fatalf("lock helper did not signal ready: %v", err)
	}

	// While the helper process is alive holding the OS lock, parent MUST fail
	// closed with ErrMergeApplyInFlight.
	if _, err := acquireMergeApplyOSLock(dbPath, proposalID); !errors.Is(err, state.ErrMergeApplyInFlight) {
		t.Fatalf("acquire while cross-process holder live = %v, want ErrMergeApplyInFlight", err)
	}

	// Kill the helper abruptly WITHOUT calling lock.Release() so the OS kernel
	// itself must release the file lock on process exit.
	if err := cmd.Process.Kill(); err != nil {
		t.Fatalf("kill helper: %v", err)
	}
	_ = cmd.Wait()

	// Parent MUST immediately acquire the OS lock after kernel release.
	recovered, err := acquireMergeApplyOSLock(dbPath, proposalID)
	if err != nil {
		t.Fatalf("acquire after helper crash failed: %v", err)
	}
	recovered.Release()
}

// P2-R7-1: releaseWriter and replayWorktreeReleases MUST retry purging stale
// launch run-env directories after stop proof so no orphaned launch dir remains.
func TestReleaseWriterPurgesStaleLaunchRunEnv(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		ack := worktreeAck()
		ack["state"] = "unclaimed"
		ack["owner_run_id"] = nil
		ack["owner_session_id"] = nil
		_ = json.NewEncoder(w).Encode(ack)
	}))
	defer server.Close()

	dataDir := t.TempDir()
	t.Setenv("SYMMETRY_DATA_DIR", dataDir)
	rt := newTestRuntime(t, server, "sym_instance_token_1234567890")
	ctx := context.Background()

	const launchID = "launch-stale-purge-1"
	staleDir := filepath.Join(dataDir, "run-env", rt.enrollment.Scope(), testRunID, "instance_local", launchID, "pi")
	if err := os.MkdirAll(staleDir, 0o700); err != nil {
		t.Fatalf("mkdir stale run-env: %v", err)
	}
	if err := os.WriteFile(filepath.Join(staleDir, "settings.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatalf("write stale file: %v", err)
	}

	if err := rt.store.RecordWorktreeRelease(ctx, state.WorktreeRelease{
		WorktreeID:     testWorktreeID,
		OwnerRunID:     testRunID,
		OwnerSessionID: "session-1",
		LaunchID:       launchID,
		ReceiptID:      "receipt-stale-1",
		ClaimID:        testInstanceID,
		Generation:     1,
		RuntimeEpoch:   2,
		OSMechanism:    "windows_job_object",
		Pid:            42,
		ProvenAt:       utcNow(),
	}); err != nil {
		t.Fatalf("record stop receipt: %v", err)
	}

	if _, err := releaseWriter(ctx, rt, testWorktreeID, testRunID, "session-1"); err != nil {
		t.Fatalf("releaseWriter: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(staleDir)); !os.IsNotExist(err) {
		t.Fatalf("stale launch run-env dir survived releaseWriter: err=%v", err)
	}
}

// P2-R7-1: local run-env purge MUST run independently of Control release
// network success (500/409), and heartbeatOnce MUST automatically replay
// pending releases + local run-env cleanup when Control recovers.
func TestReleasePurgesLocalRunEnvEvenWhenControlFailsAndHeartbeatReplays(t *testing.T) {
	var releaseStatus int32 = http.StatusInternalServerError
	var releaseCalls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/release"):
			atomic.AddInt32(&releaseCalls, 1)
			code := int(atomic.LoadInt32(&releaseStatus))
			if code != http.StatusOK {
				w.WriteHeader(code)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": "release_failed"})
				return
			}
			ack := worktreeAck()
			ack["state"] = "unclaimed"
			ack["owner_run_id"] = nil
			ack["owner_session_id"] = nil
			_ = json.NewEncoder(w).Encode(ack)
		case strings.HasSuffix(r.URL.Path, "/heartbeat"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version":       "symmetry.v2.worktree_heartbeat_ack",
				"instance_id":          testInstanceID,
				"accepted_at":          utcNow().Format(time.RFC3339),
				"registered_worktrees": 0,
				"bundle":               nil,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	dataDir := t.TempDir()
	t.Setenv("SYMMETRY_DATA_DIR", dataDir)
	rt := newTestRuntime(t, server, "sym_instance_token_1234567890")
	ctx := context.Background()

	const launchID = "launch-network-fail-1"
	staleDir := filepath.Join(dataDir, "run-env", rt.enrollment.Scope(), testRunID, "instance_local", launchID, "pi")
	if err := os.MkdirAll(staleDir, 0o700); err != nil {
		t.Fatalf("mkdir stale run-env: %v", err)
	}
	if err := os.WriteFile(filepath.Join(staleDir, "auth.json"), []byte(`{"legacy":"secret"}`), 0o600); err != nil {
		t.Fatalf("write stale auth file: %v", err)
	}

	if err := rt.store.RecordWorktreeRelease(ctx, state.WorktreeRelease{
		WorktreeID:     testWorktreeID,
		OwnerRunID:     testRunID,
		OwnerSessionID: "session-1",
		LaunchID:       launchID,
		ReceiptID:      "receipt-netfail-1",
		ClaimID:        testInstanceID,
		Generation:     1,
		RuntimeEpoch:   2,
		OSMechanism:    "windows_job_object",
		Pid:            42,
		ProvenAt:       utcNow(),
	}); err != nil {
		t.Fatalf("record stop receipt: %v", err)
	}

	// 1. Control returns 500: releaseWriter MUST return an error AND still purge
	// the local run-env directory immediately based on the matching stop proof.
	if _, err := releaseWriter(ctx, rt, testWorktreeID, testRunID, "session-1"); err == nil {
		t.Fatal("releaseWriter unexpectedly succeeded on HTTP 500")
	}
	if _, err := os.Stat(filepath.Dir(staleDir)); !os.IsNotExist(err) {
		t.Fatalf("local run-env survived releaseWriter 500 failure: err=%v", err)
	}

	// 2. Simulate a leftover run-env file (e.g. crash between stop proof and
	// purge) while Control rejects with 409: heartbeatOnce MUST purge locally
	// even though Control rejects release, leaving receipt pending for replay.
	if err := os.MkdirAll(staleDir, 0o700); err != nil {
		t.Fatalf("re-create stale run-env: %v", err)
	}
	if err := os.WriteFile(filepath.Join(staleDir, "settings.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatalf("write stale settings: %v", err)
	}
	atomic.StoreInt32(&releaseStatus, http.StatusConflict)
	if _, _, err := heartbeatOnce(ctx, rt); err != nil {
		t.Fatalf("heartbeatOnce under 409 release: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(staleDir)); !os.IsNotExist(err) {
		t.Fatalf("local run-env survived heartbeatOnce replay under 409: err=%v", err)
	}
	pending, err := rt.store.PendingWorktreeReleases(ctx)
	if err != nil || len(pending) != 1 {
		t.Fatalf("expected 1 still-pending release after 409, got %d err=%v", len(pending), err)
	}

	// 3. Once Control returns 200, heartbeatOnce settles the pending release.
	atomic.StoreInt32(&releaseStatus, http.StatusOK)
	if _, _, err := heartbeatOnce(ctx, rt); err != nil {
		t.Fatalf("heartbeatOnce recovery: %v", err)
	}
	pending, err = rt.store.PendingWorktreeReleases(ctx)
	if err != nil || len(pending) != 0 {
		t.Fatalf("expected 0 pending releases after heartbeatOnce recovery, got %d err=%v", len(pending), err)
	}
	if atomic.LoadInt32(&releaseCalls) < 3 {
		t.Fatalf("expected >= 3 release attempts across failure + heartbeat replay, got %d", atomic.LoadInt32(&releaseCalls))
	}
}

func replaceProposalWithNewBase(t *testing.T, fixture *mergeApplyFixture, newBase []byte) string {
	t.Helper()
	ctx := context.Background()
	if err := os.WriteFile(fixture.targetPath, newBase, 0o600); err != nil {
		t.Fatalf("write new base: %v", err)
	}
	rev, _, err := cachedRevision(ctx, fixture.runtime.store)
	if err != nil {
		t.Fatalf("cachedRevision: %v", err)
	}
	engine, err := harnessEngine(ctx, fixture.runtime.store, fixture.runtime.enrollment, utcNow)
	if err != nil {
		t.Fatalf("harnessEngine: %v", err)
	}
	plan, err := engine.Plan(rev, harnesssync.NewManagedState())
	if err != nil {
		t.Fatalf("plan preview B: %v", err)
	}
	var mp *harnesssync.MergeProposal
	for _, action := range plan.Actions {
		if action.Action == harnesssync.ActionMergeRequired && action.Merge != nil {
			mp = action.Merge
			break
		}
	}
	if mp == nil {
		t.Fatal("expected merge_required proposal for preview B")
	}
	previewB := previewSHA256([]string{
		mp.ArtifactID,
		mp.TargetPath,
		mp.ContentSHA256,
		mp.BaseContentSHA256,
		mp.UnifiedDiff,
		string(mp.ManagedPatch),
	})
	if err := fixture.runtime.store.SaveProposal(ctx, state.Proposal{
		ProposalID:        fixture.proposalID,
		ArtifactID:        mp.ArtifactID,
		TargetPath:        mp.TargetPath,
		BundleRevisionID:  mp.BundleRevisionID,
		ManifestSHA256:    mp.ManifestSHA256,
		ContentSHA256:     mp.ContentSHA256,
		BaseContentSHA256: mp.BaseContentSHA256,
		UnifiedDiff:       mp.UnifiedDiff,
		ManagedKeys:       mp.ManagedKeys,
		ManagedPatch:      mp.ManagedPatch,
		PreviewSHA256:     previewB,
		State:             "consented",
	}); err != nil {
		t.Fatalf("save preview B proposal: %v", err)
	}
	return previewB
}

// Keep unused imports check satisfied if refactored.
var (
	_ = egress.New
	_ = scrubber.NewRegistry
)
