package state_test

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

func TestHarnessCacheRoundTrip(t *testing.T) {
	t.Parallel()
	store := statetest.Open(t)
	emptyBundle, err := store.HarnessBundle(ctx)
	must(t, err)
	emptyState, err := store.HarnessStateFor(ctx, "team")
	must(t, err)
	if emptyBundle != nil || emptyState != nil {
		t.Fatalf("empty cache returned %+v %+v", emptyBundle, emptyState)
	}
	if err := store.SaveHarnessBundle(ctx, state.HarnessBundle{RevisionID: "rev-0"}); err == nil {
		t.Fatal("bundle without a manifest digest was cached")
	}

	at := time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC)
	newest := state.HarnessBundle{RevisionID: "rev-2", Revision: 2, ManifestSHA256: "sha2", GitCommitOID: "oid",
		ApprovedByUserID: "user", ApprovedAt: at, Artifacts: []byte(`[{"id":"a"}]`), FetchedAt: at}
	must(t, store.SaveHarnessBundle(ctx, newest))
	must(t, store.SaveHarnessBundle(ctx, state.HarnessBundle{RevisionID: "rev-1", Revision: 1, ManifestSHA256: "sha1"}))
	managed := state.HarnessState{Scope: "team", RevisionID: "rev-2", Revision: 2, ManifestSHA256: "sha2", State: []byte(`{"files":1}`), UpdatedAt: at}
	must(t, store.SaveHarnessState(ctx, managed))

	current, err := store.HarnessBundle(ctx)
	must(t, err)
	older, err := store.HarnessBundleByID(ctx, "rev-1")
	must(t, err)
	gotState, err := store.HarnessStateFor(ctx, "team")
	must(t, err)
	if !reflect.DeepEqual(*current, newest) || older.ManifestSHA256 != "sha1" {
		t.Fatalf("bundles = %+v, %+v", current, older)
	}
	if !reflect.DeepEqual(*gotState, managed) {
		t.Fatalf("state = %+v", gotState)
	}
}

func TestReplaceApprovalsInstallsExactlyTheGivenSet(t *testing.T) {
	t.Parallel()
	store := statetest.Open(t)
	approved := func() []string {
		t.Helper()
		approvals, err := store.Approvals(ctx)
		must(t, err)
		var ids []string
		for _, approval := range approvals {
			ids = append(ids, approval.ArtifactID)
		}
		return ids
	}
	must(t, store.ReplaceApprovals(ctx, []state.Approval{{ArtifactID: "a", ContentSHA256: "1"}, {ArtifactID: "b", ContentSHA256: "2"}}))
	must(t, store.ReplaceApprovals(ctx, []state.Approval{{ArtifactID: "b", ContentSHA256: "2"}}))
	if got := approved(); !slices.Equal(got, []string{"b"}) {
		t.Fatalf("revoked approval survived: %v", got)
	}

	err := store.ReplaceApprovals(ctx, []state.Approval{{ArtifactID: "c", ContentSHA256: "3"}, {ArtifactID: "d"}})
	if err == nil {
		t.Fatal("approval without a content digest was accepted")
	}
	if got := approved(); !slices.Equal(got, []string{"b"}) {
		t.Fatalf("rejected replacement changed the set: %v", got)
	}
}

func TestProposalUpsertKeepsTheReviewedPreview(t *testing.T) {
	t.Parallel()
	store := statetest.Open(t)
	if err := store.SaveProposal(ctx, state.Proposal{ArtifactID: "a"}); err == nil {
		t.Fatal("proposal without an id was saved")
	}
	at := time.Date(2026, 1, 2, 3, 4, 5, 6, time.UTC)
	proposal := state.Proposal{ProposalID: "p", ArtifactID: "a", TargetPath: "config.toml", UnifiedDiff: "diff",
		ManagedKeys: []string{"mcp.servers"}, ManagedPatch: []byte("patch"), PreviewSHA256: "preview",
		State: "pending", CreatedAt: at, UpdatedAt: at}
	must(t, store.SaveProposal(ctx, proposal))
	proposal.State, proposal.ConsentedAt = "consented", at.Add(time.Minute)
	must(t, store.SaveProposal(ctx, proposal))

	got, err := store.Proposals(ctx)
	must(t, err)
	if len(got) != 1 || !reflect.DeepEqual(got[0], proposal) {
		t.Fatalf("proposals = %+v, want %+v", got, proposal)
	}
}
