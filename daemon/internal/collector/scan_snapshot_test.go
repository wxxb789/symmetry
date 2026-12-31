package collector

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"testing"
)

type row struct {
	ID string `json:"id"`
	V  string `json:"v,omitempty"`
	B  string `json:"b,omitempty"`
}

func rowIdentity(record Record) (string, string, bool) {
	var r row
	if json.Unmarshal(record.Line, &r) != nil {
		return "", "", false
	}
	return r.ID, r.V, true
}

func rows(t testing.TB, values ...row) string {
	t.Helper()
	var b strings.Builder
	for _, value := range values {
		b.WriteString(jsonLine(t, value))
	}
	return b.String()
}

func numbered(t testing.TB, n int) string {
	t.Helper()
	values := make([]row, n)
	for i := range values {
		values[i] = row{ID: "r" + itoa(i)}
	}
	return rows(t, values...)
}

func snapshot(t testing.TB, path string, cursor SourceCursor) (SnapshotResult, SourceCursor) {
	t.Helper()
	result, err := scanSnapshotVerified(context.Background(), path, "", "", cursor, rowIdentity)
	if err != nil {
		t.Fatal(err)
	}
	cursor.RowDigests, cursor.CommittedOffset = result.RowDigests, result.NextOffset
	cursor.IncarnationSeq, cursor.FileID = result.IncarnationSeq, result.FileID
	return result, cursor
}

func emitted(result SnapshotResult) string {
	var out []string
	for _, record := range result.Records {
		out = append(out, strings.TrimSpace(string(record.Line)))
	}
	sort.Strings(out)
	return strings.Join(out, "")
}

func TestSnapshotEmitsOnlyNewOrChangedWinners(t *testing.T) {
	t.Parallel()
	a, a2, b := row{ID: "a", V: "1"}, row{ID: "a", V: "2"}, row{ID: "b", V: "1"}
	path := jsonlFile(t, rows(t, a2, b, a))
	first, cursor := snapshot(t, path, SourceCursor{})
	if got := emitted(first); got != `{"id":"a","v":"2"}{"id":"b","v":"1"}` {
		t.Fatalf("winners: %s", got)
	}
	for _, tc := range []struct {
		name, content, want string
	}{
		{"reordered", rows(t, b, a, a2), ""},
		{"one row changed", rows(t, b, a2, row{ID: "b", V: "2"}), `{"id":"b","v":"2"}`},
		{"row vanished", rows(t, a2), ""},
	} {
		writeFile(t, path, tc.content)
		var result SnapshotResult
		result, cursor = snapshot(t, path, cursor)
		if emitted(result) != tc.want {
			t.Fatalf("%s: emitted %s", tc.name, emitted(result))
		}
	}
	if len(cursor.RowDigests) != 1 {
		t.Fatalf("vanished row kept: %d", len(cursor.RowDigests))
	}
}

func TestLargeSnapshotPagesWithoutDuplicates(t *testing.T) {
	t.Parallel()
	const total = 2*maxSnapshotPageRows + 10
	// A duplicate id at both ends of the file must resolve to one winner.
	path := jsonlFile(t, rows(t, row{ID: "dup", V: "2"})+numbered(t, total)+rows(t, row{ID: "dup", V: "1"}))
	seen := map[string]bool{}
	var cursor SourceCursor
	for pages := 1; ; pages++ {
		var result SnapshotResult
		result, cursor = snapshot(t, path, cursor)
		for _, record := range result.Records {
			if seen[record.RowKey] {
				t.Fatal("row emitted twice")
			}
			seen[record.RowKey] = true
		}
		if !result.More {
			if pages != 3 || len(seen) != total+1 {
				t.Fatalf("pages=%d rows=%d", pages, len(seen))
			}
			return
		}
		if pages > 3 {
			t.Fatal("paging does not terminate")
		}
	}
}

func TestIncompleteSnapshotTailChangesNothing(t *testing.T) {
	t.Parallel()
	a, b := row{ID: "a", V: "1"}, row{ID: "b", V: "1"}
	path := jsonlFile(t, rows(t, a, b))
	_, cursor := snapshot(t, path, SourceCursor{})
	for name, tail := range map[string]string{"malformed": "{bad\n" + rows(t, row{ID: "a", V: "3"}), "partial": `{"id":"a","v":"3`} {
		writeFile(t, path, rows(t, row{ID: "a", V: "2"})+tail)
		result, next := snapshot(t, path, cursor)
		if !result.Incomplete || len(result.Records) != 0 || len(result.PrunedRowKeys) != 0 ||
			len(next.RowDigests) != 2 || next.CommittedOffset != cursor.CommittedOffset {
			t.Errorf("%s: %+v", name, result)
		}
		if (result.Malformed != nil) != (name == "malformed") {
			t.Errorf("%s: malformed = %v", name, result.Malformed)
		}
	}

	// A first snapshot persists neither a cursor nor a session baseline.
	ref := newSource(t, "s", row{ID: "a"}, "{bad\n")
	r := newRig(t, ref)
	r.provider.parse = func(ref SourceRef, cursor SourceCursor) (ParseDelta, error) {
		return DecodeSnapshotFile(context.Background(), ref, cursor, lineDecoder{}, rowIdentity)
	}
	r.sync()
	if _, saved := r.cursor(ref.SourceID); saved || r.uploader.attemptCount() != 0 {
		t.Fatal("incomplete first snapshot left state")
	}
	if !errors.As(r.errs.all(), new(*MalformedRecord)) {
		t.Fatalf("not reported: %v", r.errs.all())
	}
}
