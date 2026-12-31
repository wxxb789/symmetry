// Package adaptertest is the shared test infrastructure of the harness adapter
// packages: transcript files, an incremental reader, and a collector engine
// over a real cursor store. It is test infrastructure and must not be imported by
// production code.
package adaptertest

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

// Write replaces path with the newline-terminated records.
func Write(t testing.TB, path string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, joinLines(lines), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Append adds newline-terminated records to path.
func Append(t testing.TB, path string, lines ...string) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.Write(joinLines(lines)); err != nil {
		t.Fatal(err)
	}
}

func joinLines(lines []string) []byte {
	if len(lines) == 0 {
		return nil
	}
	return []byte(strings.Join(lines, "\n") + "\n")
}

// Repeat returns n copies of line, to push later records onto the next page.
func Repeat(line string, n int) []string {
	return slices.Repeat([]string{line}, n)
}

// PageLines is the number of records one parser page holds.
const PageLines = 2048

// Reader polls one source the way the engine does, carrying the cursor forward.
type Reader struct {
	t        testing.TB
	provider collector.Provider
	Ref      collector.SourceRef
	Cursor   collector.SourceCursor
}

// Open writes a transcript into its own directory and reads it as sessionID of
// an authorized Symmetry run.
func Open(t testing.TB, provider collector.Provider, sessionID string, lines ...string) *Reader {
	t.Helper()
	path := filepath.Join(t.TempDir(), "session.jsonl")
	Write(t, path, lines...)
	return Read(t, provider, collector.SourceRef{
		Kind:            provider.Kind(),
		SourceID:        "test:" + sessionID,
		Path:            path,
		NativeSessionID: sessionID,
		Binding:         collector.Binding{Origin: collector.OriginSymmetryRun, RepositorySlug: "symmetry"},
	})
}

// Read polls an already described source.
func Read(t testing.TB, provider collector.Provider, ref collector.SourceRef) *Reader {
	return &Reader{t: t, provider: provider, Ref: ref, Cursor: collector.SourceCursor{SourceID: ref.SourceID}}
}

// Append adds records to the transcript behind the reader.
func (r *Reader) Append(lines ...string) {
	r.t.Helper()
	Append(r.t, r.Ref.Path, lines...)
}

// Poll parses the next page and commits the cursor past it.
func (r *Reader) Poll() collector.ParseDelta {
	r.t.Helper()
	delta, err := r.provider.ParseIncremental(context.Background(), r.Ref, r.Cursor, nil)
	if err != nil {
		r.t.Fatal(err)
	}
	seq := len(delta.Turns)
	if delta.IncarnationSeq == r.Cursor.IncarnationSeq {
		seq += r.Cursor.LastTurnSeq
	}
	session := r.Cursor.Session
	if delta.Session != nil {
		copied := *delta.Session
		session = &copied
	}
	r.Cursor = collector.SourceCursor{
		SourceID: r.Ref.SourceID,
		IncarnationState: collector.IncarnationState{
			FileID:          delta.FileID,
			IncarnationSeq:  delta.IncarnationSeq,
			CommittedOffset: delta.NextOffset,
			PrefixSHA256:    delta.PrefixSHA256,
			TailSHA256:      delta.TailSHA256,
			LastTurnSeq:     seq,
			Continuation:    delta.Continuation,
			Deferred:        delta.Deferred,
		},
		RowDigests: delta.RowDigests,
		Session:    session,
	}
	return delta
}

// Discover returns the single source provider finds under root.
func Discover(t testing.TB, provider collector.Provider, root string) collector.SourceRef {
	t.Helper()
	refs, err := provider.Discover(context.Background(), []string{root})
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 1 {
		t.Fatalf("discovered %d sources, want 1: %+v", len(refs), refs)
	}
	return refs[0]
}

// Contents lists the text of each draft.
func Contents(drafts []collector.TurnDraft) []string {
	out := make([]string, len(drafts))
	for i, draft := range drafts {
		out[i] = draft.Content
	}
	return out
}

// Entry returns the draft with the native entry id.
func Entry(t testing.TB, drafts []collector.TurnDraft, id string) collector.TurnDraft {
	t.Helper()
	for _, draft := range drafts {
		if draft.NativeEntryID == id {
			return draft
		}
	}
	t.Fatalf("no draft with entry %q in %+v", id, drafts)
	return collector.TurnDraft{}
}
