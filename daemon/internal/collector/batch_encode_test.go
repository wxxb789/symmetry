package collector

import (
	"bytes"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"strings"
	"testing"
)

func encodeRecords(t testing.TB, turns []CollectedTurn, records []int) []EncodedBatch {
	t.Helper()
	marks := make([]turnSourceMark, 0, len(turns))
	for record, size := range records {
		for range size {
			marks = append(marks, turnSourceMark{offsetEnd: int64(record + 1)})
		}
	}
	batches, err := encodeIngestBatchesAtomicWithSource(
		func(int, int) (BatchSource, error) { return testSource(), nil }, 1, turns, marks)
	if err != nil {
		t.Fatal(err)
	}
	return batches
}

// noise is incompressible, so it reaches the compressed cap first.
func noise(n int) string {
	const alphabet = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ+/"
	random := rand.New(rand.NewPCG(1, uint64(n)))
	out := make([]byte, n)
	for i := range out {
		out[i] = alphabet[random.IntN(len(alphabet))]
	}
	return string(out)
}

func TestBatchesRespectTurnAndByteCapsKeepingRecordsWhole(t *testing.T) {
	t.Parallel()
	short := func(int) string { return "x" }
	compressible := func(int) string { return strings.Repeat("y", 30<<10) }
	// A distinct random body per turn defeats gzip's window.
	distinct := func(i int) string { return noise(30<<10 + i)[:30<<10] }
	for name, tc := range map[string]struct {
		content func(int) string
		records []int // turns per native record
		want    []int // turns per batch; nil checks only the caps and order
	}{
		"turn cap":                         {short, ones(250), []int{100, 100, 50}},
		"records are not split":            {short, []int{60, 60}, []int{60, 60}},
		"over-100 record is chunked":       {short, []int{250}, []int{100, 100, 50}},
		"decompressed cap":                 {compressible, ones(90), nil},
		"compressed cap":                   {distinct, ones(40), nil},
		"record over the wire caps":        {compressible, []int{90}, nil},
		"byte split between whole records": {compressible, []int{40, 40}, []int{40, 40}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			n := 0
			for _, size := range tc.records {
				n += size
			}
			batches := encodeRecords(t, testTurns(n, tc.content), tc.records)
			next := 1
			var sizes []int
			for _, batch := range batches {
				sizes = append(sizes, batch.TurnCount)
				if batch.TurnCount > MaxTurnsPerBatch || len(batch.Payload) > MaxBatchCompressedBytes ||
					len(inflate(t, batch)) > MaxBatchDecompressedBytes {
					t.Fatalf("batch exceeds a cap: %d turns, %d compressed", batch.TurnCount, len(batch.Payload))
				}
				if batch.FirstTurnSeq != next {
					t.Fatalf("batch starts at %d, want %d", batch.FirstTurnSeq, next)
				}
				next = batch.LastTurnSeq + 1
			}
			if next != n+1 {
				t.Fatalf("turns encoded up to %d of %d", next-1, n)
			}
			if tc.want != nil && !equalInts(sizes, tc.want) {
				t.Fatalf("batch sizes %v, want %v", sizes, tc.want)
			}
			if tc.want == nil && len(batches) < 2 {
				t.Fatal("expected a split")
			}
		})
	}
}

func ones(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = 1
	}
	return out
}

func equalInts(a, b []int) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}

func TestEncodingIsDeterministic(t *testing.T) {
	t.Parallel()
	random := rand.New(rand.NewPCG(7, 7))
	for range 20 {
		turns := testTurns(1+random.IntN(120), func(int) string { return noise(random.IntN(200)) })
		first, err := EncodeIngestBatch(testSource(), 1, turns)
		if err != nil {
			t.Fatal(err)
		}
		second, _ := EncodeIngestBatch(testSource(), 1, turns)
		for i := range first {
			if first[i].BatchID != second[i].BatchID || !bytes.Equal(first[i].Payload, second[i].Payload) || !isLowerUUID(first[i].BatchID) {
				t.Fatal("same input encoded differently")
			}
		}
		turns[0].ContentText += "!"
		changed, _ := EncodeIngestBatch(testSource(), 1, turns)
		if changed[0].BatchID == first[0].BatchID {
			t.Fatal("different content reused the batch id")
		}
	}
}

