package agentswitch

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/gitrepo"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

// newLaunchedSwitch is newSwitch over a worktree whose source Run holds the
// writer lock with a launched process; stopping it journals the stop receipt
// that a resumed switch must find.
func newLaunchedSwitch(t *testing.T) *switchFixture {
	t.Helper()
	ctx := context.Background()
	f := newSwitch(t)
	repo := gitrepo.New(t)
	identity := statetest.RegisterWorktree(t, f.store, repo.Dir)
	f.req.WorktreePath, f.req.LocalWorktreeID = repo.Dir, identity.WorktreeID
	statetest.AdmitWriter(t, f.store, state.AdmissionJournal{ClaimID: f.req.ClaimID, WorktreeID: identity.WorktreeID}, f.req.FromRunID)
	if err := f.store.SetWriterLaunch(ctx, identity.WorktreeID, f.req.FromRunID, f.req.ClaimID, true); err != nil {
		t.Fatal(err)
	}
	f.deps.Stop = func(ctx context.Context) (StopProof, error) {
		f.stops++
		return f.proof, f.store.RecordWriterStop(ctx, state.WorktreeRelease{
			WorktreeID: identity.WorktreeID, OwnerRunID: f.req.FromRunID, ClaimID: f.req.ClaimID,
			OSMechanism: f.proof.OsMechanism, Pid: 4242,
		})
	}
	return f
}

// restart reopens the state store as a restarted daemon would.
func (f *switchFixture) restart(t *testing.T) {
	t.Helper()
	path := f.store.Path()
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	f.store = statetest.OpenAt(t, path)
	f.deps.Store = f.store
}

// crashOnInstall dies between the install marker write and its SQLite commit.
type crashOnInstall struct{ *state.Store }

func (s crashOnInstall) RecordSwitchSeedAttempt(ctx context.Context, attempt state.SwitchSeedAttempt) error {
	if attempt.State == "installed" {
		panic("daemon crash")
	}
	return s.Store.RecordSwitchSeedAttempt(ctx, attempt)
}

func TestSwitchInterruptedAfterInstallRecoversFromItsMarker(t *testing.T) {
	t.Parallel()
	f := newLaunchedSwitch(t)
	f.deps.Store = crashOnInstall{f.store}
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("switch did not reach the install commit")
			}
		}()
		_, _ = f.execute()
	}()
	if f.fence(t) != f.req.SwitchID {
		t.Fatal("interrupted switch lost its fence")
	}
	f.restart(t)

	result, err := f.execute()
	if err != nil {
		t.Fatal(err)
	}
	if got := result.Fidelity; !got.Installed || got.SeededTargetSession != "seeded-1" || got.Losses != f.converter.conversion.Losses {
		t.Fatalf("recovered fidelity = %+v", got)
	}
	attempt, err := f.store.SwitchSeedAttempt(context.Background(), f.req.SwitchID)
	if err != nil || attempt.State != "installed" {
		t.Fatalf("attempt = %+v, %v", attempt, err)
	}
	if f.stops != 1 || f.converter.calls != 1 || f.fence(t) != "" {
		t.Fatalf("stops %d, conversions %d, fence %q", f.stops, f.converter.calls, f.fence(t))
	}
}

func TestCompletedSwitchReplaysWithoutStoppingOrConvertingAgain(t *testing.T) {
	t.Parallel()
	tests := map[string]func(c *fakeConverter){
		"installed":   func(*fakeConverter) {},
		"constructed": func(c *fakeConverter) { c.err = ErrNoTransferableConversation },
	}
	for name, arrange := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newLaunchedSwitch(t)
			arrange(f.converter)
			first, err := f.execute()
			if err != nil {
				t.Fatal(err)
			}
			dirty := filepath.Join(f.req.WorktreePath, "work-in-progress")
			if err := os.WriteFile(dirty, []byte("target edits"), 0o600); err != nil {
				t.Fatal(err)
			}
			f.restart(t)

			second, err := f.execute()
			if err != nil {
				t.Fatal(err)
			}
			if second.Fidelity != first.Fidelity || second.StopProof != first.StopProof ||
				second.MarkerPath != first.MarkerPath || second.SeedPath != first.SeedPath {
				t.Fatalf("replay = %+v, first = %+v", second, first)
			}
			if f.stops != 1 || f.converter.calls != 1 {
				t.Fatalf("stops %d, conversions %d", f.stops, f.converter.calls)
			}
			if content, err := os.ReadFile(dirty); err != nil || string(content) != "target edits" {
				t.Fatalf("dirty file = %q, %v", content, err)
			}
		})
	}
}

