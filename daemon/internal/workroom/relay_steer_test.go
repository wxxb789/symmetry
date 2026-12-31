package workroom

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func TestSteerSettlesTheOutcomeOfItsExecution(t *testing.T) {
	t.Parallel()
	for i, tc := range []struct {
		name    string
		execErr error
		outcome string
	}{
		{"delivered", nil, SteerOutcomeApplied},
		{"transport uncertain", ErrTransportUncertain, SteerOutcomeUnknown},
		{"timed out", context.DeadlineExceeded, SteerOutcomeUnknown},
		{"definite failure", errors.New("turn cannot steer"), SteerOutcomeNotApplied},
	} {
		n := int64(41 + i)
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			probe := newProbe(t)
			probe.execErr = tc.execErr

			if err := probe.apply(steerCommand(n, 3, "go")); !errors.Is(err, tc.execErr) {
				t.Fatalf("err = %v", err)
			}

			want := SteerSettlement{RunID: runID, CommandID: commandUUID(n), TurnID: "turn-verified", CoveredRoomSeq: 3, ClaimID: claimID}
			if !slices.Equal(probe.settled, []string{tc.outcome}) || probe.settlements[0] != want {
				t.Fatalf("settled %q %+v, want %q %+v", probe.settled, probe.settlements, tc.outcome, want)
			}
			// The delivery ack of a steer never carries an outcome.
			if !slices.Equal(probe.outcomes, []string{""}) {
				t.Fatalf("acks = %q", probe.outcomes)
			}
		})
	}
}

func TestSettledSteerReplaysAfterRunOwnershipIsGone(t *testing.T) {
	t.Parallel()
	probe := newProbe(t)
	if err := probe.apply(steerCommand(51, 3, "go")); err != nil {
		t.Fatal(err)
	}
	probe.SetCommandOwnershipChecker(func(string) bool { return false })

	if err := probe.apply(steerCommand(51, 3, "go")); err != nil {
		t.Fatal(err)
	}

	if probe.executed != 1 || len(probe.settlements) != 2 || probe.settlements[1] != probe.settlements[0] ||
		!slices.Equal(probe.settled, []string{SteerOutcomeApplied, SteerOutcomeApplied}) {
		t.Fatalf("executed=%d settled=%q %+v", probe.executed, probe.settled, probe.settlements)
	}
}

func TestSteerSettlementIsNeverSentUnfencedOrUncovered(t *testing.T) {
	t.Parallel()
	t.Run("no run fence", func(t *testing.T) {
		t.Parallel()
		probe := newProbe(t)
		probe.SetRunFenceLookup(nil)
		if err := probe.apply(steerCommand(61, 3, "go")); err == nil {
			t.Fatal("unfenced settlement was not reported")
		}
		if len(probe.settled) != 0 {
			t.Fatalf("settled = %q", probe.settled)
		}
	})
	t.Run("applied without a covered sequence", func(t *testing.T) {
		t.Parallel()
		probe := newProbe(t)
		// The wire schema requires covered_room_seq, so bypass decoding.
		command := Command{RunID: runID, CommandSeq: 62, ID: commandUUID(62), Kind: "steer", Payload: marshal(map[string]any{"target_turn_id": "turn-target"})}
		if err := probe.applyCommand(context.Background(), command); err == nil {
			t.Fatal("uncovered applied settlement was not reported")
		}
		if len(probe.settled) != 0 {
			t.Fatalf("settled = %q", probe.settled)
		}
	})
}
