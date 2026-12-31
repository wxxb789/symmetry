package collector

import (
	"context"
	"testing"
)

// oversizedDelta is the parse result of one isolated oversized record ending at
// offset 100, so no 64 MiB fixture is needed.
func oversizedDelta(drafts ...TurnDraft) func(SourceRef, SourceCursor) (ParseDelta, error) {
	return func(_ SourceRef, cursor SourceCursor) (ParseDelta, error) {
		if cursor.CommittedOffset >= 100 {
			return ParseDelta{NextOffset: 100, IncarnationSeq: 1}, nil
		}
		return ParseDelta{
			IncarnationSeq: 1, NextOffset: 100, Turns: drafts,
			OversizedSingleLine: true, OversizedRecordOffsetEnd: 100,
		}, nil
	}
}

func ownDrafts(n int) []TurnDraft {
	drafts := make([]TurnDraft, n)
	for i := range drafts {
		drafts[i] = TurnDraft{Role: RoleUser, Content: "big" + itoa(i), SourceOffsetEnd: 100}
	}
	return drafts
}

func TestTerminalRejectionRetiresOnlyAnIsolatedOversizedRecord(t *testing.T) {
	t.Parallel()
	deferred := TurnDraft{Role: RoleUser, Content: "older fallback", DeferredCheckpoint: true, OriginOffsetEnd: 40, SourceOffsetEnd: 40}
	for name, tc := range map[string]struct {
		drafts  []TurnDraft
		normal  bool
		reject  int // attempt that is rejected
		retired bool
		lastSeq int
	}{
		"first chunk":                 {drafts: ownDrafts(1), reject: 1, retired: true},
		"later chunk keeps acked seq": {drafts: ownDrafts(150), reject: 2, retired: true, lastSeq: 100},
		"carries an older deferred":   {drafts: append([]TurnDraft{deferred}, ownDrafts(1)...), reject: 1},
		"normal multi-record delta":   {drafts: ownDrafts(2), normal: true, reject: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ref := newSource(t, "s")
			r := newRig(t, ref)
			parse := oversizedDelta(tc.drafts...)
			if tc.normal {
				inner := parse
				parse = func(ref SourceRef, cursor SourceCursor) (ParseDelta, error) {
					delta, err := inner(ref, cursor)
					delta.OversizedSingleLine = false
					return delta, err
				}
			}
			r.provider.parse = parse
			r.uploader.fail = func(n int, _ EncodedBatch) error {
				if n == tc.reject {
					return rejected422
				}
				return nil
			}
			err := r.engine().Sync(context.Background())
			stage, pending := r.stage(ref.SourceID)
			cursor, saved := r.cursor(ref.SourceID)
			if tc.retired {
				if err != nil || pending || cursor.CommittedOffset != 100 || cursor.LastTurnSeq != tc.lastSeq {
					t.Fatalf("not retired: err=%v pending=%v cursor=%+v", err, pending, cursor)
				}
				if !IsTerminalReject(r.errs.all()) {
					t.Fatalf("retirement not reported: %v", r.errs.all())
				}
				return
			}
			if err == nil || !pending || stage.Blocked == nil || saved {
				t.Fatalf("must block without advancing: err=%v pending=%v saved=%v", err, pending, saved)
			}
		})
	}
}

// An encode failure is decided locally, before anything is staged.
func TestEncodeFailureSkipsOnlyAnIsolatedOversizedRecord(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		drafts []TurnDraft
		skip   bool
	}{
		"isolated":               {ownDrafts(1), true},
		"older deferred present": {[]TurnDraft{{Role: RoleUser, Content: "older", DeferredCheckpoint: true}, ownDrafts(1)[0]}, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ref := newSource(t, "s")
			ref.NativeSessionID = "" // no envelope can be built without it
			r := newRig(t, ref)
			r.provider.parse = oversizedDelta(tc.drafts...)
			err := r.engine().Sync(context.Background())
			cursor, saved := r.cursor(ref.SourceID)
			if tc.skip != (err == nil) || tc.skip != saved || (tc.skip && cursor.CommittedOffset != 100) || r.uploader.attemptCount() != 0 {
				t.Fatalf("err=%v saved=%v cursor=%+v", err, saved, cursor)
			}
		})
	}
}
