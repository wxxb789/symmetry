package state

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func testWorktree(id, gitDirFSID, toplevelFSID string) Worktree {
	return Worktree{
		WorktreeID:       id,
		GitDirFSID:       gitDirFSID,
		ToplevelFSID:     toplevelFSID,
		GitCommonDirFSID: gitDirFSID,
		Toplevel:         "/repo/" + id,
		GitDir:           "/repo/" + id + "/.git",
		DisplayPath:      "/repo/" + id,
	}
}

func TestWorktreeRegistrationKeepsPhysicalIdentityUnique(t *testing.T) {
	store, _ := openStore(t)
	ctx := context.Background()

	worktree := testWorktree("wt-a", "dev:1", "ino:2")
	if err := store.RegisterWorktree(ctx, worktree); err != nil {
		t.Fatalf("register: %v", err)
	}
	worktree.DisplayPath = "/repo/renamed"
	if err := store.RegisterWorktree(ctx, worktree); err != nil {
		t.Fatalf("re-register: %v", err)
	}

	worktrees, err := store.Worktrees(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(worktrees) != 1 {
		t.Fatalf("worktrees = %d, want 1", len(worktrees))
	}
	if worktrees[0].DisplayPath != "/repo/renamed" {
		t.Fatalf("display path not refreshed: %+v", worktrees[0])
	}

	conflicting := testWorktree("wt-b", "dev:1", "ino:2")
	if err := store.RegisterWorktree(ctx, conflicting); err == nil {
		t.Fatal("same filesystem identity registered under a second worktree id")
	}
}

func TestWorktreeRegistrationRejectsIncompleteIdentity(t *testing.T) {
	store, _ := openStore(t)
	ctx := context.Background()

	for _, worktree := range []Worktree{
		{WorktreeID: "wt-a", ToplevelFSID: "ino"},
		{WorktreeID: "wt-a", GitDirFSID: "dev"},
		{GitDirFSID: "dev", ToplevelFSID: "ino"},
	} {
		if err := store.RegisterWorktree(ctx, worktree); err == nil {
			t.Fatalf("incomplete worktree accepted: %+v", worktree)
		}
	}
}

func TestWorktreeLockExcludesASecondWriter(t *testing.T) {
	store, _ := openStore(t)
	ctx := context.Background()

	first := WorktreeLock{WorktreeID: "wt-a", OwnerRunID: "run-1", OwnerSessionID: "session-1"}
	if err := store.AcquireWorktreeLock(ctx, first); err != nil {
		t.Fatalf("acquire first: %v", err)
	}

	second := WorktreeLock{WorktreeID: "wt-a", OwnerRunID: "run-2", OwnerSessionID: "session-2"}
	err := store.AcquireWorktreeLock(ctx, second)
	if !errors.Is(err, ErrWorktreeClaimed) {
		t.Fatalf("second writer error = %v, want ErrWorktreeClaimed", err)
	}

	lock, found, err := store.WorktreeLockFor(ctx, "wt-a")
	if err != nil || !found {
		t.Fatalf("lock lookup: found=%v err=%v", found, err)
	}
	if lock.OwnerRunID != "run-1" || lock.OwnerSessionID != "session-1" {
		t.Fatalf("lock owner changed: %+v", lock)
	}
}

func TestWorktreeLockAllowsSameOwnerContinuation(t *testing.T) {
	store, _ := openStore(t)
	ctx := context.Background()

	lock := WorktreeLock{WorktreeID: "wt-a", OwnerRunID: "run-1", OwnerSessionID: "session-1"}
	if err := store.AcquireWorktreeLock(ctx, lock); err != nil {
		t.Fatalf("acquire: %v", err)
	}
	for range 3 {
		if err := store.AcquireWorktreeLock(ctx, lock); err != nil {
			t.Fatalf("retain: %v", err)
		}
	}

	locks, err := store.WorktreeLocks(ctx)
	if err != nil {
		t.Fatalf("list locks: %v", err)
	}
	if len(locks) != 1 || locks[0].OwnerRunID != "run-1" {
		t.Fatalf("locks = %+v", locks)
	}
}

func TestWorktreeReleaseRequiresStopProofAndSameOwner(t *testing.T) {
	store, _ := openStore(t)
	ctx := context.Background()

	lock := WorktreeLock{WorktreeID: "wt-a", OwnerRunID: "run-1", OwnerSessionID: "session-1"}
	if err := store.AcquireWorktreeLock(ctx, lock); err != nil {
		t.Fatalf("acquire: %v", err)
	}

	if err := store.ReleaseWorktreeLock(ctx, "wt-a", "run-1", "session-1", false); !errors.Is(err, ErrWorktreeStopProofRequired) {
		t.Fatalf("release without proof error = %v", err)
	}
	if _, found, _ := store.WorktreeLockFor(ctx, "wt-a"); !found {
		t.Fatal("claim was released by turn completion")
	}

	if err := store.ReleaseWorktreeLock(ctx, "wt-a", "run-2", "session-2", true); !errors.Is(err, ErrWorktreeLockOwner) {
		t.Fatalf("foreign release error = %v", err)
	}
	if _, found, _ := store.WorktreeLockFor(ctx, "wt-a"); !found {
		t.Fatal("claim was released by a foreign run")
	}

	if err := store.ReleaseWorktreeLock(ctx, "wt-a", "run-1", "session-1", true); err != nil {
		t.Fatalf("same-owner release: %v", err)
	}
	if _, found, _ := store.WorktreeLockFor(ctx, "wt-a"); found {
		t.Fatal("claim survived a same-owner WaitStopped release")
	}
}

func TestWorktreeLockRejectsIncompleteOwner(t *testing.T) {
	store, _ := openStore(t)
	ctx := context.Background()

	for _, lock := range []WorktreeLock{
		{OwnerRunID: "run", OwnerSessionID: "session"},
		{WorktreeID: "wt", OwnerSessionID: "session"},
		{WorktreeID: "wt", OwnerRunID: "run"},
	} {
		if err := store.AcquireWorktreeLock(ctx, lock); err == nil {
			t.Fatalf("incomplete owner accepted: %+v", lock)
		}
	}
}

func TestHarnessBundleAndStateRoundTrip(t *testing.T) {
	store, _ := openStore(t)
	ctx := context.Background()

	fetched := time.Now().UTC().Truncate(time.Second)
	bundle := HarnessBundle{
		RevisionID:       "11111111-1111-1111-1111-111111111111",
		Revision:         4,
		ManifestSHA256:   "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		GitCommitOID:     "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		ApprovedByUserID: "22222222-2222-2222-2222-222222222222",
		ApprovedAt:       fetched,
		Artifacts:        []byte(`[{"id":"skill-a"}]`),
		FetchedAt:        fetched,
	}
	if err := store.SaveHarnessBundle(ctx, bundle); err != nil {
		t.Fatalf("save bundle: %v", err)
	}
	loaded, err := store.HarnessBundle(ctx)
	if err != nil || loaded == nil {
		t.Fatalf("load bundle: %v %v", loaded, err)
	}
	if loaded.RevisionID != bundle.RevisionID || loaded.Revision != bundle.Revision || loaded.ManifestSHA256 != bundle.ManifestSHA256 {
		t.Fatalf("bundle roundtrip: %+v", loaded)
	}
	if string(loaded.Artifacts) != string(bundle.Artifacts) {
		t.Fatalf("artifacts roundtrip: %s", loaded.Artifacts)
	}

	stateBytes, _ := json.Marshal(map[string]any{"entries": map[string]any{}})
	harness := HarnessState{
		Scope:          "default",
		RevisionID:     bundle.RevisionID,
		Revision:       bundle.Revision,
		ManifestSHA256: bundle.ManifestSHA256,
		State:          stateBytes,
	}
	if err := store.SaveHarnessState(ctx, harness); err != nil {
		t.Fatalf("save state: %v", err)
	}
	loadedState, err := store.HarnessStateFor(ctx, "default")
	if err != nil || loadedState == nil {
		t.Fatalf("load state: %v %v", loadedState, err)
	}
	if string(loadedState.State) != string(stateBytes) || loadedState.RevisionID != bundle.RevisionID {
		t.Fatalf("state roundtrip: %+v", loadedState)
	}
}

func TestHarnessBundleRejectsIdentityWithoutDigest(t *testing.T) {
	store, _ := openStore(t)
	ctx := context.Background()

	if err := store.SaveHarnessBundle(ctx, HarnessBundle{RevisionID: "rev"}); err == nil {
		t.Fatal("bundle without a manifest digest was accepted")
	}
	if bundle, err := store.HarnessBundle(ctx); err != nil || bundle != nil {
		t.Fatalf("empty cache: %+v %v", bundle, err)
	}
}

func TestApprovalsReplaceExactly(t *testing.T) {
	store, _ := openStore(t)
	ctx := context.Background()

	approvals := []Approval{
		{ArtifactID: "skill-a", ContentSHA256: "aaa", ApprovedByUserID: "user-1", ApprovedAt: time.Now().UTC()},
		{ArtifactID: "mcp-a", ContentSHA256: "bbb", ApprovedByUserID: "user-1", ApprovedAt: time.Now().UTC()},
	}
	if err := store.ReplaceApprovals(ctx, approvals); err != nil {
		t.Fatalf("replace: %v", err)
	}
	loaded, err := store.Approvals(ctx)
	if err != nil || len(loaded) != 2 {
		t.Fatalf("approvals = %+v err=%v", loaded, err)
	}

	if err := store.ReplaceApprovals(ctx, approvals[:1]); err != nil {
		t.Fatalf("replace with subset: %v", err)
	}
	loaded, err = store.Approvals(ctx)
	if err != nil || len(loaded) != 1 || loaded[0].ArtifactID != "skill-a" {
		t.Fatalf("stale approval survived revocation: %+v err=%v", loaded, err)
	}

	if err := store.ReplaceApprovals(ctx, []Approval{{ArtifactID: "skill-a"}}); err == nil {
		t.Fatal("approval without a content digest was accepted")
	}
}

func TestProposalRoundTripKeepsManagedKeys(t *testing.T) {
	store, _ := openStore(t)
	ctx := context.Background()

	proposal := Proposal{
		ProposalID:        "proposal-1",
		ArtifactID:        "rule-a",
		TargetPath:        "/home/dev/.codex/config.toml",
		BundleRevisionID:  "11111111-1111-1111-1111-111111111111",
		ManifestSHA256:    "aaa",
		ContentSHA256:     "bbb",
		BaseContentSHA256: "ccc",
		UnifiedDiff:       "--- a\n+++ b\n",
		ManagedKeys:       []string{"model", "profile"},
	}
	if err := store.SaveProposal(ctx, proposal); err != nil {
		t.Fatalf("save proposal: %v", err)
	}
	proposal.State = "applied"
	if err := store.SaveProposal(ctx, proposal); err != nil {
		t.Fatalf("update proposal: %v", err)
	}

	proposals, err := store.Proposals(ctx)
	if err != nil || len(proposals) != 1 {
		t.Fatalf("proposals = %+v err=%v", proposals, err)
	}
	if proposals[0].State != "applied" || len(proposals[0].ManagedKeys) != 2 {
		t.Fatalf("proposal roundtrip: %+v", proposals[0])
	}
	if err := store.SaveProposal(ctx, Proposal{ArtifactID: "x"}); err == nil {
		t.Fatal("proposal without an id was accepted")
	}
}

func TestProposalRoundTripKeepsReviewablePreview(t *testing.T) {
	store, _ := openStore(t)
	ctx := context.Background()

	proposal := Proposal{
		ProposalID:        "proposal-preview",
		ArtifactID:        "rule-a",
		TargetPath:        "/home/dev/.codex/config.toml",
		BundleRevisionID:  "11111111-1111-1111-1111-111111111111",
		ManifestSHA256:    "aaa",
		ContentSHA256:     "bbb",
		BaseContentSHA256: "ccc",
		UnifiedDiff:       "--- a\n+++ b\n",
		ManagedKeys:       []string{"model"},
		ManagedPatch:      []byte(`{"set":{"model":"team"}}`),
		PreviewSHA256:     "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
	}
	if err := store.SaveProposal(ctx, proposal); err != nil {
		t.Fatalf("save proposal: %v", err)
	}

	proposals, err := store.Proposals(ctx)
	if err != nil || len(proposals) != 1 {
		t.Fatalf("proposals = %+v err=%v", proposals, err)
	}
	if string(proposals[0].ManagedPatch) != string(proposal.ManagedPatch) {
		t.Fatalf("managed patch roundtrip = %q", proposals[0].ManagedPatch)
	}
	if proposals[0].PreviewSHA256 != proposal.PreviewSHA256 {
		t.Fatalf("preview digest roundtrip = %q", proposals[0].PreviewSHA256)
	}
}

func TestWorktreeReleaseNeedsAProvenReceiptBeforeAnyClear(t *testing.T) {
	store, _ := openStore(t)
	ctx := context.Background()

	if err := store.AcquireWorktreeLock(ctx, WorktreeLock{
		WorktreeID: "wt-a", OwnerRunID: "run-a", OwnerSessionID: "session-1", LaunchID: "launch-a",
	}); err != nil {
		t.Fatalf("acquire: %v", err)
	}

	if err := store.AcknowledgeWorktreeRelease(ctx, "wt-a", "run-a", "launch-a", "rcpt-a", time.Time{}); !errors.Is(err, ErrWorktreeReleaseNotProven) {
		t.Fatalf("acknowledge without receipt error = %v, want ErrWorktreeReleaseNotProven", err)
	}
	lock, found, err := store.WorktreeLockFor(ctx, "wt-a")
	if err != nil || !found || lock.OwnerRunID != "run-a" {
		t.Fatalf("unproven release cleared the claim: %+v found=%t err=%v", lock, found, err)
	}
}

func TestWorktreeReleaseJournalsThenClearsOnlyAfterAck(t *testing.T) {
	store, _ := openStore(t)
	ctx := context.Background()

	if err := store.AcquireWorktreeLock(ctx, WorktreeLock{
		WorktreeID: "wt-a", OwnerRunID: "run-a", OwnerSessionID: "session-1", LaunchID: "launch-a",
	}); err != nil {
		t.Fatalf("acquire: %v", err)
	}
	receipt := WorktreeRelease{
		WorktreeID:     "wt-a",
		OwnerRunID:     "run-a",
		OwnerSessionID: "session-1",
		LaunchID:       "launch-a",
		ReceiptID:      "rcpt-a",
		OSMechanism:    "windows_job_object",
		Pid:            4242,
	}
	if err := store.RecordWorktreeRelease(ctx, receipt); err != nil {
		t.Fatalf("record release: %v", err)
	}

	pending, err := store.PendingWorktreeReleases(ctx)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending = %+v err=%v", pending, err)
	}
	if pending[0].OwnerSessionID != "session-1" || pending[0].OSMechanism != "windows_job_object" {
		t.Fatalf("pending receipt = %+v", pending[0])
	}
	// Journaling alone never clears the local claim.
	if _, found, _ := store.WorktreeLockFor(ctx, "wt-a"); !found {
		t.Fatal("journaling a stop receipt cleared the claim before Control acknowledged it")
	}

	if err := store.AcknowledgeWorktreeRelease(ctx, "wt-a", "run-a", "launch-a", "rcpt-a", time.Time{}); err != nil {
		t.Fatalf("acknowledge: %v", err)
	}
	if err := store.AcknowledgeWorktreeRelease(ctx, "wt-a", "run-a", "launch-a", "rcpt-a", time.Time{}); err != nil {
		t.Fatalf("re-acknowledge: %v", err)
	}
	if pending, err = store.PendingWorktreeReleases(ctx); err != nil || len(pending) != 0 {
		t.Fatalf("pending after ack = %+v err=%v", pending, err)
	}
	if _, found, _ := store.WorktreeLockFor(ctx, "wt-a"); found {
		t.Fatal("acknowledged release kept the local claim")
	}

	receipt.OwnerSessionID = "session-2"
	if err := store.RecordWorktreeRelease(ctx, receipt); !errors.Is(err, ErrWorktreeReleaseNotProven) {
		t.Fatalf("re-record release with foreign session = %v, want ErrWorktreeReleaseNotProven", err)
	}
	stored, err := store.WorktreeReleaseFor(ctx, "wt-a", "run-a")
	if err != nil || stored == nil || stored.OwnerSessionID != "session-1" {
		t.Fatalf("re-record replaced the durable receipt: %+v err=%v", stored, err)
	}
}

