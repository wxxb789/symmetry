package harnesssync

import (
	"errors"
	"io/fs"
	"testing"
)

// singleFileRuleRevision seals one non-executable single-file rule artifact.
func singleFileRuleRevision(t *testing.T) BundleRevision {
	t.Helper()
	return sealRevision(t, BundleRevision{ID: "rev-1", Revision: 1, Artifacts: []Artifact{{
		ID: "rule-alpha", Kind: ArtifactRule, Scope: "team", TargetPath: "rules/team--alpha.md",
		Files: []ArtifactFile{{Path: "team--alpha.md", Content: []byte("rule v1\n")}},
	}}})
}

// publishSingleFileAfterIntent reproduces the crash window: the intent and the
// live file exist, but the matching ManagedState entry was never persisted.
func publishSingleFileAfterIntent(t *testing.T, engine *Engine, revision BundleRevision) {
	t.Helper()
	artifact := revision.Artifacts[0]
	root, err := engine.managedRoot()
	if err != nil {
		t.Fatalf("managedRoot() error = %v", err)
	}
	defer root.Close()
	txnRoot, err := openPrivateTxnRoot(root)
	if err != nil {
		t.Fatalf("openPrivateTxnRoot() error = %v", err)
	}
	defer txnRoot.Close()
	if err := recordFileWriteIntent(txnRoot, provenanceFor(revision, artifact, engine.now()), artifact.Files[0]); err != nil {
		t.Fatalf("recordFileWriteIntent() error = %v", err)
	}
	if err := writeFileAtomically(root, artifact.TargetPath, artifact.Files[0].Content, artifact.Files[0].Mode, true); err != nil {
		t.Fatalf("writeFileAtomically() error = %v", err)
	}
}

func TestInterruptedSingleFileInstallAdoptsThroughIntent(t *testing.T) {
	engine, _ := testEngine(t)
	revision := singleFileRuleRevision(t)
	publishSingleFileAfterIntent(t, engine, revision)

	// Plan before reconciliation cannot prove ownership and fails closed.
	rawPlan, err := engine.Plan(revision, NewManagedState())
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	if action := findAction(t, rawPlan, "rule-alpha"); action.Action != ActionConflict {
		t.Fatalf("unreconciled action = %q, want conflict", action.Action)
	}

	managed, err := engine.ReconcileInterruptedFileInstalls(NewManagedState())
	if err != nil {
		t.Fatalf("ReconcileInterruptedFileInstalls() error = %v", err)
	}
	entry, ok := managed.Entries["rules/team--alpha.md"]
	if !ok || entry.ArtifactID != "rule-alpha" || entry.BundleRevisionID != revision.ID {
		t.Fatalf("adopted entry = %+v, want provisioned rule-alpha", entry)
	}
	plan, err := engine.Plan(revision, managed)
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	if action := findAction(t, plan, "rule-alpha"); action.Action != ActionNoop {
		t.Fatalf("reconciled action = %q, want noop", action.Action)
	}
	// Apply derives its own plan from the supplied state, so it must reach the
	// same adoption or the retried sync would fail stale-plan forever.
	if _, err := engine.Apply(revision, plan, NewManagedState()); err != nil {
		t.Fatalf("Apply() error = %v", err)
	}
}

func TestSingleFileWithoutIntentStaysUnmanagedCollision(t *testing.T) {
	engine, _ := testEngine(t)
	revision := singleFileRuleRevision(t)
	artifact := revision.Artifacts[0]
	root, err := engine.managedRoot()
	if err != nil {
		t.Fatalf("managedRoot() error = %v", err)
	}
	// Identical bytes and mode, but no daemon intent receipt: adoption must not
	// trust a coincidence.
	if err := writeFileAtomically(root, artifact.TargetPath, artifact.Files[0].Content, artifact.Files[0].Mode, true); err != nil {
		_ = root.Close()
		t.Fatalf("writeFileAtomically() error = %v", err)
	}
	if err := root.Close(); err != nil {
		t.Fatalf("root.Close() error = %v", err)
	}

	managed, err := engine.ReconcileInterruptedFileInstalls(NewManagedState())
	if err != nil {
		t.Fatalf("ReconcileInterruptedFileInstalls() error = %v", err)
	}
	if len(managed.Entries) != 0 {
		t.Fatalf("adopted %d entries without an intent", len(managed.Entries))
	}
	plan, err := engine.Plan(revision, managed)
	if err != nil {
		t.Fatalf("Plan() error = %v", err)
	}
	if action := findAction(t, plan, "rule-alpha"); action.Action != ActionConflict {
		t.Fatalf("action = %q, want conflict", action.Action)
	}
}

func TestSingleFileIntentWithMismatchedContentIsDiscarded(t *testing.T) {
	engine, _ := testEngine(t)
	revision := singleFileRuleRevision(t)
	artifact := revision.Artifacts[0]
	root, err := engine.managedRoot()
	if err != nil {
		t.Fatalf("managedRoot() error = %v", err)
	}
	defer root.Close()
	txnRoot, err := openPrivateTxnRoot(root)
	if err != nil {
		t.Fatalf("openPrivateTxnRoot() error = %v", err)
	}
	defer txnRoot.Close()
	if err := recordFileWriteIntent(txnRoot, provenanceFor(revision, artifact, engine.now()), artifact.Files[0]); err != nil {
		t.Fatalf("recordFileWriteIntent() error = %v", err)
	}
	if err := writeFileAtomically(root, artifact.TargetPath, []byte("user edit\n"), artifact.Files[0].Mode, true); err != nil {
		t.Fatalf("writeFileAtomically() error = %v", err)
	}

	managed, err := engine.ReconcileInterruptedFileInstalls(NewManagedState())
	if err != nil {
		t.Fatalf("ReconcileInterruptedFileInstalls() error = %v", err)
	}
	if len(managed.Entries) != 0 {
		t.Fatalf("adopted %d entries for mismatched content", len(managed.Entries))
	}
	if _, err := txnRoot.Lstat(txnFileIntentName(artifact.TargetPath)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("mismatched intent still present: err = %v", err)
	}
}

func TestSingleFileIntentClearsOnceStateIsPersisted(t *testing.T) {
	engine, _ := testEngine(t)
	revision := singleFileRuleRevision(t)
	publishSingleFileAfterIntent(t, engine, revision)

	managed, err := engine.ReconcileInterruptedFileInstalls(NewManagedState())
	if err != nil {
		t.Fatalf("ReconcileInterruptedFileInstalls() error = %v", err)
	}
	// A second reconcile sees the persisted entry and drops the receipt.
	if _, err := engine.ReconcileInterruptedFileInstalls(managed); err != nil {
		t.Fatalf("second ReconcileInterruptedFileInstalls() error = %v", err)
	}
	root, err := engine.managedRoot()
	if err != nil {
		t.Fatalf("managedRoot() error = %v", err)
	}
	defer root.Close()
	txnRoot, exists, err := openTxnRootIfExists(root)
	if err != nil {
		t.Fatalf("openTxnRootIfExists() error = %v", err)
	}
	if !exists {
		t.Fatal("txn root disappeared")
	}
	defer txnRoot.Close()
	if _, err := txnRoot.Lstat(txnFileIntentName(revision.Artifacts[0].TargetPath)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("persisted intent still present: err = %v", err)
	}
}
