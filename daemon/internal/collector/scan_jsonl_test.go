package collector

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func scan(t testing.TB, path string, cursor SourceCursor, maxBytes int64) ScanResult {
	t.Helper()
	result, err := scanJSONLBoundedVerified(context.Background(), path, "", "", cursor, maxBytes, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func committed(result ScanResult) SourceCursor {
	return SourceCursor{IncarnationState: IncarnationState{
		IncarnationSeq: result.IncarnationSeq, CommittedOffset: result.NextOffset,
		PrefixSHA256: result.PrefixSHA256, TailSHA256: result.TailSHA256, FileID: result.FileID,
	}}
}

func lines(result ScanResult) string {
	var out []string
	for _, record := range result.Records {
		out = append(out, string(record.Line))
	}
	return strings.Join(out, "|")
}

func jsonlFile(t testing.TB, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "s.jsonl")
	writeFile(t, path, content)
	return path
}

func TestScanStopsBeforeAMalformedLineUntilItIsFixed(t *testing.T) {
	t.Parallel()
	path := jsonlFile(t, "{\"a\":1}\r\n\n{\"ignored\":true}\n{bad\n{\"d\":4}\n")
	first := scan(t, path, SourceCursor{}, 0)
	if lines(first) != "{\"a\":1}\r|{\"ignored\":true}" || first.Malformed == nil || first.Malformed.Offset != first.NextOffset {
		t.Fatalf("scan: %q next=%d %+v", lines(first), first.NextOffset, first.Malformed)
	}
	writeFile(t, path, "{\"a\":1}\r\n\n{\"ignored\":true}\n{\"c\":3}\n{\"d\":4}\n")
	second := scan(t, path, committed(first), 0)
	if lines(second) != `{"c":3}|{"d":4}` || second.Rewritten || second.Malformed != nil {
		t.Fatalf("after the fix: %q %+v", lines(second), second)
	}
	if _, err := scanJSONLBoundedVerified(context.Background(), t.TempDir(), "", "", SourceCursor{}, 0, 0, nil); err == nil {
		t.Fatal("a directory was scanned")
	}
}

func TestScanByteThresholds(t *testing.T) {
	t.Parallel()
	const limit = 64
	small := `{"n":"` + strings.Repeat("s", 20) + `"}`
	big := `{"n":"` + strings.Repeat("b", 3*limit) + `"}`
	path := jsonlFile(t, small+"\n"+small+"\n"+small+"\n"+big+"\n{"+strings.Repeat("x", 3*limit)+"\n"+small+"\n")
	var got []string
	var cursor SourceCursor
	var malformed int
	for range 10 {
		result := scan(t, path, cursor, limit)
		if result.Malformed != nil {
			malformed++
		}
		got = append(got, lines(result))
		cursor = committed(result)
		if !result.More {
			break
		}
	}
	want := []string{small + "|" + small, small, big, "", small}
	if strings.Join(got, "\n") != strings.Join(want, "\n") || malformed != 1 {
		t.Fatalf("pages (%d malformed):\n%s", malformed, strings.Join(got, "\n"))
	}
}

type largestRead struct {
	io.ReaderAt
	max int
}

func (r *largestRead) ReadAt(p []byte, off int64) (int, error) {
	r.max = max(r.max, len(p))
	return r.ReaderAt.ReadAt(p, off)
}

func TestUnterminatedRecordIsHeldWithoutBufferingItAndEmittedOnce(t *testing.T) {
	t.Parallel()
	const limit = 1 << 10
	head := "{\"a\":1}\n"
	tail := `{"b":"` + strings.Repeat("y", 1<<20)
	reader := &largestRead{ReaderAt: strings.NewReader(tail)}
	_, consumed, _, _, _, _, _, _, err := readRecordsWithDigests(
		context.Background(), reader, 0, int64(len(tail)), limit, 10, true, nil, nil, true)
	if err != nil || consumed != 0 || reader.max > 64<<10 {
		t.Fatalf("consumed=%d largest read=%d err=%v", consumed, reader.max, err)
	}

	path := jsonlFile(t, head+tail)
	first := scan(t, path, SourceCursor{}, limit)
	held := scan(t, path, committed(first), limit)
	if lines(first) != `{"a":1}` || len(held.Records) != 0 || held.NextOffset != int64(len(head)) {
		t.Fatalf("partial record committed: %d", held.NextOffset)
	}
	appendLines(t, path, "\"}\n")
	done := scan(t, path, committed(held), limit)
	if len(done.Records) != 1 || string(done.Records[0].Line) != tail+`"}` {
		t.Fatalf("completed record: %d records", len(done.Records))
	}
	if again := scan(t, path, committed(done), limit); len(again.Records) != 0 {
		t.Fatal("record emitted twice")
	}
}

func TestRewritesStartANewIncarnationAndAppendsDoNot(t *testing.T) {
	t.Parallel()
	random := rand.New(rand.NewPCG(5, 5))
	record := func(c string, n int) string { return `{"p":"` + strings.Repeat(c, n) + "\"}\n" }
	for range 12 {
		initial := record("a", 1+random.IntN(100))
		if random.IntN(2) == 0 {
			initial += record("m", prefixWindowBytes+random.IntN(prefixWindowBytes))
		}
		initial += record("z", 1+random.IntN(100))
		appended := record("n", 1+random.IntN(2*tailWindowBytes))
		flip := func(s string, at int) string { return s[:at] + "Q" + s[at+1:] }
		for name, tc := range map[string]struct {
			content   string
			rewritten bool
		}{
			"append":                  {initial + appended, false},
			"truncation":              {initial[:len(initial)/2], true},
			"same-size prefix change": {flip(initial, 7), true},
			"change in the tail":      {flip(initial, len(initial)-5) + appended, true},
		} {
			path := jsonlFile(t, initial)
			first := scan(t, path, SourceCursor{}, 0)
			writeFile(t, path, tc.content)
			next := scan(t, path, committed(first), 0)
			wantIncarnation, start := 1, len(initial)
			if tc.rewritten {
				wantIncarnation, start = 2, 0
			}
			if next.Rewritten != tc.rewritten || next.IncarnationSeq != wantIncarnation ||
				(len(next.Records) > 0 && next.Records[0].Offset != int64(start)) {
				t.Fatalf("%s: rewritten=%v incarnation=%d", name, next.Rewritten, next.IncarnationSeq)
			}
			// The rolling digests equal a fresh digest of the committed bytes.
			prefix, tail, err := committedDigests(strings.NewReader(tc.content), next.NextOffset)
			if err != nil || next.PrefixSHA256 != prefix || next.TailSHA256 != tail {
				t.Fatalf("%s: digests differ from the file (%v)", name, err)
			}
		}
	}
}

func TestReadsAreBoundToTheCapturedGeneration(t *testing.T) {
	t.Parallel()
	const content = "{\"a\":1}\n"
	// Bytes past the captured size are not read.
	records, consumed, _, _, err := readRecords(context.Background(), strings.NewReader(content+content), 0, int64(len(content)), 0, 10)
	if err != nil || len(records) != 1 || consumed != int64(len(content)) {
		t.Fatalf("records=%d consumed=%d err=%v", len(records), consumed, err)
	}
	if err := readFullAt(strings.NewReader(content), make([]byte, len(content)+1), 0); !errors.Is(err, ErrSourceChangedDuringRead) {
		t.Fatalf("short read: %v", err)
	}
	path := jsonlFile(t, content)
	file, info, err := OpenRegularFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	id := FileID(file, info)
	if err := ensureUnchanged(file, id, info.Size(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	appendLines(t, path, content)
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := ensureUnchanged(file, id, info.Size(), info.ModTime()); !errors.Is(err, ErrSourceChangedDuringRead) {
		t.Fatalf("growth with an unchanged mtime: %v", err)
	}
}

func TestScanAbortsWhenTheDiscoveredSourceWasReplaced(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	header := `{"cwd":"/enrolled"}`
	path := jsonlFile(t, "\n"+header+"\n")
	head, fileID, headerSHA, _, err := ReadHeaderAndFileID(ctx, path, 1024)
	if err != nil || string(head) != header {
		t.Fatalf("header %q %v", head, err)
	}
	ref := SourceRef{Path: path, DiscoveryFileID: fileID, DiscoveryHeaderSHA256: headerSHA}
	if _, err := ScanJSONLVerifiedBudget(ctx, ref, SourceCursor{}, nil); err != nil {
		t.Fatal(err)
	}
	wrongID := ref
	wrongID.DiscoveryFileID = "0:0"
	writeFile(t, path, "\n"+`{"cwd":"/elsewhere"}`+"\n")
	for name, changed := range map[string]SourceRef{"header rewritten": ref, "other file": wrongID} {
		result, err := ScanJSONLVerifiedBudget(ctx, changed, SourceCursor{}, nil)
		if !errors.Is(err, ErrSourceIdentityMismatch) || len(result.Records) != 0 {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestHeaderReadIsBoundedAndCancellable(t *testing.T) {
	t.Parallel()
	blank := bytes.Repeat([]byte("\n"), 4096)
	source := &largestRead{ReaderAt: bytes.NewReader(append(blank, "{}\n"...))}
	if _, err := readFirstNonEmptyLineAt(context.Background(), source, int64(len(blank)+3), 100); err == nil {
		t.Fatal("blank lines did not count against the cap")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := readFirstNonEmptyLineAt(ctx, source, 8, 100); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled read: %v", err)
	}
}
