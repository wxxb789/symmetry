package collector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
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

// sameKeyCarryDecoder tests that when a carried segment from page 1 and a new
// segment on page 2 share the same Key, reconciling the carried segment at
// Finish removes only the carried identity from page 2's per-draft queue
// snapshots without erasing the newer same-key segment.
type sameKeyCarryDecoder struct{}

func (sameKeyCarryDecoder) Kind() string { return "samekey" }
func (sameKeyCarryDecoder) Open(SourceRef, SourceCursor, bool) (DecoderSession, error) {
	return &sameKeyCarrySession{}, nil
}

type sameKeyCarrySession struct{}

func (s *sameKeyCarrySession) Decode(record Record, _ DecodeRecordContext) (DecodeStep, error) {
	line := string(record.Line)
	switch {
	case strings.Contains(line, "defer"):
		return DecodeStep{Defer: []DeferredSegment{{Key: "dup-key", Group: "g1"}}}, nil
	default:
		return DecodeStep{Drafts: []TurnDraft{{NativeEntryID: "mid", Role: RoleUser, Content: "mid"}}}, nil
	}
}

func (s *sameKeyCarrySession) Finish(hasMore bool, _ DecodeRecordContext) (DecodeStep, error) {
	if hasMore {
		return DecodeStep{}, nil
	}
	return DecodeStep{Flush: &FlushRequest{All: true}}, nil
}

func (s *sameKeyCarrySession) Materialize(segment DeferredSegment, line []byte) (Materialized, error) {
	return Materialized{Draft: TurnDraft{NativeEntryID: fmt.Sprintf("off-%d", segment.Offset), Role: RoleAssistant, Content: string(line)}}, nil
}

func (s *sameKeyCarrySession) Reconcile(c DecoderState, _ []DeferredSegment) (DecoderState, error) {
	return c, nil
}
func (s *sameKeyCarrySession) ApplyDeferredCredits([]DeferredSegment) {}
func (s *sameKeyCarrySession) Continuation() DecoderState             { return nil }
func (s *sameKeyCarrySession) Session() *CollectedSession             { return nil }
func (s *sameKeyCarrySession) Unsupported() int                       { return 0 }