func TestEnrollmentScopeChangeClearsForeignHarnessAuthority(t *testing.T) {
	store, _ := openStore(t)
	ctx := context.Background()

	first := Enrollment{
		InstanceID:   "instance-1",
		SecretRef:    "ref-1",
		TokenSHA256:  []byte{1},
		ExpiresAt:    time.Now().UTC().Add(time.Hour),
		ControlURL:   "https://control-a.example",
		InstanceKind: "member",
		EnrolledAt:   time.Now().UTC(),
	}
	if err := store.SaveEnrollment(ctx, first); err != nil {
		t.Fatalf("save first enrollment: %v", err)
	}
	if err := store.AdoptEnrollmentScope(ctx, first.Scope()); err != nil {
		t.Fatalf("adopt first scope: %v", err)
	}

	if err := store.RegisterWorktree(ctx, testWorktree("wt-a", "dev:1", "ino:2")); err != nil {
		t.Fatalf("register worktree: %v", err)
	}
	if err := store.SaveHarnessBundle(ctx, HarnessBundle{
		RevisionID: "11111111-1111-1111-1111-111111111111", Revision: 1, ManifestSHA256: "aaa",
	}); err != nil {
		t.Fatalf("save bundle: %v", err)
	}
	if err := store.ReplaceApprovals(ctx, []Approval{{
		ArtifactID: "skill-a", ContentSHA256: "bbb",
	}}); err != nil {
		t.Fatalf("save approvals: %v", err)
	}
	if err := store.SaveProposal(ctx, Proposal{
		ProposalID: "proposal-1", ArtifactID: "rule-a", TargetPath: "config.toml",
		BundleRevisionID: "11111111-1111-1111-1111-111111111111", ManifestSHA256: "aaa",
		ContentSHA256: "bbb", UnifiedDiff: "--- a\n+++ b\n",
	}); err != nil {
		t.Fatalf("save proposal: %v", err)
	}

	// Same identity: a rotated token keeps the cached authority.
	rotated := first
	rotated.TokenSHA256 = []byte{2}
	if err := store.SaveEnrollment(ctx, rotated); err != nil {
		t.Fatalf("rotate token: %v", err)
	}
	if bundles, _ := store.HarnessBundle(ctx); bundles == nil {
		t.Fatal("token rotation cleared the cached harness bundle")
	}

	// A different Control/instance may not inherit the previous enrollment.
	second := first
	second.InstanceID = "instance-2"
	second.ControlURL = "https://control-b.example"
	second.SecretRef = "ref-2"
	if err := store.SaveEnrollment(ctx, second); err != nil {
		t.Fatalf("save second enrollment: %v", err)
	}

	if worktrees, _ := store.Worktrees(ctx); len(worktrees) != 0 {
		t.Fatalf("foreign worktrees survived: %+v", worktrees)
	}
	if bundle, _ := store.HarnessBundle(ctx); bundle != nil {
		t.Fatalf("foreign bundle survived: %+v", bundle)
	}
	if approvals, _ := store.Approvals(ctx); len(approvals) != 0 {
		t.Fatalf("foreign approvals survived: %+v", approvals)
	}
	if proposals, _ := store.Proposals(ctx); len(proposals) != 0 {
		t.Fatalf("foreign proposals survived: %+v", proposals)
	}
}

