package state_test

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/testkit"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

// Every table of the schema that enrollment state lands in: scoped tables are
// purged on a scope change, journals of past work are kept.
var (
	scopedTables = []string{
		"local_worktrees", "local_worktree_locks", "worktree_releases", "writer_admissions",
		"managed_launches", "switch_receipts", "harness_bundles", "harness_state",
		"harness_approvals", "harness_proposals", "harness_merge_apply_intents",
	}
	keptTables = []string{
		"outbox", "external_effect_journals", "command_receipts", "switch_seed_attempts",
		"workroom_cursors", "relay_recovery_journals",
	}
)

// seedEveryTable writes one row into each of those tables.
func seedEveryTable(t *testing.T, store *state.Store) {
	t.Helper()
	must(t, store.RegisterWorktree(ctx, worktree(worktreeID)))
	launchAndStop(t, store, admit(t, store, "claim-1", "run-1"))
	must(t, store.RecordManagedLaunch(ctx, state.ManagedLaunch{RunID: "run-1", HarnessKind: "codex", NativeSessionID: "s",
		WorktreePath: "/work", ToplevelFSID: "t", GitDirFSID: "g", CommonDirFSID: "c"}))
	must(t, store.RecordSwitchReceipt(ctx, state.SwitchReceiptRecord{SwitchID: "sw", SeededTargetSessionID: "s2",
		MarkerSHA256: "m", SourceSessionID: "s", SourceIncarnationSeq: 1}))
	must(t, store.SaveHarnessBundle(ctx, state.HarnessBundle{RevisionID: "rev-1", Revision: 1, ManifestSHA256: "sha"}))
	must(t, store.SaveHarnessState(ctx, state.HarnessState{Scope: "team", RevisionID: "rev-1"}))
	must(t, store.ReplaceApprovals(ctx, []state.Approval{{ArtifactID: "a", ContentSHA256: "c"}}))
	must(t, store.SaveProposal(ctx, state.Proposal{ProposalID: "p", ArtifactID: "a"}))
	_, _, err := store.AcquireMergeApplyIntent(ctx, state.MergeApplyIntent{ProposalID: "p", PreviewSHA256: "v", AttemptID: "1"}, "owner", nil)
	must(t, err)

	must(t, store.EnqueuePreScrubbedOutbox(ctx, effect("e1")))
	must(t, store.UpsertExternalEffectJournal(ctx, state.ExternalEffectJournal{ActionKey: "k", Kind: "push", Phase: state.EffectPhasePushed}))
	_, err = store.RecordCommandReceipt(ctx, "run-1", 1, "command", "applied")
	must(t, err)
	must(t, store.RecordSwitchSeedAttempt(ctx, state.SwitchSeedAttempt{SwitchID: "sw", State: "staging"}))
	must(t, store.SaveWorkroomCursor(ctx, "room", 1, 0))
	must(t, store.SaveRelayRecoveryJournal(ctx, "transfer", []byte("x")))
}

func TestEnrollmentPurgesScopedStateOnlyWhenTheScopeChanges(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		url        string
		wantScoped int
	}{
		"token rotation":  {controlURL, 1},
		"another control": {"https://other.example", 0},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			store := statetest.Open(t)
			statetest.Enroll(t, store, controlURL)
			seedEveryTable(t, store)

			statetest.Enroll(t, store, test.url)

			_, read := store.Pools()
			expect := func(tables []string, want int) {
				t.Helper()
				for _, table := range tables {
					var got int
					must(t, read.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table).Scan(&got))
					if got != want {
						t.Errorf("%s has %d rows, want %d", table, got, want)
					}
				}
			}
			expect(scopedTables, test.wantScoped)
			expect(keptTables, 1)
		})
	}
}

func TestReplacedScopeFailsClosed(t *testing.T) {
	t.Parallel()
	path := filepath.Join(testkit.PrivateTempDir(t), "private", "state.db")
	stale := statetest.OpenAt(t, path)
	scope := statetest.Enroll(t, stale, controlURL).Scope()
	replacement := statetest.OpenAt(t, path)
	statetest.Enroll(t, replacement, "https://other.example")
	must(t, replacement.RegisterWorktree(ctx, worktree(worktreeID)))
	admit(t, replacement, "claim-new", "run")

	calls := map[string]func() error{
		"register worktree": func() error { return stale.RegisterWorktree(ctx, worktree(worktreeID)) },
		"save bundle": func() error {
			return stale.SaveHarnessBundle(ctx, state.HarnessBundle{RevisionID: "r", ManifestSHA256: "s"})
		},
		"claim switch fence": func() error {
			_, err := stale.ClaimLocalWorktreeLock(ctx, worktreeID, "run", "session", "switch")
			return err
		},
		"reclaim switch fence": func() error {
			_, err := stale.ReclaimLocalWorktreeSwitchLock(ctx, worktreeID, "run", "session", "switch")
			return err
		},
		"release switch fence": func() error { return stale.ReleaseLocalWorktreeLock(ctx, worktreeID, "switch") },
		"read switch fence": func() error {
			_, err := stale.LocalWorktreeLock(ctx, worktreeID)
			return err
		},
		"read worktrees": func() error { _, err := stale.Worktrees(ctx); return err },
		"read bundle":    func() error { _, err := stale.HarnessBundle(ctx); return err },
		"rebind":         func() error { return stale.VerifyAndBindEnrollmentScope(ctx, scope) },
	}
	if claim, ok := stale.CommandReceiptFence(ctx, "run"); ok {
		t.Errorf("stale handle read the replacement's claim %q", claim)
	}
	for name, call := range calls {
		if err := call(); !errors.Is(err, state.ErrEnrollmentScopeMismatch) {
			t.Errorf("%s: err = %v, want ErrEnrollmentScopeMismatch", name, err)
		}
	}
}

func TestBindingAScopeVerifiesTheEnrollmentRowAndDeletesNothing(t *testing.T) {
	t.Parallel()
	path := filepath.Join(testkit.PrivateTempDir(t), "private", "state.db")
	store := statetest.OpenAt(t, path)
	scope := state.EnrollmentScope(controlURL, statetest.InstanceID)
	if err := store.VerifyAndBindEnrollmentScope(ctx, scope); !errors.Is(err, state.ErrEnrollmentScopeMismatch) {
		t.Fatalf("bind without enrollment: err = %v", err)
	}
	statetest.Enroll(t, store, controlURL)
	must(t, store.RegisterWorktree(ctx, worktree(worktreeID)))
	launchAndStop(t, store, admit(t, store, "claim-1", "run-1"))
	must(t, store.Close())

	restarted := statetest.OpenAt(t, path)
	if err := restarted.VerifyAndBindEnrollmentScope(ctx, ""); err == nil {
		t.Fatal("empty scope bound")
	}
	must(t, restarted.VerifyAndBindEnrollmentScope(ctx, scope))
	locks, err := restarted.WorktreeLocks(ctx)
	must(t, err)
	pending, err := restarted.PendingWorktreeReleases(ctx)
	must(t, err)
	if len(locks) != 1 || len(pending) != 1 {
		t.Fatalf("binding dropped state: locks %d releases %d", len(locks), len(pending))
	}

	write, _ := restarted.Pools()
	_, err = write.ExecContext(ctx, `UPDATE enrollment SET scope = 'forged'`)
	must(t, err)
	for _, candidate := range []string{scope, "forged"} {
		if err := restarted.VerifyAndBindEnrollmentScope(ctx, candidate); !errors.Is(err, state.ErrEnrollmentScopeMismatch) {
			t.Fatalf("bind %q over a disagreeing scope column: err = %v", candidate, err)
		}
	}
}
