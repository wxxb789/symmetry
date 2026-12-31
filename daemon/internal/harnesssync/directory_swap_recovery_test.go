package harnesssync

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

const (
	swapTarget = "skills/review"
	swapFile   = swapTarget + "/SKILL.md"
)

var errCrash = errors.New("injected crash")

// swapScenario is an installed directory artifact plus the plan that replaces
// it, so a test can interrupt the replacement at any boundary.
type swapScenario struct {
	engine   *Engine
	old, new BundleRevision
	state    ManagedState
}

func newSwapScenario(t *testing.T) *swapScenario {
	t.Helper()
	engine := newEngine(t)
	old := sealed(t, "rev-1", 1, skillArtifact("v1"))
	return &swapScenario{
		engine: engine,
		old:    old,
		new:    sealed(t, "rev-2", 2, skillArtifact("v2")),
		state:  mustApply(t, engine, old, NewManagedState()),
	}
}

// apply replaces old with new, running at (if set) at one swap stage.
func (s *swapScenario) apply(t *testing.T, stage string, at func() error) error {
	t.Helper()
	plan := mustPlan(t, s.engine, s.new, s.state)
	s.engine.swapHook = func(current string) error {
		if current == stage {
			return at()
		}
		return nil
	}
	defer func() { s.engine.swapHook = nil }()
	_, err := s.engine.Apply(s.new, plan, s.state)
	return err
}

func crash() error { return errCrash }

func (s *swapScenario) crashAt(t *testing.T, stage string) {
	t.Helper()
	if err := s.apply(t, stage, crash); !errors.Is(err, errCrash) {
		t.Fatalf("Apply error = %v, want the crash at %s", err, stage)
	}
}

func (s *swapScenario) replay() error { return s.engine.ReconcileInterruptedSwaps(s.new) }

// slot returns the path of the one transaction entry whose name starts with
// prefix.
func (s *swapScenario) slot(t *testing.T, prefix string) string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(s.engine.path(txnNamespaceDir), prefix+"*"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("transaction slot %s* = %v, %v; want exactly one", prefix, matches, err)
	}
	return matches[0]
}

func (s *swapScenario) txnEntries(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(s.engine.path(txnNamespaceDir))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// assertSettled checks that the live tree is revision's projection and that the
// transaction left nothing behind.
func (s *swapScenario) assertSettled(t *testing.T, revision BundleRevision) {
	t.Helper()
	assertContent(t, s.engine.path(swapFile), string(revision.Artifacts[0].Files[0].Content))
	state := s.state.Clone()
	assertActions(t, mustPlan(t, s.engine, revision, state), ActionNoop)
	if left := s.txnEntries(t); len(left) != 0 {
		t.Fatalf("transaction left %v", left)
	}
}

func TestReplayCompletesInterruptedSwap(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		stage     string
		committed bool
	}{
		{"before_first_rename", false},
		{"after_first_rename", false},
		{"after_second_rename", true},
		{"after_cleanup_mark", true},
	} {
		t.Run(test.stage, func(t *testing.T) {
			t.Parallel()
			s := newSwapScenario(t)
			s.crashAt(t, test.stage)
			if err := s.replay(); err != nil {
				t.Fatalf("replay: %v", err)
			}
			want := s.old
			if test.committed {
				want = s.new
			}
			s.assertSettled(t, want)
		})
	}
}

// A failure before the swap receipt exists is cleaned up by Apply itself; once
// it exists, staging belongs to replay.
func TestSwapReceiptDecidesWhoCleansStaging(t *testing.T) {
	t.Parallel()
	t.Run("before receipt", func(t *testing.T) {
		t.Parallel()
		s := newSwapScenario(t)
		s.crashAt(t, "before_receipt_publish")
		assertContent(t, s.engine.path(swapFile), "v1")
		for _, pattern := range []string{"stage-*", "swap-*", "backup-*"} {
			if left, _ := filepath.Glob(filepath.Join(s.engine.path(txnNamespaceDir), pattern)); len(left) != 0 {
				t.Fatalf("unreceipted swap left %v", left)
			}
		}
		if err := s.replay(); err != nil {
			t.Fatalf("replay: %v", err)
		}
		assertActions(t, mustPlan(t, s.engine, s.old, s.state), ActionNoop)
	})
	t.Run("after receipt", func(t *testing.T) {
		t.Parallel()
		s := newSwapScenario(t)
		s.crashAt(t, "before_first_rename")
		s.slot(t, "stage-")
		s.slot(t, "swap-")
		if err := s.replay(); err != nil {
			t.Fatalf("replay: %v", err)
		}
		s.assertSettled(t, s.old)
	})
}

func TestPlanDuringInterruptedSwapIsReadOnly(t *testing.T) {
	t.Parallel()
	s := newSwapScenario(t)
	s.crashAt(t, "after_first_rename")
	before := tree(t, s.engine.ManagedRoot)
	assertActions(t, mustPlan(t, s.engine, s.new, s.state), ActionUpdate)
	assertSameTree(t, before, tree(t, s.engine.ManagedRoot))
}

func TestFailedPublishKeepsPreviousTree(t *testing.T) {
	t.Parallel()
	s := newSwapScenario(t)
	err := s.apply(t, "after_first_rename", func() error {
		remove(t, s.slot(t, "stage-"))
		return nil
	})
	if err == nil {
		t.Fatal("Apply succeeded without a staged tree")
	}
	s.assertSettled(t, s.old)
}

