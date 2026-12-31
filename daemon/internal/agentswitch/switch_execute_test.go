package agentswitch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/wxxb789/symmetry/daemon/internal/egress"
	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/gitrepo"
)

func TestSwitchInstallsTheConvertedSession(t *testing.T) {
	t.Parallel()
	f := newSwitch(t)
	result, err := f.execute()
	if err != nil {
		t.Fatal(err)
	}
	want := Fidelity{Converted: true, Installed: true, Loaded: true, SeededTargetSession: "seeded-1", Losses: f.converter.conversion.Losses}
	if result.Fidelity != want || result.StopProof != f.proof || result.RolledBack || result.Blocked {
		t.Fatalf("result = %+v", result)
	}
	if f.converter.dir != f.req.WorktreePath || f.converter.staging != f.staging() {
		t.Fatalf("converter ran in %q into %q", f.converter.dir, f.converter.staging)
	}
	if marker, err := Reconcile(f.staging(), f.req.SwitchID); err != nil || marker.SeededTargetSession != "seeded-1" {
		t.Fatalf("marker = %+v, %v", marker, err)
	}
	if fence := f.fence(t); fence != "" {
		t.Fatalf("switch fence still held by %q", fence)
	}
}

func TestSwitchIsBlockedWithoutAStopProofForThisRun(t *testing.T) {
	t.Parallel()
	tests := map[string]func(f *switchFixture){
		"no stop function": func(f *switchFixture) { f.deps.Stop = nil },
		"stop fails": func(f *switchFixture) {
			f.deps.Stop = func(context.Context) (StopProof, error) { return StopProof{}, errors.New("process survived") }
		},
		"not wait-stopped":     func(f *switchFixture) { f.proof.WaitStopped = false },
		"unknown mechanism":    func(f *switchFixture) { f.proof.OsMechanism = "exit_code" },
		"proof of other run":   func(f *switchFixture) { f.proof.RunId = "run-b" },
		"proof of other claim": func(f *switchFixture) { f.proof.ClaimId = "claim-b" },
	}
	for name, arrange := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newSwitch(t)
			arrange(f)
			result, err := f.execute()
			if !errors.Is(err, ErrStopUnproven) || !result.Blocked || result.RolledBack {
				t.Fatalf("result = %+v, err = %v", result, err)
			}
			if f.converter.calls != 0 || exists(t, f.staging()) {
				t.Fatal("seeded without a stop proof")
			}
			if fence := f.fence(t); fence != f.req.SwitchID {
				t.Fatalf("switch fence = %q, want it kept", fence)
			}
		})
	}
}

func TestSwitchRollsBackAnUnprovenConversion(t *testing.T) {
	t.Parallel()
	tests := map[string]func(c *fakeConverter){
		"converter fails":          func(c *fakeConverter) { c.err = errors.New("ccc crashed") },
		"not converted":            func(c *fakeConverter) { c.conversion.Converted = false },
		"not installed":            func(c *fakeConverter) { c.conversion.Installed = false },
		"exit zero without load":   func(c *fakeConverter) { c.conversion.Loaded = false },
		"no seeded target session": func(c *fakeConverter) { c.conversion.SeededTargetSession = "" },
	}
	for name, arrange := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newSwitch(t)
			arrange(f.converter)
			result, err := f.execute()
			if err == nil || !result.RolledBack || result.Fidelity.Error == "" || result.Fidelity.Loaded {
				t.Fatalf("result = %+v, err = %v", result, err)
			}
			if exists(t, f.staging()) || f.fence(t) != "" {
				t.Fatal("rollback left staging or the switch fence")
			}
		})
	}
}

