package harnesssync

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// replaceLive moves the approved directory aside (keeping it alive, so its file
// identity cannot be recycled) and puts an unmanaged one in its place.
func replaceLive(t *testing.T, s *swapScenario, copyReceipt bool) {
	t.Helper()
	live, aside := s.engine.path(swapTarget), filepath.Join(t.TempDir(), "approved")
	receipt := read(t, filepath.Join(live, provenanceFileName))
	rename(t, live, aside)
	write(t, filepath.Join(live, "SKILL.md"), "v1")
	if copyReceipt {
		write(t, filepath.Join(live, provenanceFileName), receipt)
	}
}

func TestSwapIsBoundToTheDirectoryApprovedByThePlan(t *testing.T) {
	t.Parallel()
	for _, point := range []string{"after plan", "before first rename"} {
		for name, copyReceipt := range map[string]bool{"unmanaged directory": false, "copied provenance": true} {
			t.Run(point+"/"+name, func(t *testing.T) {
				t.Parallel()
				s := newSwapScenario(t)
				var replacement map[string]string
				swap := func() error {
					replaceLive(t, s, copyReceipt)
					replacement = tree(t, s.engine.path(swapTarget))
					return nil
				}
				var err error
				if point == "after plan" {
					s.engine.afterPlanDeriveHook = swap
					err = s.apply(t, "", nil)
				} else {
					err = s.apply(t, "before_first_rename", swap)
				}
				if !errors.Is(err, ErrUnmanagedCollision) {
					t.Fatalf("Apply error = %v, want ErrUnmanagedCollision", err)
				}
				assertSameTree(t, replacement, tree(t, s.engine.path(swapTarget)))
				if left := s.txnEntries(t); len(left) != 0 {
					t.Fatalf("refused swap left %v", left)
				}
			})
		}
	}
}

// capture crashes right after the first rename, having put capture's entry at
// the live target just before it.
func (s *swapScenario) capture(t *testing.T, replace func()) {
	t.Helper()
	plan := mustPlan(t, s.engine, s.new, s.state)
	s.engine.swapHook = func(stage string) error {
		switch stage {
		case "before_first_rename":
			replace()
		case "after_first_rename":
			return errCrash
		}
		return nil
	}
	defer func() { s.engine.swapHook = nil }()
	if _, err := s.engine.Apply(s.new, plan, s.state); !errors.Is(err, errCrash) {
		t.Fatalf("Apply error = %v, want the injected crash", err)
	}
}

func TestReplayRestoresCapturedReplacementDirectory(t *testing.T) {
	t.Parallel()
	s := newSwapScenario(t)
	var replacement map[string]string
	s.capture(t, func() {
		replaceLive(t, s, false)
		write(t, s.engine.path(swapTarget+"/own"), "user")
		replacement = tree(t, s.engine.path(swapTarget))
	})
	if err := s.replay(); err != nil {
		t.Fatalf("replay: %v", err)
	}
	assertSameTree(t, replacement, tree(t, s.engine.path(swapTarget)))
	if left := s.txnEntries(t); len(left) != 0 {
		t.Fatalf("transaction left %v", left)
	}
}

// A captured file or link is moved back as an opaque entry: never followed,
// never deleted.
func TestReplayRestoresCapturedNonDirectory(t *testing.T) {
	t.Parallel()
	for _, kind := range append([]string{"file"}, linkKinds...) {
		for _, blocked := range []bool{false, true} {
			name := kind
			if blocked {
				name += " blocked first"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				s := newSwapScenario(t)
				outside := t.TempDir()
				write(t, filepath.Join(outside, "sentinel"), "untouched")
				live := s.engine.path(swapTarget)
				var captured os.FileInfo
				s.capture(t, func() {
					rename(t, live, filepath.Join(t.TempDir(), "approved"))
					if kind == "file" {
						write(t, live, "user")
					} else {
						link(t, kind, outside, live)
					}
					var err error
					if captured, err = os.Lstat(live); err != nil {
						t.Fatal(err)
					}
				})
				if blocked {
					write(t, live, "blocker")
					if err := s.replay(); !errors.Is(err, ErrUnmanagedCollision) {
						t.Fatalf("blocked replay error = %v, want ErrUnmanagedCollision", err)
					}
					assertContent(t, live, "blocker")
					s.slot(t, "backup-")
					remove(t, live)
				}
				// The first replay restores the entry; with an unrelated
				// non-directory live, a second one retires stage and receipt.
				for range 2 {
					if err := s.replay(); err != nil {
						t.Fatalf("replay: %v", err)
					}
				}
				restored, err := os.Lstat(live)
				if err != nil || restored.Mode().Type() != captured.Mode().Type() {
					t.Fatalf("restored entry = %v, %v; want type %v", restored, err, captured.Mode().Type())
				}
				assertContent(t, filepath.Join(outside, "sentinel"), "untouched")
				if left := s.txnEntries(t); len(left) != 0 {
					t.Fatalf("transaction left %v", left)
				}
				switch kind {
				case "file":
					assertContent(t, live, "user")
					assertActions(t, mustPlan(t, s.engine, s.new, s.state), ActionConflict)
				default:
					if _, err := s.engine.Apply(s.new, SyncPlan{
						RevisionID: s.new.ID, Revision: s.new.Revision, ManifestSHA256: s.new.ManifestSHA256,
					}, s.state); !errors.Is(err, ErrUnsafePath) {
						t.Fatalf("Apply over the restored link error = %v, want ErrUnsafePath", err)
					}
				}
			})
		}
	}
}
