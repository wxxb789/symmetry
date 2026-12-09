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
	)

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
			<-releaseAdmit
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
	<-admitEntered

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
	close(releaseAdmit)
	<-doneA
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

// Keep unused imports check satisfied if refactored.
var (
	_ = egress.New
	_ = scrubber.NewRegistry
)
