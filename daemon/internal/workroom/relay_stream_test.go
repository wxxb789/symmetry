package workroom

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func chunkFrame(turn string, seq int64) []byte {
	return marshal(map[string]any{"run_id": runID, "turn_id": turn, "chunk_seq": seq, "text": "x"})
}

func startedFrame(run, turn string) []byte {
	return marshal(map[string]any{"run_id": run, "turn_id": turn, "room_seq": 0, "state_version": 0, "redaction_version": 0})
}

func endedFrame(run, turn string) []byte {
	return marshal(map[string]any{"run_id": run, "turn_id": turn, "outcome": "no_reply"})
}

func TestTokenChunksApplyContiguouslyAndOnlyToActiveTurns(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	relay, sink := newRelay(t)
	if err := relay.ApplyJoin(ctx, marshal(snapshotJoin(0, 0, []Turn{{RunID: runID, TurnID: "live"}}))); err != nil {
		t.Fatal(err)
	}
	sink.take()

	for _, step := range []struct {
		name    string
		turn    string
		seq     int64
		want    error
		applied []string
	}{
		{name: "a stream joined midway starts at any seq", turn: "live", seq: 3, applied: []string{"chunk live 3 x"}},
		{name: "duplicate", turn: "live", seq: 3},
		{name: "older", turn: "live", seq: 2},
		{name: "gap", turn: "live", seq: 5, want: ErrChunkGap},
		{name: "next", turn: "live", seq: 4, applied: []string{"chunk live 4 x"}},
		{name: "inactive turn", turn: "settled", seq: 1, want: ErrInactiveTurn},
	} {
		if err := relay.ApplyChunk(ctx, chunkFrame(step.turn, step.seq)); !errors.Is(err, step.want) {
			t.Fatalf("%s: err = %v, want %v", step.name, err, step.want)
		}
		if got := sink.take(); !slices.Equal(got, step.applied) {
			t.Fatalf("%s: sink = %q, want %q", step.name, got, step.applied)
		}
	}
}

func TestTurnStartAndEndMaintainTheActiveSet(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	relay, sink := newRelay(t)

	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(relay.TurnStarted(ctx, startedFrame(runID, "turn-1")))
	must(relay.ApplyChunk(ctx, chunkFrame("turn-1", 1)))
	must(relay.TurnEnded(ctx, endedFrame(runID, "turn-1")))
	if err := relay.ApplyChunk(ctx, chunkFrame("turn-1", 2)); !errors.Is(err, ErrInactiveTurn) {
		t.Fatalf("chunk after turn end: err = %v", err)
	}
	// A restarted turn carries no chunk mark from before it ended.
	must(relay.TurnStarted(ctx, startedFrame(runID, "turn-1")))
	must(relay.ApplyChunk(ctx, chunkFrame("turn-1", 1)))

	want := []string{"started turn-1", "chunk turn-1 1 x", "ended turn-1", "started turn-1", "chunk turn-1 1 x"}
	if got := sink.take(); !slices.Equal(got, want) {
		t.Fatalf("sink = %q, want %q", got, want)
	}
}
