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
