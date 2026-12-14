package collector

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// stampingDecoder deliberately writes engine checkpoint fields to prove the
// engine overwrites every native offset, digest, and deferral stamp.
type stampingDecoder struct {
	materialized int
}

func (d *stampingDecoder) Kind() string { return "stamping" }

func (d *stampingDecoder) Open(ref SourceRef, cursor SourceCursor, _ bool) (DecoderSession, error) {
	return &stampingSession{decoder: d}, nil
}

type stampingSession struct {
	decoder *stampingDecoder
}

func (s *stampingSession) Decode(record Record, _ DecodeRecordContext) (DecodeStep, error) {
	drafts := []TurnDraft{{
		NativeEntryID:      "e1",
		Role:               RoleUser,
		Content:            "content",
		SourceOffsetEnd:    999999,
		SourcePrefixSHA256: "forged",
		SourceTailSHA256:   "forged",
		SourceRecordDigest: "forged",
		RecordContinuation: json.RawMessage(`{"forged":true}`),
		OriginOffsetEnd:    4242,
		DeferredCheckpoint: true,
	}}
	if strings.Contains(string(record.Line), "defer") {
		return DecodeStep{
			Defer: []DeferredSegment{{Key: "k1", Group: "g1", Offset: 777, SHA256: "forged"}},
			State: json.RawMessage(`{"n":1}`),
		}, nil
	}
	return DecodeStep{Drafts: drafts, State: json.RawMessage(`{"n":2}`)}, nil
}

func (s *stampingSession) Finish(bool, DecodeRecordContext) (DecodeStep, error) {
	return DecodeStep{Flush: &FlushRequest{All: true}, State: json.RawMessage(`{"n":3}`)}, nil
}

func (s *stampingSession) Materialize(segment DeferredSegment, line []byte) (Materialized, error) {
	s.decoder.materialized++
	if segment.Key != "k1" || !strings.Contains(string(line), "defer") {
		return Materialized{}, ErrDeferredTerminal
	}
	return Materialized{
		Draft:        TurnDraft{NativeEntryID: "deferred-1", Role: RoleAssistant, Content: "deferred"},
		Continuation: json.RawMessage(`{"n":9}`),
	}, nil
}

func (s *stampingSession) Reconcile(continuation DecoderState, _ []DeferredSegment) (DecoderState, error) {
	return continuation, nil
}

func (s *stampingSession) Continuation() DecoderState { return json.RawMessage(`{"n":0}`) }
func (s *stampingSession) Session() *CollectedSession { return nil }
func (s *stampingSession) Unsupported() int           { return 0 }

func TestDecodeLinesOwnsCheckpointsAndDeferredStamps(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stamping.jsonl")
	lines := []string{
		`{"kind":"defer"}`,
		`{"kind":"plain"}`,
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ref := SourceRef{Kind: "stamping", SourceID: "src", Path: path, NativeSessionID: "s1"}
	delta, err := DecodeLines(context.Background(), ref, SourceCursor{SourceID: "src"}, &stampingDecoder{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(delta.Turns) != 2 {
		t.Fatalf("turns = %d, want 2: %+v", len(delta.Turns), delta.Turns)
	}
	plain := delta.Turns[0]
	if plain.NativeEntryID != "e1" {
		t.Fatalf("first turn = %+v", plain)
	}
	if plain.SourceOffsetEnd != int64(len(lines[0])+len(lines[1])+2) {
		t.Fatalf("offset = %d, want %d", plain.SourceOffsetEnd, len(lines[0])+len(lines[1])+2)
	}
	if plain.SourcePrefixSHA256 == "forged" || plain.SourceTailSHA256 == "forged" || plain.SourceRecordDigest == "forged" {
		t.Fatalf("decoder-forged digests survived: %+v", plain)
	}
	if string(plain.RecordContinuation) != `{"n":2}` {
		t.Fatalf("continuation = %s, want engine-observed state", plain.RecordContinuation)
	}
	if plain.OriginOffsetEnd != 0 || plain.DeferredCheckpoint {
		t.Fatalf("decoder-forged deferral provenance survived: %+v", plain)
	}
	deferred := delta.Turns[1]
	if deferred.NativeEntryID != "deferred-1" || !deferred.DeferredCheckpoint {
		t.Fatalf("deferred turn not engine-stamped: %+v", deferred)
	}
	if deferred.OriginOffsetEnd != int64(len(lines[0])+1) {
		t.Fatalf("origin offset = %d, want %d", deferred.OriginOffsetEnd, len(lines[0])+1)
	}
	if deferred.SourceOffsetEnd != int64(len(lines[0])+len(lines[1])+2) {
		t.Fatalf("boundary offset = %d, want EOF boundary", deferred.SourceOffsetEnd)
	}
	if string(deferred.RecordContinuation) != `{"n":9}` {
		t.Fatalf("deferred continuation = %s, want materialized state", deferred.RecordContinuation)
	}
	if len(delta.Deferred) != 0 {
		t.Fatalf("queue not drained: %+v", delta.Deferred)
	}
	if len(delta.TurnDeferred) != 2 || len(delta.TurnDeferred[0]) != 1 || len(delta.TurnDeferred[1]) != 0 {
		t.Fatalf("per-draft queue checkpoints = %+v", delta.TurnDeferred)
	}
}

func (s *stampingSession) ApplyDeferredCredits([]DeferredSegment) {}