func TestLegacyUnscopedEnrollmentPurgesOnReplacementAndFencesStaleRuntime(t *testing.T) {
	path := t.TempDir() + "/legacy.db"
	storeA, err := Open(path)
	if err != nil {
		t.Fatalf("open storeA: %v", err)
	}
	defer storeA.Close()
	ctx := context.Background()

	first := Enrollment{
		InstanceID:   "instance-legacy",
		SecretRef:    "ref-legacy",
		TokenSHA256:  []byte{1},
		ExpiresAt:    time.Now().UTC().Add(time.Hour),
		ControlURL:   "https://control-a.example",
		InstanceKind: "member",
		EnrolledAt:   time.Now().UTC(),
	}
	if err := storeA.SaveEnrollment(ctx, first); err != nil {
		t.Fatalf("save first: %v", err)
	}
	if err := storeA.RegisterWorktree(ctx, testWorktree("wt-legacy", "dev:9", "ino:9")); err != nil {
		t.Fatalf("register legacy worktree: %v", err)
	}
	// Simulate an upgraded DB where enrollment.scope defaulted to ''.
	if _, err := storeA.writeDB.ExecContext(ctx, `UPDATE enrollment SET scope = '' WHERE id = 1`); err != nil {
		t.Fatalf("clear scope: %v", err)
	}

	// Replacement enrollment as first action MUST purge unscoped legacy rows.
	storeB, err := Open(path)
	if err != nil {
		t.Fatalf("open storeB: %v", err)
	}
	defer storeB.Close()
	second := first
	second.InstanceID = "instance-new"
	second.ControlURL = "https://control-b.example"
	second.SecretRef = "ref-new"
	if err := storeB.SaveEnrollment(ctx, second); err != nil {
		t.Fatalf("save replacement: %v", err)
	}
	if worktrees, err := storeB.Worktrees(ctx); err != nil || len(worktrees) != 0 {
		t.Fatalf("legacy unscoped worktree survived replacement: %+v err=%v", worktrees, err)
	}

	// Stale already-open runtime storeA (pinned to first.Scope()) MUST fail
	// closed on subsequent writes instead of polluting the replacement scope.
	if err := storeA.RegisterWorktree(ctx, testWorktree("wt-stale", "dev:10", "ino:10")); !errors.Is(err, ErrEnrollmentScopeMismatch) {
		t.Fatalf("stale runtime write = %v, want ErrEnrollmentScopeMismatch", err)
	}
	if err := storeA.AdoptEnrollmentScope(ctx, first.Scope()); !errors.Is(err, ErrEnrollmentScopeMismatch) {
		t.Fatalf("stale AdoptEnrollmentScope = %v, want ErrEnrollmentScopeMismatch", err)
	}
}

