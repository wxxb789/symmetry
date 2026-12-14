package codex

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

func writeSession(t *testing.T, path string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func appendSession(t *testing.T, path, text string) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.WriteString(text); err != nil {
		t.Fatal(err)
	}
}

func parseProvider(
	t *testing.T,
	provider collector.Provider,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
) collector.ParseDelta {
	t.Helper()
	delta, err := provider.ParseIncremental(context.Background(), ref, cursor, nil)
	if err != nil {
		t.Fatal(err)
	}
	return delta
}

func advanceCursor(ref collector.SourceRef, cursor collector.SourceCursor, delta collector.ParseDelta) collector.SourceCursor {
	last := len(delta.Turns)
	if delta.IncarnationSeq == cursor.IncarnationSeq {
		last += cursor.LastTurnSeq
	}
	return collector.SourceCursor{
		SourceID: ref.SourceID,
		IncarnationState: collector.IncarnationState{
			FileID:          delta.FileID,
			IncarnationSeq:  delta.IncarnationSeq,
			CommittedOffset: delta.NextOffset,
			PrefixSHA256:    delta.PrefixSHA256,
			TailSHA256:      delta.TailSHA256,
			LastTurnSeq:     last,
			Continuation:    delta.Continuation,
			Deferred:        delta.Deferred,
		},
		RowDigests: delta.RowDigests,
	}
}

func refFor(path, sessionID string) collector.SourceRef {
	return collector.SourceRef{
		Kind:            "codex",
		SourceID:        "test:" + path,
		Path:            path,
		NativeSessionID: sessionID,
		Binding:         collector.Binding{Origin: collector.OriginSymmetryRun, RepositorySlug: "symmetry"},
	}
}

// decodeRecordsForTest drives one decoder session over explicit records without
// engine checkpoint stamping, for record-local classification assertions.
func decodeRecordsForTest(
	t *testing.T,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
	records []collector.Record,
) collector.ParseDelta {
	t.Helper()
	session := newSession(ref, cursor, false)
	drafts := make([]collector.TurnDraft, 0, len(records))
	for _, record := range records {
		step, err := session.Decode(record, collector.DecodeRecordContext{})
		if err != nil {
			t.Fatal(err)
		}
		drafts = append(drafts, step.Drafts...)
	}
	return collector.ParseDelta{
		IncarnationSeq: cursor.IncarnationSeq,
		Turns:          drafts,
		Unsupported:    session.Unsupported(),
	}
}
