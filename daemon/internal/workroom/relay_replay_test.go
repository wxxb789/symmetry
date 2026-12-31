package workroom

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

func assertPosition(t *testing.T, relay *Relay, cursor, version int64) {
	t.Helper()
	if relay.Cursor() != cursor || relay.RedactionVersion() != version {
		t.Fatalf("position = (%d, v%d), want (%d, v%d)", relay.Cursor(), relay.RedactionVersion(), cursor, version)
	}
}

func TestSnapshotResetsSinkCursorAndActiveTurns(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, sink := statetest.Open(t), newSink()
	relay := NewRelay(roomID, store, sink)
	if err := relay.TurnStarted(ctx, startedFrame(runID, "old")); err != nil {
		t.Fatal(err)
	}
	sink.take()

	join := snapshotJoin(5, 2, []Turn{{RunID: runID, TurnID: "new"}}, messageEvent(4), messageEvent(5))
	if err := relay.ApplyJoin(ctx, marshal(join)); err != nil {
		t.Fatal(err)
	}

	want := []string{"reset 5 v2 [new]", "event 4 message", "event 5 message"}
	if got := sink.take(); !slices.Equal(got, want) {
		t.Fatalf("sink = %q, want %q", got, want)
	}
	assertPosition(t, relay, 5, 2)
	saved, found, err := store.WorkroomCursor(ctx, roomID)
	if err != nil || !found || saved.AfterSeq != 5 || saved.RedactionVersion != 2 {
		t.Fatalf("persisted cursor = %+v found=%v err=%v", saved, found, err)
	}
	if err := relay.ApplyChunk(ctx, chunkFrame("old", 1)); !errors.Is(err, ErrInactiveTurn) {
		t.Fatalf("turn absent from the snapshot: err = %v", err)
	}
}

func TestLiveEventsEmitInSequenceAndBoundTheReorderBuffer(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	relay, sink := newRelay(t)
	apply := func(seq int64) error { return relay.ApplyRoomEvent(ctx, marshal(messageEvent(seq))) }

	if err := apply(2); err != nil || !relay.HasGap() {
		t.Fatalf("early event: err=%v gap=%v", err, relay.HasGap())
	}
	if got := sink.take(); len(got) != 0 {
		t.Fatalf("early event was emitted: %q", got)
	}
	for _, seq := range []int64{1, 2} {
		if err := apply(seq); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"event 1 message", "event 2 message"}
	if got := sink.take(); !slices.Equal(got, want) || relay.HasGap() {
		t.Fatalf("sink = %q gap=%v, want %q", got, relay.HasGap(), want)
	}

	for seq := int64(4); seq < 4+64; seq++ {
		if err := apply(seq); err != nil {
			t.Fatalf("buffering seq %d: %v", seq, err)
		}
	}
	if err := apply(68); !errors.Is(err, ErrGap) {
		t.Fatalf("65th pending event: err = %v, want ErrGap", err)
	}
}

func TestDeltaDeliversTombstonesAndAdvancesPosition(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store, sink := statetest.Open(t), newSink()
	relay := NewRelay(roomID, store, sink)
	if err := relay.ApplyJoin(ctx, marshal(snapshotJoin(3, 0, []Turn{{RunID: runID, TurnID: "turn-1"}}))); err != nil {
		t.Fatal(err)
	}
	sink.take()

	if err := relay.ApplyJoin(ctx, marshal(deltaJoin(5, 1, nil, tombstoneEvent(4), redactionEvent(5, 2, 1)))); err != nil {
		t.Fatal(err)
	}

	want := []string{"active []", "tombstone 4", "tombstone 2", "event 5 redaction_applied"}
	if got := sink.take(); !slices.Equal(got, want) {
		t.Fatalf("sink = %q, want %q", got, want)
	}
	assertPosition(t, relay, 5, 1)
	for _, seq := range []int64{2, 4} {
		if quarantined, err := store.IsSequenceOrEventQuarantined(ctx, roomID, seq, ""); err != nil || !quarantined {
			t.Fatalf("seq %d tombstone not durable: %v %v", seq, quarantined, err)
		}
	}
}

func TestStalePullReplyNeverRegressesState(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		reply map[string]any
	}{
		{"delta below the cursor", deltaJoin(3, 1, nil)},
		{"delta from an older redaction epoch", deltaJoin(9, 0, nil)},
		{"snapshot below the cursor", snapshotJoin(3, 1, nil)},
		{"snapshot from an older redaction epoch", snapshotJoin(9, 0, nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			relay, sink := newRelay(t)
			if err := relay.ApplyJoin(ctx, marshal(snapshotJoin(5, 1, []Turn{{RunID: runID, TurnID: "live"}}))); err != nil {
				t.Fatal(err)
			}
			sink.take()

			if err := relay.ApplyPull(ctx, marshal(tc.reply)); err != nil {
				t.Fatal(err)
			}

			assertPosition(t, relay, 5, 1)
			if got := sink.take(); len(got) != 0 {
				t.Fatalf("stale reply reached the sink: %q", got)
			}
			if err := relay.ApplyChunk(ctx, chunkFrame("live", 1)); err != nil {
				t.Fatalf("live turn was dropped: %v", err)
			}
		})
	}
}