func TestInvalidSourceIdentityAndSequencesAreRejectedNotTruncated(t *testing.T) {
	t.Parallel()
	long := func(n int) string { return strings.Repeat("a", n+1) }
	for name, edit := range map[string]func(*BatchSource){
		"no native session":     func(s *BatchSource) { s.NativeSessionID = "" },
		"no kind":               func(s *BatchSource) { s.HarnessKind = "" },
		"no origin":             func(s *BatchSource) { s.Origin = "" },
		"bad instance id":       func(s *BatchSource) { s.InstanceID = "nope" },
		"bad head oid":          func(s *BatchSource) { s.HeadOID = "HEAD" },
		"long native session":   func(s *BatchSource) { s.NativeSessionID = long(MaxNativeSessionIDBytes) },
		"long owner session":    func(s *BatchSource) { s.OwnerSessionID = long(MaxNativeSessionIDBytes) },
		"long repository":       func(s *BatchSource) { s.RepositorySlug = long(MaxRepositorySlugBytes) },
		"long branch":           func(s *BatchSource) { s.GitBranch = long(MaxGitBranchBytes) },
		"long title":            func(s *BatchSource) { s.Title = long(MaxTitleBytes) },
		"long seed source":      func(s *BatchSource) { s.SeedSourceSessionID = long(MaxNativeSessionIDBytes) },
		"bad seed receipt":      func(s *BatchSource) { s.SeedReceiptSHA256 = "abc" },
		"bad seed digest":       func(s *BatchSource) { s.SeedEntryDigests = []string{"abc"} },
		"too many seed digests": func(s *BatchSource) { s.SeedEntryDigests = make([]string, MaxSeedEntryDigests+1) },
		"seed incarnation":      func(s *BatchSource) { s.SeedIncarnationSeq = MaxPGInt32 + 1 },
		"seed boundary":         func(s *BatchSource) { s.SeedUpToTurnSeq = MaxPGInt32 + 1 },
	} {
		source := testSource()
		edit(&source)
		if _, err := EncodeIngestBatch(source, 1, testTurns(1, func(int) string { return "x" })); !errors.Is(err, ErrInvalidBatch) {
			t.Errorf("%s: %v", name, err)
		}
	}
	largest := testSource()
	largest.SeedIncarnationSeq, largest.SeedUpToTurnSeq = MaxPGInt32, MaxPGInt32
	if _, err := EncodeIngestBatch(largest, 1, testTurns(1, func(int) string { return "x" })); err != nil {
		t.Errorf("largest seed coordinates: %v", err)
	}
	for _, seq := range []int{-1, 0, 1, MaxPGInt32, MaxPGInt32 + 1} {
		valid := seq >= 1 && seq <= MaxPGInt32
		turns := testTurns(1, func(int) string { return "x" })
		turns[0].TurnSeq = seq
		if _, err := EncodeIngestBatch(testSource(), 1, turns); (err == nil) != valid {
			t.Errorf("turn_seq %d: %v", seq, err)
		}
		turns = testTurns(1, func(int) string { return "x" })
		turns[0].IncarnationSeq = seq
		if _, err := EncodeIngestBatch(testSource(), seq, turns); (err == nil) != valid {
			t.Errorf("incarnation_seq %d: %v", seq, err)
		}
	}
}

func TestEncodedRequestsSatisfyTheContractSchema(t *testing.T) {
	t.Parallel()
	full := testSource()
	full.InstanceID, full.RunID, full.RepositorySlug = testRunID, testRunID, "team/repo"
	full.Origin, full.GitBranch, full.HeadOID = OriginSymmetryRun, "main", strings.Repeat("a", 40)
	full.SeedSourceSessionID, full.SeedSourceHarnessKind = "origin", "codex"
	full.SeedIncarnationSeq, full.SeedUpToTurnSeq = 2, 3
	// The widest envelope every cap allows still leaves room for one turn.
	widest := full
	widest.NativeSessionID = strings.Repeat("n", MaxNativeSessionIDBytes)
	widest.SeedSourceSessionID = widest.NativeSessionID
	widest.RepositorySlug = strings.Repeat("r", MaxRepositorySlugBytes)
	widest.GitBranch = strings.Repeat("b", MaxGitBranchBytes)

	rich := testTurns(2, func(i int) string { return strings.Repeat("z", i*MaxContentTextBytes) })
	rich[0] = CollectedTurn{
		IncarnationSeq: 1, TurnSeq: 1, Role: RoleToolResult, ContentSHA256: hashHex(nil),
		NativeEntryID: "entry", ParentEntryID: "parent", Model: "model", ToolName: "Read",
		FilesTouched: []string{"a.go"}, StructuredPayload: json.RawMessage(`{"exit_code":0}`),
		ContentTruncated: true, OmittedBytes: 7, IsImportedSeed: true,
	}
	// A tool call may carry no content at all.
	rich = append(rich, CollectedTurn{IncarnationSeq: 1, TurnSeq: 3, Role: RoleToolCall, ContentSHA256: hashHex(nil)})
	for name, source := range map[string]BatchSource{"minimal": testSource(), "full": full, "widest": widest} {
		batches, err := EncodeIngestBatch(source, 1, rich)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for _, batch := range batches {
			raw := inflate(t, batch)
			if err := validateArchiveRequest(raw); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if name == "minimal" && bytes.Contains(raw, []byte("seeded_")) {
				t.Fatalf("unset seed coordinates were sent: %s", raw)
			}
		}
	}
}
