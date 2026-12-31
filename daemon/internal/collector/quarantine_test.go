package collector

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func quarantining(sink func(QuarantineReceipt) error) func(*EngineOptions) {
	return func(o *EngineOptions) {
		o.Scrubber = &secretScrubber{poison: "POISON"}
		o.OnQuarantine = sink
	}
}

func TestQuarantineReceiptCarriesDigestsNotPlaintext(t *testing.T) {
	t.Parallel()
	ref := SourceRef{SourceID: "claude_code:abc", Kind: "claude_code", NativeSessionID: "native/../secret path"}
	draft := TurnDraft{Role: RoleUser, Content: "POISON body", NativeEntryID: "raw-entry-id", SourceOffsetEnd: 9}
	delta := ParseDelta{Turns: []TurnDraft{draft}}
	_, _, first := build(t, ref, SourceCursor{}, delta, &secretScrubber{poison: "POISON"})
	_, _, again := build(t, ref, SourceCursor{}, delta, &secretScrubber{poison: "POISON"})
	got := first[0]
	encoded := jsonLine(t, got)
	for _, raw := range []string{"POISON", "raw-entry-id", ref.NativeSessionID, `"session_id":`} {
		if strings.Contains(encoded, raw) {
			t.Fatalf("receipt leaks %q: %s", raw, encoded)
		}
	}
	if got.SourceID != ref.SourceID || got.ContentDigest == "" || got.ReceiptID == "" ||
		got.ReceiptID != again[0].ReceiptID || got.Reason != QuarantineReasonDeterministicScrubFailure {
		t.Fatalf("receipt = %+v", got)
	}
}

type commitFails struct{ *SQLiteCursorStore }

func (commitFails) Save(context.Context, SourceCursor, uint64, []QuarantineReceipt) error {
	return errors.New("disk gone")
}
func (commitFails) StageOutbox(context.Context, OutboxStage, uint64, []QuarantineReceipt) error {
	return errors.New("disk gone")
}

func TestQuarantineSinkRunsOnlyAfterTheEvidenceIsCommitted(t *testing.T) {
	t.Parallel()
	for name, lines := range map[string][]any{
		"cursor save":  {user("POISON")},
		"outbox stage": {user("POISON"), user("ok")},
	} {
		ref := newSource(t, "s", lines...)
		r := newRig(t, ref)
		var delivered int
		sink := func(QuarantineReceipt) error { delivered++; return nil }
		err := r.engine(quarantining(sink), func(o *EngineOptions) { o.Cursors = commitFails{r.store} }).Sync(context.Background())
		if err == nil || delivered != 0 {
			t.Errorf("%s: err=%v delivered=%d", name, err, delivered)
		}
		r.sync(quarantining(sink))
		if delivered != 1 {
			t.Errorf("%s: delivered %d after commit", name, delivered)
		}
	}
}

func TestUndeliveredReceiptsReplayExactlyOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := newRig(t, newSource(t, "s", user("POISON")))
	r.sync(quarantining(func(QuarantineReceipt) error { return errors.New("sink down") }))

	// A restarted engine replays while its discovery and upload passes overlap:
	// the upload pass runs while discovery is still inside the sink.
	delivered := 0
	entered, release := make(chan struct{}), make(chan struct{})
	engine := r.engine(quarantining(func(QuarantineReceipt) error {
		delivered++
		if delivered == 1 {
			close(entered)
			<-release
		}
		return nil
	}))
	discovery := background(func() error { return engine.DiscoverAndStage(ctx) })
	<-entered
	upload := background(func() error { return engine.UploadPending(ctx) })
	close(release)
	if err := errors.Join(<-discovery, <-upload, engine.Sync(ctx)); err != nil {
		t.Fatal(err)
	}
	if delivered != 1 {
		t.Fatalf("delivered %d times", delivered)
	}
}