func TestSwitchFallsBackToAnHonestConstructedSeed(t *testing.T) {
	t.Parallel()
	tests := map[string]func(f *switchFixture){
		"no converter":                  func(f *switchFixture) { f.deps.Converter = nil },
		"converter unavailable":         func(f *switchFixture) { f.converter.unavailable = true },
		"target without ccc":            func(f *switchFixture) { f.req.TargetKind = "unknown_harness" },
		"source without ccc":            func(f *switchFixture) { f.req.Source.Provider = "unknown_harness" },
		"no transferable conversation":  func(f *switchFixture) { f.converter.err = ErrNoTransferableConversation },
		"ccc missing at conversion":     func(f *switchFixture) { f.converter.err = ErrCCCMissing },
		"negative aborted tool counter": func(f *switchFixture) { f.deps.Converter, f.req.AbortedTools = nil, -3 },
	}
	for name, arrange := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newSwitch(t)
			arrange(f)
			result, err := f.execute()
			if err != nil {
				t.Fatal(err)
			}
			got := result.Fidelity
			want := Losses{FallbackConstructed: 1, AbortedPartialTool: max(f.req.AbortedTools, 0)}
			if got.Converted || got.Installed || got.Loaded || got.Losses != want {
				t.Fatalf("fidelity = %+v", got)
			}
			digest, ok := strings.CutPrefix(got.SeededTargetSession, "constructed:")
			if !ok || len(digest) != 16 {
				t.Fatalf("seeded id = %q", got.SeededTargetSession)
			}
			if result.MarkerPath != "" || exists(t, filepath.Join(f.staging(), MarkerName)) || !exists(t, result.SeedPath) {
				t.Fatalf("marker %q, seed %q", result.MarkerPath, result.SeedPath)
			}
			if f.fence(t) != "" {
				t.Fatal("switch fence still held")
			}
		})
	}
}

func TestConstructedSeedCarriesGitStateWithoutSecrets(t *testing.T) {
	t.Parallel()
	const detected = "ghp_0123456789abcdefghijklmnopqrstuvwxyz"
	const enrolled = "enrolled-instance-credential-7f3a"
	repo := gitrepo.New(t)
	repo.Write(t, "README.md", "token "+detected+"\n")
	f := newSwitch(t)
	f.deps.Converter = nil
	f.deps.GitStatus = GitStatus
	f.deps.Boundary = egress.New(scrubber.NewRegistry())
	if err := f.deps.Boundary.Register([]string{enrolled}); err != nil {
		t.Fatal(err)
	}
	f.req.WorktreePath = repo.Dir
	f.req.Context = ContextInputs{Attribution: enrolled, Contract: "use " + detected, Plan: []string{enrolled}, RoomTurns: []string{detected}}

	result, err := f.execute()
	if err != nil {
		t.Fatal(err)
	}
	seed, err := os.ReadFile(result.SeedPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{detected, enrolled} {
		if strings.Contains(string(seed), secret) {
			t.Fatalf("seed leaks a secret:\n%s", seed)
		}
	}
	if head := repo.Head(t); !strings.Contains(string(seed), head) || !strings.Contains(string(seed), "README.md") {
		t.Fatalf("seed lacks the post-stop git state:\n%s", seed)
	}
}

func TestSwitchRefusesAWorktreeFencedByAnotherSwitch(t *testing.T) {
	t.Parallel()
	f := newSwitch(t)
	other := uuid.NewString()
	claimed, err := f.store.ClaimLocalWorktreeLock(context.Background(), f.req.LocalWorktreeID, f.req.FromRunID, "", other)
	if err != nil || !claimed {
		t.Fatalf("claim = %v, %v", claimed, err)
	}
	if _, err := f.execute(); !errors.Is(err, ErrWorktreeBusy) {
		t.Fatalf("err = %v", err)
	}
	if f.stops != 0 || f.fence(t) != other {
		t.Fatal("foreign fence was disturbed")
	}
}

func TestSwitchRunsOnceAtATimePerSwitch(t *testing.T) {
	t.Parallel()
	f := newSwitch(t)
	stopping, release := make(chan struct{}), make(chan struct{})
	first := f.deps
	first.Stop = func(context.Context) (StopProof, error) {
		close(stopping)
		<-release
		return f.proof, nil
	}
	done := make(chan error, 1)
	go func() {
		_, err := Execute(context.Background(), first, f.req)
		done <- err
	}()
	<-stopping
	_, err := f.execute()
	close(release)
	if !errors.Is(err, ErrWorktreeBusy) || f.stops != 0 {
		t.Fatalf("concurrent execution: err = %v, stops = %d", err, f.stops)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