func TestLaunchIncarnationExclusionAndOldStopReplayPrevention(t *testing.T) {
	store, _ := openStore(t)
	ctx := context.Background()

	// First physical launch incarnation acquires lock.
	if err := store.AcquireWorktreeLock(ctx, WorktreeLock{
		WorktreeID: "wt-a", OwnerRunID: "run-1", OwnerSessionID: "session-1", LaunchID: "launch-1",
		ClaimID: "claim-1", Generation: 1, RuntimeEpoch: 0, LaunchState: LaunchStateAdmitting,
	}); err != nil {
		t.Fatalf("acquire launch-1: %v", err)
	}
	// Concurrent second launch for the SAME run+session MUST be rejected even
	// if it tries to reuse launch-1's launch_id while admitting or started.
	if err := store.AcquireWorktreeLock(ctx, WorktreeLock{
		WorktreeID: "wt-a", OwnerRunID: "run-1", OwnerSessionID: "session-1", LaunchID: "launch-1",
		ClaimID: "claim-1", Generation: 1, RuntimeEpoch: 0, LaunchState: LaunchStateAdmitting,
	}); !errors.Is(err, ErrLaunchAlreadyActive) {
		t.Fatalf("reused launch_id while admitting = %v, want ErrLaunchAlreadyActive", err)
	}
	if err := store.TransitionWorktreeLockLaunchState(ctx, "wt-a", "run-1", "session-1", "launch-1", LaunchStateAdmitting, LaunchStateStarted); err != nil {
		t.Fatalf("transition admitting->started: %v", err)
	}
	if err := store.AcquireWorktreeLock(ctx, WorktreeLock{
		WorktreeID: "wt-a", OwnerRunID: "run-1", OwnerSessionID: "session-1", LaunchID: "launch-1",
		ClaimID: "claim-1", Generation: 1, RuntimeEpoch: 0, LaunchState: LaunchStateAdmitting,
	}); !errors.Is(err, ErrLaunchAlreadyActive) {
		t.Fatalf("reused launch_id while started = %v, want ErrLaunchAlreadyActive", err)
	}
	if err := store.AcquireWorktreeLock(ctx, WorktreeLock{
		WorktreeID: "wt-a", OwnerRunID: "run-1", OwnerSessionID: "session-1", LaunchID: "launch-2",
		ClaimID: "claim-1", Generation: 1, RuntimeEpoch: 0, LaunchState: LaunchStateAdmitting,
	}); !errors.Is(err, ErrLaunchAlreadyActive) {
		t.Fatalf("duplicate concurrent launch = %v, want ErrLaunchAlreadyActive", err)
	}

	// Stop journaling MUST match the full active lock fence (claim_id,
	// generation, runtime_epoch), not only owner_run_id/session/launch_id.
	for _, bad := range []WorktreeRelease{
		{WorktreeID: "wt-a", OwnerRunID: "run-1", OwnerSessionID: "session-1", LaunchID: "launch-1", ReceiptID: "rcpt-bad", ClaimID: "claim-wrong", Generation: 1, RuntimeEpoch: 0, OSMechanism: "windows_job_object", Pid: 100},
		{WorktreeID: "wt-a", OwnerRunID: "run-1", OwnerSessionID: "session-1", LaunchID: "launch-1", ReceiptID: "rcpt-bad", ClaimID: "claim-1", Generation: 2, RuntimeEpoch: 0, OSMechanism: "windows_job_object", Pid: 100},
		{WorktreeID: "wt-a", OwnerRunID: "run-1", OwnerSessionID: "session-1", LaunchID: "launch-1", ReceiptID: "rcpt-bad", ClaimID: "claim-1", Generation: 1, RuntimeEpoch: 9, OSMechanism: "windows_job_object", Pid: 100},
	} {
		if err := store.RecordWorktreeRelease(ctx, bad); !errors.Is(err, ErrWorktreeLockOwner) {
			t.Fatalf("mismatched fence stop journal %+v = %v, want ErrWorktreeLockOwner", bad, err)
		}
	}

	// Record and atomically acknowledge stop receipt for launch-1.
	if err := store.RecordWorktreeRelease(ctx, WorktreeRelease{
		WorktreeID: "wt-a", OwnerRunID: "run-1", OwnerSessionID: "session-1",
		LaunchID: "launch-1", ReceiptID: "rcpt-1", ClaimID: "claim-1", Generation: 1, RuntimeEpoch: 0,
		OSMechanism: "windows_job_object", Pid: 100,
	}); err != nil {
		t.Fatalf("record launch-1 release: %v", err)
	}
	if err := store.AcknowledgeWorktreeRelease(ctx, "wt-a", "run-1", "launch-1", "rcpt-1", time.Now().UTC()); err != nil {
		t.Fatalf("ack launch-1: %v", err)
	}

	// Reacquisition for launch-2 MUST clear the old stop receipt so old stop
	// proof cannot be replayed against launch-2.
	if err := store.AcquireWorktreeLock(ctx, WorktreeLock{
		WorktreeID: "wt-a", OwnerRunID: "run-1", OwnerSessionID: "session-1", LaunchID: "launch-2",
	}); err != nil {
		t.Fatalf("acquire launch-2: %v", err)
	}
	if receipt, err := store.WorktreeReleaseFor(ctx, "wt-a", "run-1"); err != nil || receipt != nil {
		t.Fatalf("prior stop receipt survived reacquisition: %+v err=%v", receipt, err)
	}
	if err := store.AcknowledgeWorktreeRelease(ctx, "wt-a", "run-1", "launch-1", "rcpt-1", time.Now().UTC()); !errors.Is(err, ErrWorktreeReleaseNotProven) {
		t.Fatalf("ack without new receipt = %v, want ErrWorktreeReleaseNotProven", err)
	}

	// Record stop receipt for launch-2, then prove a delayed ACK for launch-1/rcpt-1
	// can NEVER acknowledge launch-2's receipt or delete launch-2's lock.
	if err := store.RecordWorktreeRelease(ctx, WorktreeRelease{
		WorktreeID: "wt-a", OwnerRunID: "run-1", OwnerSessionID: "session-1",
		LaunchID: "launch-2", ReceiptID: "rcpt-2", OSMechanism: "windows_job_object", Pid: 200,
	}); err != nil {
		t.Fatalf("record launch-2 release: %v", err)
	}
	if err := store.AcknowledgeWorktreeRelease(ctx, "wt-a", "run-1", "launch-1", "rcpt-1", time.Now().UTC()); !errors.Is(err, ErrWorktreeReleaseNotProven) {
		t.Fatalf("stale launch-1 ACK must fail closed against launch-2, got %v", err)
	}
	if lock, found, _ := store.WorktreeLockFor(ctx, "wt-a"); !found || lock.LaunchID != "launch-2" {
		t.Fatalf("stale launch-1 ACK corrupted launch-2 lock: found=%t lock=%+v", found, lock)
	}
	if stored, _ := store.WorktreeReleaseFor(ctx, "wt-a", "run-1"); stored == nil || !stored.AcknowledgedAt.IsZero() {
		t.Fatalf("stale launch-1 ACK mutated launch-2 receipt: %+v", stored)
	}
}

