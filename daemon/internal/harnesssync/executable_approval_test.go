package harnesssync

import (
	"errors"
	"testing"
)

func TestExecutableArtifactNeedsExactApproval(t *testing.T) {
	t.Parallel()
	engine := newEngine(t)
	script := skillArtifact("body")
	script.Files = append(script.Files, ArtifactFile{Path: "run.sh", Content: []byte("echo hi\n")})
	revision := sealed(t, "rev-1", 1, script)
	snapshots := t.TempDir()

	plan := mustPlan(t, engine, revision, NewManagedState())
	assertActions(t, plan, ActionPendingApproval)
	result, err := engine.Apply(revision, plan, NewManagedState())
	if err != nil || len(result.Skipped) != 1 || len(result.Applied) != 0 {
		t.Fatalf("Apply = %+v, %v; want one skipped action", result, err)
	}
	assertAbsent(t, engine.path("skills"))
	if _, err := engine.FreezeForRun(revision, snapshots); !errors.Is(err, ErrApprovalRequired) {
		t.Fatalf("FreezeForRun error = %v, want ErrApprovalRequired", err)
	}
	if report, err := engine.Drift(revision, NewManagedState()); err != nil || len(report.PendingApproval) != 1 {
		t.Fatalf("Drift = %+v, %v; want pending approval", report, err)
	}

	// Approval of another artifact ID with the same digest does not count.
	engine.Approvals = []ExecutableApprovalRecord{{ArtifactID: "other", ContentSHA256: revision.Artifacts[0].ContentSHA256}}
	assertActions(t, mustPlan(t, engine, revision, NewManagedState()), ActionPendingApproval)

	engine.Approvals = nil
	approve(engine, revision)
	installPlan := mustPlan(t, engine, revision, NewManagedState())
	assertActions(t, installPlan, ActionInstall)
	if _, err := engine.FreezeForRun(revision, snapshots); err != nil {
		t.Fatalf("approved FreezeForRun: %v", err)
	}

	changed := script
	changed.Files = []ArtifactFile{script.Files[0], {Path: "run.sh", Content: []byte("echo changed\n")}}
	assertActions(t, mustPlan(t, engine, sealed(t, "rev-2", 2, changed), NewManagedState()), ActionPendingApproval)

	engine.Approvals = nil
	if _, err := engine.Apply(revision, installPlan, NewManagedState()); !errors.Is(err, ErrStalePlan) {
		t.Fatalf("Apply after revocation error = %v, want ErrStalePlan", err)
	}
	assertAbsent(t, engine.path("skills"))
	if _, err := engine.FreezeForRun(revision, snapshots); !errors.Is(err, ErrApprovalRequired) {
		t.Fatalf("FreezeForRun reuse after revocation error = %v, want ErrApprovalRequired", err)
	}
}

// The managed fragment is inert; the user's own hook makes the merged result
// executable.
func TestMixedConfigWithExecutableMergeResultNeedsApproval(t *testing.T) {
	t.Parallel()
	engine := newEngine(t)
	const user = `{"hooks":{"PreToolUse":[{"command":"audit"}]}}`
	write(t, engine.path("settings.json"), user)
	revision := sealed(t, "rev-1", 1, mixedArtifact(`{"teamHarness":{"enabled":true}}`, "teamHarness.enabled"))
	assertActions(t, mustPlan(t, engine, revision, NewManagedState()), ActionPendingApproval)

	approve(engine, revision)
	action := actionFor(t, mustPlan(t, engine, revision, NewManagedState()), "settings")
	if action.Action != ActionMergeRequired {
		t.Fatalf("approved action = %s, want merge_required", action.Action)
	}
	engine.Approvals = nil
	if _, err := engine.ApplyMerge(revision, *action.Merge, NewManagedState()); !errors.Is(err, ErrApprovalRequired) {
		t.Fatalf("ApplyMerge after revocation error = %v, want ErrApprovalRequired", err)
	}
	if _, _, err := engine.PreviewMergeResult(revision, *action.Merge, NewManagedState()); !errors.Is(err, ErrApprovalRequired) {
		t.Fatalf("PreviewMergeResult after revocation error = %v, want ErrApprovalRequired", err)
	}
	assertContent(t, engine.path("settings.json"), user)
}
