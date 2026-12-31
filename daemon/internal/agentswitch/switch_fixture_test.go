package agentswitch

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"

	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

type fakeConverter struct {
	unavailable bool
	conversion  Conversion
	err         error
	calls       int
	dir         string
	staging     string
}

func (f *fakeConverter) Available(string) bool { return !f.unavailable }

func (f *fakeConverter) Continue(_ context.Context, dir string, _ Source, _, staging string) (Conversion, error) {
	f.calls++
	f.dir, f.staging = dir, staging
	return f.conversion, f.err
}

// switchFixture is one claude_code to codex switch over a real state store with
// a capable converter and a proven stop.
type switchFixture struct {
	store     *state.Store
	converter *fakeConverter
	proof     StopProof
	stops     int
	deps      Deps
	req       Request
}

func newSwitch(t *testing.T) *switchFixture {
	t.Helper()
	f := &switchFixture{
		store: statetest.Open(t),
		converter: &fakeConverter{conversion: Conversion{
			Converted: true, Installed: true, Loaded: true, SeededTargetSession: "seeded-1",
			Losses: Losses{RoleFlattened: 2, TruncatedToolOutput: 1},
		}},
		proof: StopProof{RunId: "run-a", ClaimId: "claim-a", OsMechanism: "linux_process_group", WaitStopped: true},
	}
	f.req = Request{
		SwitchID:        uuid.NewString(),
		WorktreeID:      uuid.NewString(),
		LocalWorktreeID: "physical-worktree",
		WorktreePath:    t.TempDir(),
		TargetKind:      "codex",
		FromRunID:       f.proof.RunId,
		ClaimID:         f.proof.ClaimId,
		Source:          Source{Provider: "claude_code", ID: "session-a"},
		Context:         ContextInputs{Attribution: "dev", Contract: "ship it"},
		AbortedTools:    1,
	}
	f.deps = Deps{
		Store:       f.store,
		Converter:   f.converter,
		StagingRoot: t.TempDir(),
		Stop: func(context.Context) (StopProof, error) {
			f.stops++
			return f.proof, nil
		},
	}
	return f
}

func (f *switchFixture) execute() (Result, error) {
	return Execute(context.Background(), f.deps, f.req)
}

func (f *switchFixture) staging() string {
	return filepath.Join(f.deps.StagingRoot, f.req.SwitchID)
}

// fence returns the switch id holding the local worktree lock, "" when free.
func (f *switchFixture) fence(t *testing.T) string {
	t.Helper()
	lock, err := f.store.LocalWorktreeLock(context.Background(), f.req.LocalWorktreeID)
	if err != nil {
		t.Fatal(err)
	}
	if lock == nil {
		return ""
	}
	return lock.SwitchID
}

func exists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Lstat(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return err == nil
}