func TestPendingReleaseRecoversCrashBetweenAckAndLockDeletion(t *testing.T) {
	store, _ := openStore(t)
	ctx := context.Background()

	if err := store.AcquireWorktreeLock(ctx, WorktreeLock{
		WorktreeID: "wt-crash", OwnerRunID: "run-c", OwnerSessionID: "session-c", LaunchID: "launch-c",
	}); err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if err := store.RecordWorktreeRelease(ctx, WorktreeRelease{
		WorktreeID: "wt-crash", OwnerRunID: "run-c", OwnerSessionID: "session-c",
		LaunchID: "launch-c", ReceiptID: "rcpt-c", OSMechanism: "linux_process_group", Pid: 77,
	}); err != nil {
		t.Fatalf("record: %v", err)
	}
	// Simulate legacy partial settlement where receipt was marked acked while
	// lock row remained present.
	if _, err := store.writeDB.ExecContext(ctx, `UPDATE worktree_releases SET acknowledged_at = ? WHERE worktree_id = ?`, formatTime(time.Now().UTC()), "wt-crash"); err != nil {
		t.Fatalf("simulate partial ack: %v", err)
	}
	pending, err := store.PendingWorktreeReleases(ctx)
	if err != nil || len(pending) != 1 {
		t.Fatalf("recovery must surface dangling lock with acked receipt: %+v err=%v", pending, err)
	}
	if err := store.AcknowledgeWorktreeRelease(ctx, "wt-crash", "run-c", "launch-c", "rcpt-c", time.Now().UTC()); err != nil {
		t.Fatalf("settle recovery: %v", err)
	}
	if _, found, _ := store.WorktreeLockFor(ctx, "wt-crash"); found {
		t.Fatal("dangling lock survived atomic settlement")
	}
}

