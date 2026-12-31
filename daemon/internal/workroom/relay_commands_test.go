package workroom

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

// commandProbe is a relay whose executions, acks and steer settlements are
// recorded. execErr is the handler's result.
type commandProbe struct {
	*Relay
	store       *state.Store
	executed    int
	execErr     error
	outcomes    []string
	settled     []string
	settlements []SteerSettlement
}

func probeOn(store *state.Store, relayStore Store) *commandProbe {
	probe := &commandProbe{Relay: NewRelay(roomID, relayStore, newSink()), store: store}
	probe.SetRunFenceLookup(func(string) (string, bool) { return claimID, true })
	probe.SetCommandResultHandler(func(context.Context, Command) (string, error) {
		probe.executed++
		return "turn-verified", probe.execErr
	})
	probe.SetOutcomeCommandAcknowledger(func(_ context.Context, _ Command, outcome string) error {
		probe.outcomes = append(probe.outcomes, outcome)
		return nil
	})
	probe.SetSteerSettler(func(_ context.Context, outcome string, settlement SteerSettlement) error {
		probe.settled = append(probe.settled, outcome)
		probe.settlements = append(probe.settlements, settlement)
		return nil
	})
	return probe
}

func newProbe(t *testing.T) *commandProbe {
	t.Helper()
	store := statetest.Open(t)
	return probeOn(store, store)
}

func (p *commandProbe) apply(command map[string]any) error {
	return p.ApplyCommand(context.Background(), marshal(command))
}

func (p *commandProbe) receipt(t *testing.T, n int64) string {
	t.Helper()
	receipt, _, _, err := p.store.CommandReceiptDetail(context.Background(), runID, n, commandUUID(n))
	if err != nil {
		t.Fatal(err)
	}
	return receipt
}

func (p *commandProbe) assertUntouched(t *testing.T, n int64) {
	t.Helper()
	if p.executed != 0 || len(p.outcomes) != 0 || len(p.settled) != 0 || p.receipt(t, n) != "" {
		t.Fatalf("command was processed: executed=%d acks=%q settled=%q receipt=%q", p.executed, p.outcomes, p.settled, p.receipt(t, n))
	}
}

func TestReplayedCommandExecutesOnceAndReAcksStoredOutcome(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		outcome string
		n       int64
		execErr error
	}{
		{"applied", 11, nil},
		{"rejected", 12, errors.New("no such turn")},
		{"unknown", 13, ErrTransportUncertain},
	} {
		t.Run(tc.outcome, func(t *testing.T) {
			t.Parallel()
			probe := newProbe(t)
			probe.execErr = tc.execErr
			if err := probe.apply(abortCommand(tc.n)); !errors.Is(err, tc.execErr) {
				t.Fatalf("first delivery: %v", err)
			}
			if err := probe.apply(abortCommand(tc.n)); err != nil {
				t.Fatalf("replay: %v", err)
			}
			want := []string{tc.outcome, tc.outcome}
			if probe.executed != 1 || !slices.Equal(probe.outcomes, want) {
				t.Fatalf("executed=%d acks=%q, want 1 and %q", probe.executed, probe.outcomes, want)
			}
		})
	}
}

func TestConcurrentDuplicateLeavesTheLiveExecutorAlone(t *testing.T) {
	t.Parallel()
	winner := newProbe(t)
	running, release := make(chan struct{}), make(chan struct{})
	winner.SetCommandResultHandler(func(context.Context, Command) (string, error) {
		close(running)
		<-release
		return "", nil
	})
	command := abortCommand(21)
	done := make(chan error, 1)
	go func() { done <- winner.apply(command) }()
	<-running

	other := probeOn(winner.store, winner.store)
	for _, loser := range []*Relay{winner.Relay, other.Relay} {
		if err := loser.ApplyCommand(context.Background(), marshal(command)); err != nil {
			t.Fatalf("duplicate: %v", err)
		}
	}
	if len(other.outcomes) != 0 || other.executed != 0 {
		t.Fatalf("duplicate acted: executed=%d acks=%q", other.executed, other.outcomes)
	}
	if got := winner.receipt(t, 21); got != "admitted" {
		t.Fatalf("receipt while the winner runs = %q", got)
	}

	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := winner.receipt(t, 21); got != "applied" || !slices.Equal(winner.outcomes, []string{"applied"}) {
		t.Fatalf("receipt = %q acks = %q", got, winner.outcomes)
	}
}

func TestRunFenceIsDurableFromAdmission(t *testing.T) {
	t.Parallel()
	probe := newProbe(t)
	fence := func() string {
		claim, _ := probe.store.CommandReceiptFenceFor(context.Background(), runID, 14, commandUUID(14))
		return claim
	}
	var duringExecution string
	probe.SetCommandResultHandler(func(context.Context, Command) (string, error) {
		duringExecution = fence()
		return "", nil
	})
	lost := errors.New("ack lost")
	probe.SetOutcomeCommandAcknowledger(func(context.Context, Command, string) error { return lost })

	if err := probe.apply(abortCommand(14)); !errors.Is(err, lost) {
		t.Fatalf("err = %v", err)
	}
	if duringExecution != claimID || fence() != claimID {
		t.Fatalf("fence during execution = %q, after lost ack = %q", duringExecution, fence())
	}
}

func TestCommandAbandonedByACrashSettlesUnknownWithoutReExecution(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		command map[string]any
		n       int64
		ack     string
		settled []string
	}{
		{command: abortCommand(31), n: 31, ack: "unknown"},
		{command: steerCommand(32, 1, "go"), n: 32, ack: "", settled: []string{SteerOutcomeUnknown}},
	} {
		t.Run(tc.command["kind"].(string), func(t *testing.T) {
			t.Parallel()
			probe := newProbe(t)
			if _, _, err := probe.store.AdmitCommandReceiptWithFence(context.Background(), runID, tc.n, commandUUID(tc.n), claimID); err != nil {
				t.Fatal(err)
			}

			if err := probe.apply(tc.command); err != nil {
				t.Fatal(err)
			}

			if probe.executed != 0 || probe.receipt(t, tc.n) != "unknown" {
				t.Fatalf("executed=%d receipt=%q", probe.executed, probe.receipt(t, tc.n))
			}
			if !slices.Equal(probe.outcomes, []string{tc.ack}) || !slices.Equal(probe.settled, tc.settled) {
				t.Fatalf("acks=%q settled=%q", probe.outcomes, probe.settled)
			}
			if tc.settled != nil && probe.settlements[0].TurnID != "turn-target" {
				t.Fatalf("settlement = %+v", probe.settlements[0])
			}
		})
	}
}
