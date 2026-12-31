package providers_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
	codexadapter "github.com/wxxb789/symmetry/daemon/internal/harness/adapters/codex"
)

// A small poll budget stands in for the 64 MiB one: any line above it is an
// isolated oversized record.
var (
	rejected = &collector.PermanentRejectError{Reason: "rejected"}
	pad      = strings.Repeat("z", 4<<10)
)

type oversized struct {
	*env
	header int64
}

func newOversized(t *testing.T, before []obj, after ...obj) oversized {
	t.Helper()
	root := t.TempDir()
	header := append([]obj{codexMeta("s", root), codexTurn("t1")}, before...)
	size := write(t, root, "s/codex.jsonl", header...)
	write(t, root, "s/codex.jsonl", after...)
	return oversized{newEnv(t, root), size}
}

func (o oversized) budget(options *collector.EngineOptions) { options.PollBytes = o.header }

func (o oversized) cursor() collector.SourceCursor {
	o.t.Helper()
	refs, err := codexadapter.Collector().Discover(context.Background(), []string{o.root})
	if err != nil || len(refs) != 1 {
		o.t.Fatalf("discover: %v %v", refs, err)
	}
	cursor, _, err := o.store.Load(context.Background(), refs[0].SourceID)
	if err != nil {
		o.t.Fatal(err)
	}
	return cursor
}

type observed struct {
	collector.Provider
	deltas *[]collector.ParseDelta
}

func (o observed) ParseIncremental(ctx context.Context, ref collector.SourceRef, cursor collector.SourceCursor, budget *collector.PollBudget) (collector.ParseDelta, error) {
	delta, err := o.Provider.ParseIncremental(ctx, ref, cursor, budget)
	*o.deltas = append(*o.deltas, delta)
	return delta, err
}

// Replaces the deferred-record reader, so not parallel.
func TestOlderFallbackOversizedRecordAndSuccessorUploadInOrder(t *testing.T) {
	for name, transient := range map[string]bool{"clean": false, "older read fails first": true} {
		t.Run(name, func(t *testing.T) {
			o := newOversized(t, []obj{codexEvent("older", "")}, codexEvent("big", pad), codexSaid("next"))
			var deltas []collector.ParseDelta
			watch := only(observed{codexadapter.Collector(), &deltas})
			o.sync(o.budget, watch) // header: the older fallback stays queued
			held := o.cursor().CommittedOffset

			if transient {
				read := collector.ReadRecordAtFn
				t.Cleanup(func() { collector.ReadRecordAtFn = read })
				collector.ReadRecordAtFn = func(string, int64, string) ([]byte, error) { return nil, errors.New("EIO") }
				o.sync(o.budget, watch)
				collector.ReadRecordAtFn = read
				if len(o.wire.turns) != 0 || o.cursor().CommittedOffset != held {
					t.Fatalf("progress past a failed read: %s", o.wire.contents())
				}
			}

			// Flushing the older work ends the poll before the big line.
			deltas = nil
			o.sync(o.budget, watch)
			if o.wire.contents() != "older" || len(deltas) != 1 || !deltas[0].LocalBudgetStopped || o.cursor().CommittedOffset != held {
				t.Fatalf("pre-oversized poll: %q, %d parses, offset %d", o.wire.contents(), len(deltas), o.cursor().CommittedOffset)
			}
			o.sync(o.budget, watch)
			o.sync(o.budget, watch)
			if o.wire.contents() != "older|big|next" {
				t.Fatalf("order: %s", o.wire.contents())
			}
			for i, turn := range o.wire.turns {
				if turn.TurnSeq != i+1 {
					t.Fatalf("turn_seq %d at %d", turn.TurnSeq, i)
				}
			}
		})
	}
}

func TestRejectedOversizedFallbackRetiresWithoutDedupCredit(t *testing.T) {
	t.Parallel()
	o := newOversized(t, nil, codexEvent("same", pad), codexSaid("same"))
	o.wire.fail = func(n int) error {
		if n == 1 {
			return rejected
		}
		return nil
	}
	o.sync(o.budget) // header
	o.sync(o.budget) // the oversized line is rejected and retired
	cursor := o.cursor()
	if !collector.IsTerminalReject(errors.Join(o.errs...)) || cursor.CommittedOffset <= o.header || cursor.LastTurnSeq != 0 {
		t.Fatalf("not retired: %v cursor %+v", o.errs, cursor)
	}
	o.sync(o.budget)
	if o.wire.contents() != "same" || o.wire.turns[0].TurnSeq != 1 {
		t.Fatalf("canonical suppressed: %q", o.wire.contents())
	}
}

func TestRejectionDuringAnOversizedScanKeepsUnrelatedWork(t *testing.T) {
	t.Parallel()
	next := codexTurn("t2")
	next["payload"].(obj)["pad"] = pad
	o := newOversized(t, []obj{codexEvent("older", "")}, next)
	o.wire.fail = func(int) error { return rejected }
	o.sync(o.budget)
	if err := o.engine(o.budget).Sync(context.Background()); !collector.IsTerminalReject(err) {
		t.Fatalf("Sync: %v", err)
	}
	stages, err := o.store.ListOutbox(context.Background())
	if err != nil || len(stages) != 1 || o.cursor().CommittedOffset != o.header {
		t.Fatalf("older work retired: %d stages, offset %d", len(stages), o.cursor().CommittedOffset)
	}
	o.wire.fail = nil
	if err := o.engine(o.budget).Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if o.wire.contents() != "older" {
		t.Fatalf("delivered %q", o.wire.contents())
	}
}