func TestDecodeLinesCarriedReconcilePreservesNewerSameKeySegment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "samekey.jsonl")
	l1 := `{"kind":"defer","n":1}`
	l2 := `{"kind":"defer","n":2}`
	l3 := `{"kind":"plain"}`
	if err := os.WriteFile(path, []byte(strings.Join([]string{l1, l2, l3}, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ref := SourceRef{Kind: "samekey", SourceID: "src", Path: path, NativeSessionID: "s1"}
	// Seed cursor as if l1 was scanned and carried over from an earlier page.
	firstScan, err := ScanJSONLBounded(context.Background(), path, SourceCursor{SourceID: "src"}, int64(len(l1)+1), 1)
	if err != nil || len(firstScan.Records) != 1 {
		t.Fatalf("firstScan = (%+v, %v)", firstScan, err)
	}
	cur := SourceCursor{
		SourceID: "src",
		IncarnationState: IncarnationState{
			FileID:          firstScan.FileID,
			IncarnationSeq:  1,
			CommittedOffset: firstScan.NextOffset,
			PrefixSHA256:    firstScan.PrefixSHA256,
			TailSHA256:      firstScan.TailSHA256,
			Deferred: []DeferredSegment{{
				Key:       "dup-key",
				Group:     "g1",
				Offset:    firstScan.Records[0].Offset,
				EndOffset: firstScan.Records[0].EndOffset,
				SHA256:    hashHex(firstScan.Records[0].Line),
			}},
		},
	}
	delta, err := DecodeLines(context.Background(), ref, cur, sameKeyCarryDecoder{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Order: carried l1, ordinary l3 ("mid"), flushed l2.
	if len(delta.Turns) != 3 || delta.Turns[0].Content != l1 || delta.Turns[1].Content != "mid" || delta.Turns[2].Content != l2 {
		t.Fatalf("unexpected turns: %+v", delta.Turns)
	}
	// Per-draft deferred queue snapshot at draft[1] ("mid") must still contain l2 (not erased by l1's key!).
	if len(delta.TurnDeferred) != 3 || len(delta.TurnDeferred[1]) != 1 || delta.TurnDeferred[1][0].Offset != firstScan.NextOffset {
		t.Fatalf("ordinary draft deferred snapshot lost newer same-key segment: %+v", delta.TurnDeferred)
	}
}

type pagedSnapshotSource struct {
	rows []SnapshotRow
	last []SnapshotRow
}

func (s *pagedSnapshotSource) OpenGeneration(context.Context, SourceRef, SourceCursor) (SnapshotGeneration, error) {
	return &pagedSnapshotGeneration{source: s}, nil
}

type pagedSnapshotGeneration struct{ source *pagedSnapshotSource }

func (g *pagedSnapshotGeneration) Rows(context.Context) ([]SnapshotRow, error) {
	return g.source.rows, nil
}
func (g *pagedSnapshotGeneration) PageRows() int    { return 1 }
func (g *pagedSnapshotGeneration) PageBytes() int64 { return -1 }
func (g *pagedSnapshotGeneration) Continuation(committed []SnapshotRow) json.RawMessage {
	g.source.last = append([]SnapshotRow(nil), committed...)
	return json.RawMessage(`{"ok":true}`)
}
func (g *pagedSnapshotGeneration) Session() *CollectedSession { return nil }
func (g *pagedSnapshotGeneration) FileID() string             { return "fid-1" }
func (g *pagedSnapshotGeneration) Prunable() bool             { return false }
func (g *pagedSnapshotGeneration) Close() error               { return nil }

type plainSnapshotDecoder struct{}

func (plainSnapshotDecoder) Kind() string { return "snap" }
func (plainSnapshotDecoder) Open(SourceRef, SourceCursor, bool) (DecoderSession, error) {
	return &plainSnapshotSession{}, nil
}

type plainSnapshotSession struct{}

func (s *plainSnapshotSession) Decode(record Record, _ DecodeRecordContext) (DecodeStep, error) {
	return DecodeStep{Drafts: []TurnDraft{{NativeEntryID: record.RowKey, Role: RoleUser, Content: string(record.Line)}}}, nil
}
func (s *plainSnapshotSession) Continuation() DecoderState { return nil }
func (s *plainSnapshotSession) Session() *CollectedSession { return nil }
func (s *plainSnapshotSession) Unsupported() int           { return 0 }

func TestDecodeSnapshotSourceContinuationReceivesOnlyCommittedRows(t *testing.T) {
	src := &pagedSnapshotSource{rows: []SnapshotRow{
		{ID: "r1", Version: "0000000001000", Line: []byte(`{"n":1}`)},
		{ID: "r2", Version: "0000000099000", Line: []byte(`{"n":2}`)},
	}}
	ref := SourceRef{Kind: "snap", SourceID: "src", NativeSessionID: "s1"}
	delta, err := DecodeSnapshotSource(context.Background(), ref, SourceCursor{SourceID: "src"}, src, plainSnapshotDecoder{})
	if err != nil {
		t.Fatal(err)
	}
	if !delta.More || len(delta.Turns) != 1 {
		t.Fatalf("page 1 = more:%v turns:%d", delta.More, len(delta.Turns))
	}
	if len(src.last) != 1 || src.last[0].ID != "r1" {
		t.Fatalf("Continuation received uncommitted page rows: %+v", src.last)
	}
}

func TestDecodeSnapshotSourceRejectsCumulativeOverBudgetNewRows(t *testing.T) {
	existing := make(map[string]RowDigest, maxSnapshotRowBudget-1)
	for i := range maxSnapshotRowBudget - 1 {
		existing[fmt.Sprintf("k-%d", i)] = RowDigest{Digest: "d"}
	}
	src := &pagedSnapshotSource{rows: []SnapshotRow{
		{ID: "new-1", Version: "0000000001000", Line: []byte(`{"n":1}`)},
		{ID: "new-2", Version: "0000000002000", Line: []byte(`{"n":2}`)},
	}}
	ref := SourceRef{Kind: "snap", SourceID: "src", NativeSessionID: "s1"}
	_, err := DecodeSnapshotSource(context.Background(), ref, SourceCursor{SourceID: "src", RowDigests: existing}, src, plainSnapshotDecoder{})
	if !errors.Is(err, ErrSnapshotBudgetExceeded) {
		t.Fatalf("expected ErrSnapshotBudgetExceeded, got %v", err)
	}
}

// budgetOverflowDecoder queues a controller-selected number of deferred
// segments (or one oversized payload) to exercise the durable queue bounds.
type budgetOverflowDecoder struct {
	segments int
	payload  int
}

func (d budgetOverflowDecoder) Kind() string { return "overflow" }

func (d budgetOverflowDecoder) Open(SourceRef, SourceCursor, bool) (DecoderSession, error) {
	return budgetOverflowSession{decoder: d}, nil
}

type budgetOverflowSession struct {
	decoder budgetOverflowDecoder
}

func (s budgetOverflowSession) Decode(Record, DecodeRecordContext) (DecodeStep, error) {
	segments := make([]DeferredSegment, 0, s.decoder.segments)
	for i := range s.decoder.segments {
		segment := DeferredSegment{Key: fmt.Sprintf("k-%d", i), Group: "g"}
		if s.decoder.payload > 0 {
			segment.Payload = json.RawMessage(`"` + strings.Repeat("p", s.decoder.payload) + `"`)
		}
		segments = append(segments, segment)
	}
	return DecodeStep{Defer: segments}, nil
}

func (budgetOverflowSession) Continuation() DecoderState { return nil }
func (budgetOverflowSession) Session() *CollectedSession { return nil }
func (budgetOverflowSession) Unsupported() int           { return 0 }

func TestDecodeLinesRejectsDeferredQueueBudgetOverflow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "overflow.jsonl")
	if err := os.WriteFile(path, []byte(`{"kind":"defer"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ref := SourceRef{Kind: "overflow", SourceID: "src", Path: path, NativeSessionID: "s1"}
	cursor := SourceCursor{SourceID: "src"}
	t.Run("segment count", func(t *testing.T) {
		_, err := DecodeLines(context.Background(), ref, cursor, budgetOverflowDecoder{segments: maxDeferredSegments + 1}, nil)
		if !errors.Is(err, ErrDeferredBudgetExceeded) {
			t.Fatalf("segment overflow error = %v, want ErrDeferredBudgetExceeded", err)
		}
	})
	t.Run("byte budget", func(t *testing.T) {
		_, err := DecodeLines(context.Background(), ref, cursor, budgetOverflowDecoder{segments: 1, payload: maxDeferredBytes}, nil)
		if !errors.Is(err, ErrDeferredBudgetExceeded) {
			t.Fatalf("byte overflow error = %v, want ErrDeferredBudgetExceeded", err)
		}
	})
}

// carriedTransientDecoder emits one ordinary draft per record, requests an
// end-of-scan flush of every deferred segment, and materializes queued carried
// segments verbatim.
type carriedTransientDecoder struct{}

func (carriedTransientDecoder) Kind() string { return "carried" }

func (carriedTransientDecoder) Open(SourceRef, SourceCursor, bool) (DecoderSession, error) {
	return carriedTransientSession{}, nil
}

type carriedTransientSession struct{}

func (carriedTransientSession) Decode(record Record, _ DecodeRecordContext) (DecodeStep, error) {
	return DecodeStep{Drafts: []TurnDraft{{
		NativeEntryID: "page",
		Role:          RoleUser,
		Content:       string(record.Line),
	}}}, nil
}

func (carriedTransientSession) Finish(bool, DecodeRecordContext) (DecodeStep, error) {
	return DecodeStep{Flush: &FlushRequest{All: true}}, nil
}

func (carriedTransientSession) Materialize(segment DeferredSegment, line []byte) (Materialized, error) {
	return Materialized{Draft: TurnDraft{NativeEntryID: segment.Key, Role: RoleAssistant, Content: string(line)}}, nil
}

func (carriedTransientSession) ApplyDeferredCredits([]DeferredSegment) {}

func (carriedTransientSession) Reconcile(c DecoderState, _ []DeferredSegment) (DecoderState, error) {
	return c, nil
}

func (carriedTransientSession) Continuation() DecoderState { return nil }
func (carriedTransientSession) Session() *CollectedSession { return nil }
func (carriedTransientSession) Unsupported() int           { return 0 }

// TestFinishFlushTransientKeepsEveryCarriedSegmentQueued proves that a transient
// native read for a later carried segment never removes an already-materialized
// earlier carried segment from the queue, drafts, or marks, and that a later
// retry still emits both carried segments in native order.
func TestFinishFlushTransientKeepsEveryCarriedSegmentQueued(t *testing.T) {
	path := filepath.Join(t.TempDir(), "carried-transient.jsonl")
	l1 := `{"kind":"plain","n":1}`
	l2 := `{"kind":"plain","n":2}`
	page := `{"kind":"plain","n":3}`
	if err := os.WriteFile(path, []byte(strings.Join([]string{l1, l2, page}, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	carried := []DeferredSegment{
		{Key: "carried-1", Group: "g1", Offset: 0, EndOffset: int64(len(l1) + 1), SHA256: hashHex([]byte(l1))},
		{Key: "carried-2", Group: "g1", Offset: int64(len(l1) + 1), EndOffset: int64(len(l1) + len(l2) + 2), SHA256: hashHex([]byte(l2))},
	}
	pageOffset := int64(len(l1) + len(l2) + 2)
	pageDraft := TurnDraft{NativeEntryID: "page", Role: RoleUser, Content: page, SourceOffsetEnd: pageOffset}
	builder := &lineBuilder{
		ref:     SourceRef{Kind: "carried", SourceID: "src", Path: path, NativeSessionID: "s1"},
		scan:    ScanResult{NextOffset: pageOffset + int64(len(page)+1), More: true},
		decoder: carriedTransientDecoder{},
		session: carriedTransientSession{},
		start: SourceCursor{
			SourceID:         "src",
			IncarnationState: IncarnationState{CommittedOffset: pageOffset, Deferred: carried},
		},
		deferred:     carriedTransientSession{},
		queue:        cloneDeferred(carried),
		carried:      deferredIdentities(carried),
		lines:        map[int64][]byte{},
		drafts:       []TurnDraft{pageDraft},
		marks:        []turnSourceMark{{offsetEnd: pageOffset}},
		pageSeen:     true,
		stableOffset: pageOffset,
	}
	readAt := ReadRecordAtFn
	t.Cleanup(func() { ReadRecordAtFn = readAt })
	ReadRecordAtFn = func(path string, offset int64, expectedFileID string) ([]byte, error) {
		if offset == carried[1].Offset {
			return nil, errors.New("injected transient read failure")
		}
		return readAt(path, offset, expectedFileID)
	}

	transient, err := builder.finishFlush(FlushRequest{All: true})
	if err != nil {
		t.Fatalf("finishFlush: %v", err)
	}
	if !transient {
		t.Fatal("finishFlush did not report the injected transient read failure")
	}
	if len(builder.queue) != 2 ||
		deferredIdentityOf(builder.queue[0]) != deferredIdentityOf(carried[0]) ||
		deferredIdentityOf(builder.queue[1]) != deferredIdentityOf(carried[1]) {
		t.Fatalf("partially materialized carried segment dropped from the queue: %+v", builder.queue)
	}
	if len(builder.drafts) != 1 || builder.drafts[0].Content != page {
		t.Fatalf("drafts mutated on transient failure: %+v", builder.drafts)
	}
	if len(builder.marks) != 1 || builder.unsupp != 0 {
		t.Fatalf("marks/unsupported mutated on transient failure: marks=%+v unsupp=%d", builder.marks, builder.unsupp)
	}

	// The retry after the transient read recovers must still emit both carried
	// segments ahead of the already-decoded page draft.
	ReadRecordAtFn = readAt
	transient, err = builder.finishFlush(FlushRequest{All: true})
	if err != nil || transient {
		t.Fatalf("retry finishFlush = (%v, %v), want (false, nil)", transient, err)
	}
	if len(builder.queue) != 0 {
		t.Fatalf("retry left carried segments queued: %+v", builder.queue)
	}
	if len(builder.drafts) != 3 || builder.drafts[0].Content != l1 || builder.drafts[1].Content != l2 || builder.drafts[2].Content != page {
		t.Fatalf("retry drafts = %+v, want [l1 l2 page]", builder.drafts)
	}
}

// watermarkingSnapshotSource mimics the SQLite adapter's continuation
// semantics: OpenGeneration hides rows older than the overlap window of the
// persisted watermark and Continuation persists the maximum updated_at of the
// rows reported as committed.
type watermarkingSnapshotSource struct {
	rows     []SnapshotRow
	lastRows []SnapshotRow
}

type watermarkingContinuation struct {
	Watermark int64 `json:"wu,omitempty"`
}

const snapshotWatermarkOverlapMS = int64(5000)

func (s *watermarkingSnapshotSource) OpenGeneration(_ context.Context, _ SourceRef, cursor SourceCursor) (SnapshotGeneration, error) {
	var cont watermarkingContinuation
	if len(cursor.Continuation) > 0 {
		if err := json.Unmarshal(cursor.Continuation, &cont); err != nil {
			return nil, err
		}
	}
	visible := make([]SnapshotRow, 0, len(s.rows))
	for _, row := range s.rows {
		version, err := strconv.ParseInt(row.Version, 10, 64)
		if err != nil {
			return nil, err
		}
		if cont.Watermark > 0 && version < cont.Watermark-snapshotWatermarkOverlapMS {
			continue
		}
		visible = append(visible, row)
	}
	return &watermarkingSnapshotGeneration{source: s, base: cont.Watermark, rows: visible}, nil
}

type watermarkingSnapshotGeneration struct {
	source *watermarkingSnapshotSource
	base   int64
	rows   []SnapshotRow
}

func (g *watermarkingSnapshotGeneration) Rows(context.Context) ([]SnapshotRow, error) {
	return g.rows, nil
}
func (g *watermarkingSnapshotGeneration) PageRows() int    { return 1 }
func (g *watermarkingSnapshotGeneration) PageBytes() int64 { return -1 }
func (g *watermarkingSnapshotGeneration) Continuation(committed []SnapshotRow) json.RawMessage {
	g.source.lastRows = append([]SnapshotRow(nil), committed...)
	maxUpdated := g.base
	for _, row := range committed {
		if updatedMS, err := strconv.ParseInt(row.Version, 10, 64); err == nil && updatedMS > maxUpdated {
			maxUpdated = updatedMS
		}
	}
	encoded, err := json.Marshal(watermarkingContinuation{Watermark: maxUpdated})
	if err != nil {
		panic(err)
	}
	return encoded
}
func (g *watermarkingSnapshotGeneration) Session() *CollectedSession { return nil }
func (g *watermarkingSnapshotGeneration) FileID() string             { return "fid-watermark" }
func (g *watermarkingSnapshotGeneration) Prunable() bool             { return false }
func (g *watermarkingSnapshotGeneration) Close() error               { return nil }

// TestDecodeSnapshotSourceWatermarkDoesNotHideUncommittedOlderRows proves a
// paged poll cannot advance the source watermark past an older still-uncommitted
// changed row just because a newer unchanged row already exists.
func TestDecodeSnapshotSourceWatermarkDoesNotHideUncommittedOlderRows(t *testing.T) {
	first := SnapshotRow{ID: "r-first", Version: "0000000001000", Line: []byte(`{"n":1}`)}
	older := SnapshotRow{ID: "r-older", Version: "0000000002000", Line: []byte(`{"n":2}`)}
	newer := SnapshotRow{ID: "r-newer", Version: "0000000099000", Line: []byte(`{"n":3}`)}
	src := &watermarkingSnapshotSource{rows: []SnapshotRow{first, older, newer}}
	ref := SourceRef{Kind: "snap", SourceID: "src", NativeSessionID: "s1"}
	cursor := SourceCursor{
		SourceID: "src",
		RowDigests: map[string]RowDigest{
			snapshotRowKey(newer.ID): {Digest: hashHex(newer.Line)},
		},
	}
	page1, err := DecodeSnapshotSource(context.Background(), ref, cursor, src, plainSnapshotDecoder{})
	if err != nil {
		t.Fatal(err)
	}
	if !page1.More || len(page1.Turns) != 1 || page1.Turns[0].Content != string(first.Line) {
		t.Fatalf("page 1 = more:%v turns:%+v", page1.More, page1.Turns)
	}
	if len(src.lastRows) != 1 || src.lastRows[0].ID != first.ID {
		t.Fatalf("page 1 reported unchanged or uncommitted rows as committed: %+v", src.lastRows)
	}
	cursor = SourceCursor{
		SourceID: "src",
		IncarnationState: IncarnationState{
			FileID:       page1.FileID,
			Continuation: page1.Continuation,
		},
		RowDigests: page1.RowDigests,
	}
	page2, err := DecodeSnapshotSource(context.Background(), ref, cursor, src, plainSnapshotDecoder{})
	if err != nil {
		t.Fatal(err)
	}
	if page2.More {
		t.Fatalf("page 2 = more:true, want the remaining older changed row")
	}
	if len(page2.Turns) != 1 || page2.Turns[0].Content != string(older.Line) {
		t.Fatalf("older uncommitted row was dropped after the watermark advanced: %+v", page2.Turns)
	}
}