// Deletion removes the receipt file first in the worst case, so a cleanup slot
// has to be resumable without it.
func TestReplayResumesInterruptedCleanup(t *testing.T) {
	t.Parallel()
	t.Run("backup", func(t *testing.T) {
		t.Parallel()
		s := newSwapScenario(t)
		s.crashAt(t, "after_cleanup_mark")
		remove(t, filepath.Join(s.slot(t, "cleanup-"), provenanceFileName))
		if err := s.replay(); err != nil {
			t.Fatalf("replay: %v", err)
		}
		s.assertSettled(t, s.new)
	})
	t.Run("staging", func(t *testing.T) {
		t.Parallel()
		s := newSwapScenario(t)
		s.crashAt(t, "before_first_rename")
		staged := s.slot(t, "stage-")
		cleanup := filepath.Join(filepath.Dir(staged), "cleanup-"+filepath.Base(staged))
		rename(t, staged, cleanup)
		remove(t, filepath.Join(cleanup, provenanceFileName))
		if err := s.replay(); err != nil {
			t.Fatalf("replay: %v", err)
		}
		s.assertSettled(t, s.old)
	})
}

func TestReplayRefusesTreesItCannotProveItOwns(t *testing.T) {
	t.Parallel()
	for name, corrupt := range map[string]func(*testing.T, *swapScenario){
		"staging without provenance": func(t *testing.T, s *swapScenario) {
			s.crashAt(t, "before_first_rename")
			remove(t, filepath.Join(s.slot(t, "stage-"), provenanceFileName))
		},
		"backup without provenance or staging": func(t *testing.T, s *swapScenario) {
			s.crashAt(t, "after_first_rename")
			remove(t, filepath.Join(s.slot(t, "backup-"), provenanceFileName))
			remove(t, s.slot(t, "stage-"))
		},
		"receipt naming a traversing transaction": func(t *testing.T, s *swapScenario) {
			s.crashAt(t, "after_first_rename")
			write(t, s.slot(t, "swap-"), `{"target":"skills/review","artifact_id":"review","txn_id":"../../../evil"}`)
		},
		"corrupt receipt": func(t *testing.T, s *swapScenario) {
			s.crashAt(t, "after_first_rename")
			write(t, s.slot(t, "swap-"), `{`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSwapScenario(t)
			corrupt(t, s)
			before := tree(t, s.engine.ManagedRoot)
			if err := s.replay(); !errors.Is(err, ErrBundleIntegrity) {
				t.Fatalf("replay error = %v, want ErrBundleIntegrity", err)
			}
			assertSameTree(t, before, tree(t, s.engine.ManagedRoot))
		})
	}
	t.Run("receipt outside the transaction directory", func(t *testing.T) {
		t.Parallel()
		s := newSwapScenario(t)
		s.crashAt(t, "after_first_rename")
		receipt := s.slot(t, "swap-")
		rename(t, receipt, s.engine.path("skills/"+filepath.Base(receipt)))
		before := tree(t, s.engine.ManagedRoot)
		if err := s.replay(); err != nil {
			t.Fatalf("replay: %v", err)
		}
		assertSameTree(t, before, tree(t, s.engine.ManagedRoot))
	})
}

func TestReplayPreservesBackupWhileLiveTargetIsOccupied(t *testing.T) {
	t.Parallel()
	for name, occupy := range map[string]func(*testing.T, *swapScenario){
		"file":      func(t *testing.T, s *swapScenario) { write(t, s.engine.path(swapTarget), "user") },
		"directory": func(t *testing.T, s *swapScenario) { write(t, s.engine.path(swapTarget+"/own"), "user") },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSwapScenario(t)
			err := s.apply(t, "after_first_rename", func() error { occupy(t, s); return nil })
			if !errors.Is(err, ErrUnmanagedCollision) {
				t.Fatalf("Apply error = %v, want ErrUnmanagedCollision", err)
			}
			before := tree(t, s.engine.ManagedRoot)
			if err := s.replay(); !errors.Is(err, ErrUnmanagedCollision) {
				t.Fatalf("replay error = %v, want ErrUnmanagedCollision", err)
			}
			assertSameTree(t, before, tree(t, s.engine.ManagedRoot))
			s.slot(t, "backup-")
			s.slot(t, "stage-")
			s.slot(t, "swap-")

			remove(t, s.engine.path(swapTarget))
			if err := s.replay(); err != nil {
				t.Fatalf("replay once clear: %v", err)
			}
			s.assertSettled(t, s.old)
		})
	}
}

// A drift repair republishes the same revision, so only the per-swap token
// tells the staged tree apart from a live copy carrying the old receipt.
func TestCopiedProvenanceDoesNotCommitSameRevisionSwap(t *testing.T) {
	t.Parallel()
	s := newSwapScenario(t)
	s.new = s.old
	receipt := read(t, s.engine.path(swapTarget+"/"+provenanceFileName))
	write(t, s.engine.path(swapFile), "drifted")
	s.crashAt(t, "after_first_rename")
	remove(t, s.slot(t, "stage-"))
	write(t, s.engine.path(swapFile), "v1")
	write(t, s.engine.path(swapTarget+"/"+provenanceFileName), receipt)

	if err := s.replay(); !errors.Is(err, ErrUnmanagedCollision) {
		t.Fatalf("replay error = %v, want ErrUnmanagedCollision", err)
	}
	assertContent(t, filepath.Join(s.slot(t, "backup-"), "SKILL.md"), "drifted")
}