// Concurrent replacement enrollment while a stale store handle reads must NEVER
// let the stale handle observe rows published by the replacement enrollment:
// scope verification and row read execute in one SQLite read snapshot.
func TestStaleHandleNeverReadsReplacementRowsUnderConcurrentInterleaving(t *testing.T) {
	path := t.TempDir() + "/interleave.db"
	storeA, err := Open(path)
	if err != nil {
		t.Fatalf("open storeA: %v", err)
	}
	defer storeA.Close()
	storeB, err := Open(path)
	if err != nil {
		t.Fatalf("open storeB: %v", err)
	}
	defer storeB.Close()
	ctx := context.Background()

	enrollA := Enrollment{
		InstanceID: "inst-A", SecretRef: "ref-A", TokenSHA256: []byte{1},
		ExpiresAt: time.Now().UTC().Add(time.Hour), ControlURL: "https://control-a.example",
		InstanceKind: "member", EnrolledAt: time.Now().UTC(),
	}
	if err := storeA.SaveEnrollment(ctx, enrollA); err != nil {
		t.Fatalf("save A: %v", err)
	}
	if err := storeA.RegisterWorktree(ctx, testWorktree("wt-from-A", "dev:1", "ino:1")); err != nil {
		t.Fatalf("register wt-from-A: %v", err)
	}

	// Pin a read snapshot on storeA before B replaces the enrollment, proving
	// beginScopedRead pins one consistent SQLite snapshot across scope + data.
	snapTx, err := storeA.beginScopedRead(ctx)
	if err != nil {
		t.Fatalf("beginScopedRead under A: %v", err)
	}

	enrollB := enrollA
	enrollB.InstanceID = "inst-B"
	enrollB.ControlURL = "https://control-b.example"
	enrollB.SecretRef = "ref-B"
	if err := storeB.SaveEnrollment(ctx, enrollB); err != nil {
		_ = snapTx.Rollback()
		t.Fatalf("save B: %v", err)
	}
	if err := storeB.RegisterWorktree(ctx, testWorktree("wt-from-B", "dev:2", "ino:2")); err != nil {
		_ = snapTx.Rollback()
		t.Fatalf("register wt-from-B: %v", err)
	}

	// Reading through the pinned snapshot from before replacement MUST still
	// see A's snapshot (wt-from-A), NEVER B's row (wt-from-B).
	var seenID string
	if err := snapTx.QueryRowContext(ctx, `SELECT worktree_id FROM local_worktrees`).Scan(&seenID); err != nil {
		_ = snapTx.Rollback()
		t.Fatalf("query pinned snapshot: %v", err)
	}
	_ = snapTx.Rollback()
	if seenID != "wt-from-A" {
		t.Fatalf("pinned snapshot leaked replacement row %q, want wt-from-A", seenID)
	}

	// Any fresh read on stale storeA after B committed MUST fail closed with
	// ErrEnrollmentScopeMismatch and never return B's rows.
	if wts, err := storeA.Worktrees(ctx); !errors.Is(err, ErrEnrollmentScopeMismatch) {
		t.Fatalf("stale storeA.Worktrees = (%+v, %v), want ErrEnrollmentScopeMismatch", wts, err)
	}
	if b, err := storeA.HarnessBundle(ctx); !errors.Is(err, ErrEnrollmentScopeMismatch) {
		t.Fatalf("stale storeA.HarnessBundle = (%+v, %v), want ErrEnrollmentScopeMismatch", b, err)
	}
}
