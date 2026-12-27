package replay

import (
	"bytes"
	"context"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/state"
)

type recordingPageStore struct {
	*state.Store
	cursors []int64
}

func (s *recordingPageStore) PendingOutboxAfter(ctx context.Context, after int64, limit int) ([]state.OutboxItem, error) {
	s.cursors = append(s.cursors, after)
	return s.Store.PendingOutboxAfter(ctx, after, limit)
}

func TestReplaySequenceDeliversSameTimestampLowerIDWithoutRescan(t *testing.T) {
	ctx := context.Background()
	recorder := &recorder{}
	fixture := newFixture(t, recorder)
	store := fixture.store
	write, _ := store.Pools()
	// Pin both insert timestamps to a coarse clock tick while still writing through EnqueueOutbox.
	if _, err := write.ExecContext(ctx, `
CREATE TRIGGER freeze_outbox_clock AFTER INSERT ON outbox BEGIN
  UPDATE outbox SET created_at = '2026-01-01T00:00:00Z' WHERE id = NEW.id;
END;`); err != nil {
		t.Fatal(err)
	}

	const actionKey = "sequence-test-effect"
	const transitionID = "sequence-test-terminal"
	terminalBody := terminalTestBody(transitionID, "succeeded")
	if err := store.EnqueueOutbox(ctx, "z-parent", EffectKind(actionKey), stageReceiptTestBody(actionKey)); err != nil {
		t.Fatal(err)
	}

	pages := &recordingPageStore{Store: store}
	runner := fixture.runner
	runner.Store = pages
	runner.Limit = 1
	runner.ReceiptSubmit = func(_ context.Context, _, _, _ string, _ []byte) (bool, error) {
		return false, nil
	}
	runner.OnEffectDisposition = func(ctx context.Context, _ string, _ bool) error {
		return store.EnqueueOutbox(ctx, "a-child", TerminalKind(testReceiptRunID, transitionID), terminalBody)
	}

	result, err := runner.Run(ctx)
	if err != nil || result.Acknowledged != 2 || result.Pending != 0 {
		t.Fatalf("same-timestamp lower-ID child not drained in the same pass: %+v err=%v", result, err)
	}
	requests := recorder.snapshot()
	if len(requests) != 1 || requests[0].Path != "/api/v2/runs/"+testReceiptRunID+"/terminal/"+transitionID ||
		!bytes.Equal(requests[0].Body, terminalBody) {
		t.Fatalf("terminal replay did not deliver the persisted receipt exactly once: %+v", requests)
	}
	for i := 1; i < len(pages.cursors); i++ {
		if pages.cursors[i] <= pages.cursors[i-1] {
			t.Fatalf("replay re-read an earlier page (full rescan): %v", pages.cursors)
		}
	}
}
