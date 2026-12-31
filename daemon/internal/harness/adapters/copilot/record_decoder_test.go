package copilot

import (
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

type queued int

func (q queued) Total() int       { return int(q) }
func (q queued) Count(string) int { return int(q) }
func (queued) Has(string) bool    { return false }

func records(t *testing.T, name string) [][]byte {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	var lines [][]byte
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		lines = append(lines, []byte(strings.TrimSpace(line)))
	}
	return lines
}

func open(t *testing.T) collector.DeferredDecoderSession {
	t.Helper()
	session, err := decoder{}.Open(collector.SourceRef{}, collector.SourceCursor{}, false)
	if err != nil {
		t.Fatal(err)
	}
	return session.(collector.DeferredDecoderSession)
}

func decode(t *testing.T, session collector.DecoderSession, line []byte, ctx collector.DecodeRecordContext) collector.DecodeStep {
	t.Helper()
	step, err := session.Decode(collector.Record{Line: line}, ctx)
	if err != nil {
		t.Fatal(err)
	}
	return step
}

func TestDraftsCarryNoEngineCheckpoints(t *testing.T) {
	t.Parallel()
	session := open(t)
	count := 0
	for _, line := range records(t, "events-session.jsonl") {
		for _, draft := range decode(t, session, line, collector.DecodeRecordContext{}).Drafts {
			count++
			engineOwned := collector.TurnDraft{
				SourceOffsetEnd: draft.SourceOffsetEnd, SourcePrefixSHA256: draft.SourcePrefixSHA256,
				SourceTailSHA256: draft.SourceTailSHA256, SourceRecordDigest: draft.SourceRecordDigest,
				OriginOffsetEnd: draft.OriginOffsetEnd, RecordContinuation: draft.RecordContinuation,
				DeferredCheckpoint: draft.DeferredCheckpoint, RecordSession: draft.RecordSession,
				SnapshotRowKey: draft.SnapshotRowKey, SnapshotRowDigest: draft.SnapshotRowDigest,
			}
			if !reflect.ValueOf(engineOwned).IsZero() {
				t.Fatalf("decoder set engine fields: %+v", engineOwned)
			}
		}
	}
	if count == 0 {
		t.Fatal("no drafts decoded")
	}
}

func TestChunkIsDeferredOnlyWhenTheScanCanHoldIt(t *testing.T) {
	t.Parallel()
	chunk := records(t, "events-chunked.jsonl")[2]

	oversized := decode(t, open(t), chunk, collector.DecodeRecordContext{IsolatedOversized: true})
	if len(oversized.Defer) != 0 || len(oversized.Drafts) != 1 {
		t.Fatalf("isolated oversized chunk = %+v", oversized)
	}

	session := open(t)
	if step := decode(t, session, chunk, collector.DecodeRecordContext{Deferred: queued(0)}); len(step.Defer) != 1 || len(step.Drafts) != 0 {
		t.Fatalf("partial chunk = %+v", step)
	}
	for hasMore, flush := range map[bool]bool{true: false, false: true} {
		step, err := session.Finish(hasMore, collector.DecodeRecordContext{})
		if err != nil || (step.Flush != nil) != flush {
			t.Fatalf("Finish(hasMore=%v) flush = %+v, %v", hasMore, step.Flush, err)
		}
	}
}

func TestInvalidChunksFailClosed(t *testing.T) {
	t.Parallel()
	log := records(t, "events-chunked.jsonl")
	session := open(t)

	negative := []byte(`{"type":"assistant.message","data":{"messageId":"m","content":"bad","chunkIndex":-1,"chunkCount":2}}`)
	if step := decode(t, session, negative, collector.DecodeRecordContext{}); len(step.Drafts)+len(step.Defer) != 0 {
		t.Fatalf("negative chunk index accepted: %+v", step)
	}

	segment := decode(t, session, log[2], collector.DecodeRecordContext{Deferred: queued(0)}).Defer[0]
	if _, err := session.Materialize(segment, log[2]); err != nil {
		t.Fatalf("the deferred record itself: %v", err)
	}
	cases := map[string]struct {
		segment collector.DeferredSegment
		line    []byte
	}{
		"different chunk": {segment, log[3]},
		"invalid json":    {segment, []byte("not json")},
		"empty payload":   {collector.DeferredSegment{}, log[2]},
		"wrong type":      {segment, log[1]},
	}
	for name, c := range cases {
		if _, err := session.Materialize(c.segment, c.line); !errors.Is(err, collector.ErrDeferredTerminal) {
			t.Errorf("%s: %v, want ErrDeferredTerminal", name, err)
		}
	}
}