// seedAttempt stores the durable attempt of an earlier execution of this switch
// that got as far as proving the stop.
func (f *switchFixture) seedAttempt(t *testing.T) {
	t.Helper()
	proof, err := json.Marshal(f.proof)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.store.RecordSwitchSeedAttempt(context.Background(), state.SwitchSeedAttempt{
		SwitchID: f.req.SwitchID, StagingDir: f.staging(), TargetKind: f.req.TargetKind, StopProofJSON: string(proof),
		LocalWorktreeID: f.req.LocalWorktreeID, ControlWorktreeID: f.req.WorktreeID,
		FromRunID: f.req.FromRunID, ClaimID: f.req.ClaimID, State: "stop_proven",
	}); err != nil {
		t.Fatal(err)
	}
}

func TestResumeRefusesAnAttemptBoundElsewhere(t *testing.T) {
	t.Parallel()
	tests := map[string]func(r *Request){
		"control worktree":  func(r *Request) { r.WorktreeID = uuid.NewString() },
		"physical worktree": func(r *Request) { r.LocalWorktreeID = "another-worktree" },
		"source run":        func(r *Request) { r.FromRunID = "run-b" },
		"target kind":       func(r *Request) { r.TargetKind = "omp" },
		"claim":             func(r *Request) { r.ClaimID = "claim-b" },
	}
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newLaunchedSwitch(t)
			if _, err := f.deps.Stop(context.Background()); err != nil {
				t.Fatal(err)
			}
			f.seedAttempt(t)
			change(&f.req)
			if _, err := f.execute(); err == nil {
				t.Fatal("resumed against a different binding")
			}
			if f.stops != 1 || f.converter.calls != 0 {
				t.Fatalf("stops %d, conversions %d", f.stops, f.converter.calls)
			}
		})
	}
}

func TestResumeRequiresTheDurableStopReceipt(t *testing.T) {
	t.Parallel()
	tests := map[string]func(t *testing.T, f *switchFixture){
		// The cached proof alone, with no journaled stop.
		"no receipt": func(*testing.T, *switchFixture) {},
		"receipt of another mechanism": func(t *testing.T, f *switchFixture) {
			if _, err := f.deps.Stop(context.Background()); err != nil {
				t.Fatal(err)
			}
			f.proof.OsMechanism = "windows_job_object"
		},
	}
	for name, arrange := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newLaunchedSwitch(t)
			arrange(t, f)
			f.seedAttempt(t)
			if _, err := f.execute(); !errors.Is(err, ErrStopUnproven) {
				t.Fatalf("err = %v", err)
			}
			if f.converter.calls != 0 {
				t.Fatal("seeded from an unverified cached proof")
			}
		})
	}
}

type brokenQuarantine struct{ *state.Store }

func (brokenQuarantine) HasQuarantineTombstoneUpTo(context.Context, string, int64) (bool, error) {
	return false, errors.New("database is locked")
}

func TestResumedConstructedSeedHonoursQuarantine(t *testing.T) {
	t.Parallel()
	// first runs a constructed switch whose seed covers room events up to 5.
	first := func(t *testing.T) (*switchFixture, Result) {
		f := newLaunchedSwitch(t)
		f.deps.Converter = nil
		f.req.WorkroomID, f.req.RoomSeqCut = uuid.NewString(), 5
		f.req.Context.RoomTurns = []string{"later quarantined turn"}
		result, err := f.execute()
		if err != nil {
			t.Fatal(err)
		}
		return f, result
	}

	t.Run("a tombstone inside the cut evicts the stale seed", func(t *testing.T) {
		t.Parallel()
		f, before := first(t)
		if err := f.store.SaveWorkroomCursorWithTombstones(context.Background(), f.req.WorkroomID, 6, 1,
			[]state.QuarantineTombstone{{EventSeq: 3}}); err != nil {
			t.Fatal(err)
		}
		f.req.Context.RoomTurns = nil
		after, err := f.execute()
		if err != nil {
			t.Fatal(err)
		}
		if after.Fidelity.SeededTargetSession == before.Fidelity.SeededTargetSession {
			t.Fatal("quarantined seed was reused")
		}
		seed, err := os.ReadFile(after.SeedPath)
		if err != nil || string(seed) == "" || f.stops != 1 {
			t.Fatalf("rebuilt seed %q, %v, stops %d", seed, err, f.stops)
		}
		if strings.Contains(string(seed), "later quarantined turn") {
			t.Fatalf("quarantined turn survived: %s", seed)
		}
	})

	t.Run("a lookup error fails closed", func(t *testing.T) {
		t.Parallel()
		f, _ := first(t)
		f.deps.Store = brokenQuarantine{f.store}
		if result, err := f.execute(); err == nil || result.SeedPath != "" {
			t.Fatalf("result = %+v, err = %v", result, err)
		}
	})
}
