package collector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// deferring is a fake decoder: {"defer":key} queues a fallback, {"emit":text}
// yields a turn, {"boundary":group} flushes every other group.
type deferring struct{ fail func(key string) error }

type deferringRecord struct {
	Defer    string `json:"defer,omitempty"`
	Group    string `json:"group,omitempty"`
	Emit     string `json:"emit,omitempty"`
	Boundary string `json:"boundary,omitempty"`
}

func (deferring) Kind() string { return "codex" }

func (d deferring) Open(SourceRef, SourceCursor, bool) (DecoderSession, error) { return d, nil }

func (d deferring) Decode(record Record, _ DecodeRecordContext) (DecodeStep, error) {
	var r deferringRecord
	if err := json.Unmarshal(record.Line, &r); err != nil {
		return DecodeStep{}, err
	}
	var step DecodeStep
	if r.Defer != "" {
		step.Defer = []DeferredSegment{{Key: r.Defer, Group: r.Group}}
	}
	if r.Emit != "" {
		step.Drafts = []TurnDraft{{Role: RoleUser, Content: r.Emit}}
	}
	if r.Boundary != "" {
		step.Flush = &FlushRequest{Group: r.Boundary}
	}
	return step, nil
}

func (d deferring) Finish(hasMore bool, _ DecodeRecordContext) (DecodeStep, error) {
	if hasMore {
		return DecodeStep{}, nil
	}
	return DecodeStep{Flush: &FlushRequest{All: true}}, nil
}

func (d deferring) Materialize(segment DeferredSegment, line []byte) (Materialized, error) {
	if d.fail != nil {
		if err := d.fail(segment.Key); err != nil {
			return Materialized{}, err
		}
	}
	return Materialized{Draft: TurnDraft{Role: RoleUser, Content: "fallback " + string(line)}}, nil
}

func (deferring) Reconcile(c DecoderState, _ []DeferredSegment) (DecoderState, error) { return c, nil }
func (deferring) ApplyDeferredCredits([]DeferredSegment)                              {}
func (deferring) Continuation() DecoderState                                          { return nil }
func (deferring) Session() *CollectedSession                                          { return nil }
func (deferring) Unsupported() int                                                    { return 0 }

func decode(t testing.TB, ref SourceRef, cursor SourceCursor, decoder LineDecoder, budget *PollBudget) (ParseDelta, SourceCursor) {
	t.Helper()
	delta, err := DecodeLines(context.Background(), ref, cursor, decoder, budget)
	if err != nil {
		t.Fatal(err)
	}
	next := SourceCursor{IncarnationState: IncarnationState{
		IncarnationSeq: delta.IncarnationSeq, CommittedOffset: delta.NextOffset, FileID: delta.FileID,
		PrefixSHA256: delta.PrefixSHA256, TailSHA256: delta.TailSHA256, Deferred: delta.Deferred,
	}}
	return delta, next
}

// summary lists drafts as their short content: the deferred key or the text.
func summary(drafts []TurnDraft) string {
	var out []string
	for _, draft := range drafts {
		var r deferringRecord
		if raw, ok := strings.CutPrefix(draft.Content, "fallback "); ok {
			_ = json.Unmarshal([]byte(raw), &r)
			out = append(out, "~"+r.Defer)
			continue
		}
		out = append(out, draft.Content)
	}
	return strings.Join(out, " ")
}

func TestTransitionFlushIsAnchoredBeforeTheTransitionRecord(t *testing.T) {
	t.Parallel()
	first := jsonLine(t, deferringRecord{Defer: "a", Group: "1"})
	ref := newSource(t, "s", first, deferringRecord{Boundary: "2"}, deferringRecord{Emit: "after"})
	delta, _ := decode(t, ref, SourceCursor{}, deferring{}, nil)
	if summary(delta.Turns) != "~a after" {
		t.Fatalf("turns: %s", summary(delta.Turns))
	}
	// A restart from the flushed draft's checkpoint re-reads the transition.
	flushed, ordinary := delta.Turns[0], delta.Turns[1]
	if flushed.SourceOffsetEnd != int64(len(first)) || !flushed.DeferredCheckpoint || flushed.OriginOffsetEnd != int64(len(first)) {
		t.Fatalf("flushed checkpoint: %d origin %d", flushed.SourceOffsetEnd, flushed.OriginOffsetEnd)
	}
	if ordinary.SourceOffsetEnd != delta.NextOffset || ordinary.DeferredCheckpoint || ordinary.SourceRecordDigest == "" {
		t.Fatalf("ordinary checkpoint: %+v", ordinary)
	}
}

func TestCarriedFallbacksSurviveFailuresAndNewerSameKeyEntries(t *testing.T) {
	t.Parallel()
	carried := []any{deferringRecord{Defer: "k"}, deferringRecord{Defer: "j"}}
	ref := newSource(t, "s", carried...)
	// A budget of exactly the first scan leaves the fallbacks queued.
	size := int64(len(jsonLine(t, carried[0])) + len(jsonLine(t, carried[1])))
	appendLines(t, ref.Path, deferringRecord{Emit: "page"}, deferringRecord{Defer: "k"})
	_, cursor := decode(t, ref, SourceCursor{}, deferring{}, NewPollBudget(size))
	if len(cursor.Deferred) != 2 {
		t.Fatalf("carried = %d", len(cursor.Deferred))
	}

	transient := deferring{fail: func(key string) error {
		if key == "j" {
			return ErrDeferredTransient
		}
		return nil
	}}
	delta, held := decode(t, ref, cursor, transient, nil)
	if len(delta.Turns) != 0 || len(delta.Deferred) != 2 || held.CommittedOffset != cursor.CommittedOffset {
		t.Fatalf("after a transient failure: %s, %d queued", summary(delta.Turns), len(delta.Deferred))
	}

	delta, _ = decode(t, ref, cursor, deferring{}, nil)
	if summary(delta.Turns) != "~k ~j page ~k" || len(delta.Deferred) != 0 {
		t.Fatalf("turns: %s", summary(delta.Turns))
	}
	// A carried draft's checkpoint does not include the entry discovered later.
	if queue := delta.TurnDeferred[0]; len(queue) != 1 || queue[0].Key != "j" {
		t.Fatalf("first checkpoint queue: %+v", queue)
	}
}

func TestDeferredQueueOverflowIsRejected(t *testing.T) {
	t.Parallel()
	queued := make([]any, maxDeferredSegments+1)
	for i := range queued {
		queued[i] = deferringRecord{Defer: fmt.Sprint(i)}
	}
	ref := newSource(t, "s", queued...)
	if _, err := DecodeLines(context.Background(), ref, SourceCursor{}, deferring{}, nil); !errors.Is(err, ErrDeferredBudgetExceeded) {
		t.Fatalf("err = %v", err)
	}
}
