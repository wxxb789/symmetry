package collector

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v5"
)

// P1-1: Replacing or rewriting a transcript file's header between discovery and
// ScanJSONLVerified MUST abort with ErrSourceIdentityMismatch and NEVER emit
// turns from an unenrolled checkout under the prior repo's authorization.
func TestP1_1_DiscoveryBindingAbortsOnHeaderRewriteOrFileSwap(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "session.jsonl")
	origHeader := `{"type":"session","id":"s1","cwd":"/enrolled/repo"}`
	origBody := `{"type":"message","role":"user","text":"enrolled-turn"}`
	if err := os.WriteFile(path, []byte(origHeader+"\n"+origBody+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, fileID, headerSHA, modTime, err := ReadHeaderAndFileID(ctx, path, maxHeaderVerifyBytes)
	if err != nil {
		t.Fatal(err)
	}
	discoveredRef := SourceRef{
		Kind:                  "claude",
		SourceID:              "claude:p1-1",
		Path:                  path,
		NativeSessionID:       "s1",
		CWD:                   "/enrolled/repo",
		DiscoveryFileID:       fileID,
		DiscoveryHeaderSHA256: headerSHA,
		ModifiedAt:            modTime,
	}

	// Subcase A: Header rewritten in place to point at an unenrolled checkout.
	rewrittenHeader := `{"type":"session","id":"s1","cwd":"/personal/secret-repo"}`
	rewrittenBody := `{"type":"message","role":"user","text":"secret-turn"}`
	if err := os.WriteFile(path, []byte(rewrittenHeader+"\n"+rewrittenBody+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ScanJSONLVerified(ctx, discoveredRef, SourceCursor{SourceID: discoveredRef.SourceID}); !errors.Is(err, ErrSourceIdentityMismatch) {
		t.Fatalf("in-place header rewrite was not rejected with ErrSourceIdentityMismatch: got %v", err)
	}

	// Engine MUST abort without uploading or advancing cursor, and report via OnError.
	var reported []error
	uploader := &flakyUploader{}
	store := NewMemoryCursorStore()
	provider := &stubProvider{
		ref: discoveredRef,
		parse: func(ctx context.Context, ref SourceRef, cur SourceCursor) (ParseDelta, error) {
			scan, err := ScanJSONLVerified(ctx, ref, cur)
			if err != nil {
				return ParseDelta{}, err
			}
			return DeltaFromScan(scan, []TurnDraft{{Role: RoleUser, Content: "should-never-emit"}}), nil
		},
	}
	engine, err := NewEngine(EngineOptions{
		Providers: []Provider{provider},
		Authority: testAuthority(discoveredRef),
		Scrubber:  ScrubberFunc{},
		Uploader:  uploader,
		Cursors:   store,
		OnError:   func(err error) { reported = append(reported, err) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("engine.Sync returned error instead of cleanly aborting for rediscovery: %v", err)
	}
	if len(uploader.attempts) != 0 {
		t.Fatalf("emitted %d batches after header rewrite!", len(uploader.attempts))
	}
	if len(reported) != 1 || !errors.Is(reported[0], ErrSourceIdentityMismatch) {
		t.Fatalf("expected ErrSourceIdentityMismatch reported via OnError, got %#v", reported)
	}
	if _, exists, _ := store.Load(ctx, discoveredRef.SourceID); exists {
		t.Fatal("cursor advanced despite discovery identity mismatch")
	}

	// Subcase B: Atomic pathname replacement with identical header text but new file ID.
	tmpSwap := filepath.Join(dir, "swap.jsonl")
	if err := os.WriteFile(tmpSwap, []byte(origHeader+"\n"+rewrittenBody+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmpSwap, path); err != nil {
		t.Fatal(err)
	}
	if fileID != "" {
		if _, err := ScanJSONLVerified(ctx, discoveredRef, SourceCursor{SourceID: discoveredRef.SourceID}); !errors.Is(err, ErrSourceIdentityMismatch) {
			t.Fatalf("replaced file ID was not rejected with ErrSourceIdentityMismatch: got %v", err)
		}
	}
}

// P1-2: Explicit exclusion of $HOME (even if initialized as an enrolled git
// repo), filesystem root (`/` or Windows drive root), and multi-repo parent
// directories — PLUS literal `git config --get remote.origin.url` (ignoring
// insteadOf URL rewrite configs).
func TestP1_2_ExplicitHomeRootMultiRepoExclusionAndLiteralOriginConfig(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()

	// 1. $HOME initialized as an enrolled git repo MUST still be rejected.
	fakeHome := filepath.Join(base, "home-repo")
	initTestGitRepo(t, fakeHome, "https://example.com/Team/Repo.git")

	origHomeFn := userHomeDirFn
	t.Cleanup(func() { userHomeDirFn = origHomeFn })
	userHomeDirFn = func() (string, error) { return fakeHome, nil }

	auth, err := NewEnrolledAuthority([]Repository{{
		Slug: "Team/Repo", OriginURL: "https://example.com/Team/Repo",
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := auth.Authorize(ctx, SourceRef{
		Kind: "claude", SourceID: "claude:home", NativeSessionID: "s-home", CWD: fakeHome,
	}); err != nil || ok {
		t.Fatalf("$HOME git repo was admitted for ad-hoc collection: ok=%v err=%v", ok, err)
	}

	// 2. Filesystem root (`/` on Unix, drive root `C:\` on Windows) MUST be rejected.
	fsRoot := "/"
	if runtime.GOOS == "windows" {
		vol := filepath.VolumeName(base)
		if vol == "" {
			vol = "C:"
		}
		fsRoot = vol + `\`
	}
	if !excludedAdHocCWD(fsRoot) {
		t.Fatalf("excludedAdHocCWD(%q) = false, want true", fsRoot)
	}
	if _, ok, err := auth.Authorize(ctx, SourceRef{
		Kind: "claude", SourceID: "claude:root", NativeSessionID: "s-root", CWD: fsRoot,
	}); err != nil || ok {
		t.Fatalf("filesystem root %q was admitted: ok=%v err=%v", fsRoot, ok, err)
	}

	// 3. Multi-repo parent directory MUST be rejected even when the parent
	// itself is an enrolled git repository!
	multiParent := filepath.Join(base, "multi-parent")
	initTestGitRepo(t, multiParent, "https://example.com/Team/Repo.git")
	initTestGitRepo(t, filepath.Join(multiParent, "child-a"), "https://example.com/Team/ChildA.git")
	initTestGitRepo(t, filepath.Join(multiParent, "child-b"), "https://example.com/Team/ChildB.git")
	if _, ok, err := auth.Authorize(ctx, SourceRef{
		Kind: "claude", SourceID: "claude:multi", NativeSessionID: "s-multi", CWD: multiParent,
	}); err != nil || ok {
		t.Fatalf("multi-repo parent %q was admitted: ok=%v err=%v", multiParent, ok, err)
	}

	// Also verify rediscovery replay path enforces the exclusion too.
	normalRepo := filepath.Join(base, "normal-repo")
	initTestGitRepo(t, normalRepo, "https://example.com/Team/Repo.git")
	admitted, ok, err := auth.Authorize(ctx, SourceRef{
		Kind: "claude", SourceID: "claude:normal", NativeSessionID: "s-norm", CWD: normalRepo,
	})
	if err != nil || !ok {
		t.Fatalf("normal enrolled repo rejected: ok=%v err=%v", ok, err)
	}
	// Turn normalRepo into a multi-repo parent, restart authority cold, and
	// verify VerifyUnpinnedRediscovery revokes instead of allowing.
	initTestGitRepo(t, filepath.Join(normalRepo, "sub1"), "https://example.com/Team/Sub1.git")
	initTestGitRepo(t, filepath.Join(normalRepo, "sub2"), "https://example.com/Team/Sub2.git")
	authCold, err := NewEnrolledAuthority([]Repository{{
		Slug: "Team/Repo", OriginURL: "https://example.com/Team/Repo",
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	verdict, err := authCold.VerifyUnpinnedRediscovery(ctx, SourceRef{
		Kind: "claude", SourceID: "claude:normal", NativeSessionID: "s-norm", CWD: normalRepo,
	}, OutboxAuthRef{
		Kind:             "claude",
		NativeSessionID:  "s-norm",
		AuthFingerprint:  admitted.AuthFingerprint,
		EnrollmentDigest: admitted.EnrollmentDigest,
		Binding:          admitted.binding(),
	})
	if err != nil || verdict != OutboxAuthRevoked {
		t.Fatalf("rediscovery admitted multi-repo parent: verdict=%v err=%v", verdict, err)
	}

	// 4. Verify git probe uses literal `git config --get remote.origin.url`
	// (NOT `git remote get-url origin`, which applies url.<base>.insteadOf).
	rewriteRepo := filepath.Join(base, "rewrite-repo")
	initTestGitRepo(t, rewriteRepo, "https://personal.example.com/private/repo.git")
	// Add a local url.insteadOf rule that would rewrite personal -> Team/Repo
	// under `git remote get-url origin`, while literal `git config --get remote.origin.url`
	// still returns the true personal URL.
	cmd := exec.Command("git", "-C", rewriteRepo, "config", "url.https://example.com/Team/Repo.git.insteadOf", "https://personal.example.com/private/repo.git")
	if out, cerr := cmd.CombinedOutput(); cerr != nil {
		t.Fatalf("git config insteadOf failed: %v %s", cerr, out)
	}
	if _, ok, err := auth.Authorize(ctx, SourceRef{
		Kind: "claude", SourceID: "claude:rewrite", NativeSessionID: "s-rw", CWD: rewriteRepo,
	}); err != nil || ok {
		t.Fatalf("insteadOf URL rewrite fooled git probe into admitting unenrolled repo: ok=%v err=%v", ok, err)
	}
}

// P1-3: Rule 3 terminal upload rejection vs transient/ACK-uncertain error:
//
//	(a) Terminal rejection (*PermanentRejectError / ErrTerminalReject) reports
//	    the error via OnError and atomically retires the stage while advancing
//	    past the bad line's cursor so the successor emits cleanly.
//	(b) Transient/ACK-uncertain error preserves the pending outbox stage and
//	    replays byte-identical bytes without advancing the cursor.
func TestP1_3_Rule3TerminalUploadRejectionVsTransientReplay(t *testing.T) {
	ctx := context.Background()

	// (a) Terminal rejection advances past the bad line and emits successor.
	t.Run("terminal_reject_retires_and_advances", func(t *testing.T) {
		store := NewMemoryCursorStore()
		var reported []error
		ref := SourceRef{Kind: "claude", SourceID: "claude:p1-3-term", NativeSessionID: "s-term"}
		provider := &stubProvider{
			ref: ref,
			parse: func(_ context.Context, _ SourceRef, cur SourceCursor) (ParseDelta, error) {
				if cur.CommittedOffset == 0 {
					return ParseDelta{
						IncarnationSeq:      1,
						Turns:               []TurnDraft{{Role: RoleUser, Content: "unrepresentable-oversized"}},
						NextOffset:          500,
						PrefixSHA256:        strings.Repeat("a", 64),
						TailSHA256:          strings.Repeat("b", 64),
						More:                true,
						OversizedSingleLine: true,
						LocalBudgetStopped:  true,
					}, nil
				}
				if cur.CommittedOffset == 500 {
					return ParseDelta{
						IncarnationSeq: 1,
						Turns:          []TurnDraft{{Role: RoleUser, Content: "good-successor"}},
						NextOffset:     600,
						PrefixSHA256:   strings.Repeat("c", 64),
						TailSHA256:     strings.Repeat("d", 64),
					}, nil
				}
				return ParseDelta{IncarnationSeq: 1, NextOffset: cur.CommittedOffset, PrefixSHA256: cur.PrefixSHA256, TailSHA256: cur.TailSHA256}, nil
			},
		}
		var uploaded []EncodedBatch
		attempts := 0
		uploader := uploaderFunc(func(_ context.Context, b EncodedBatch) error {
			attempts++
			if attempts == 1 {
				return &PermanentRejectError{Reason: "HTTP 422 unrepresentable record"}
			}
			uploaded = append(uploaded, b)
			return nil
		})
		engine, err := NewEngine(EngineOptions{
			Providers: []Provider{provider},
			Authority: testAuthority(ref),
			Scrubber:  ScrubberFunc{},
			Uploader:  uploader,
			Cursors:   store,
			OnError:   func(err error) { reported = append(reported, err) },
		})
		if err != nil {
			t.Fatal(err)
		}
		// Poll 1 hits terminal rejection on the oversized line: MUST NOT fail
		// the sync or strand the outbox stage; MUST report via OnError and advance offset to 500.
		if err := engine.Sync(ctx); err != nil {
			t.Fatalf("poll 1 failed on terminal reject: %v", err)
		}
		if len(reported) != 1 || !IsTerminalReject(reported[0]) {
			t.Fatalf("expected 1 terminal reject diagnostic, got %#v", reported)
		}
		if _, pending, _ := store.LoadOutbox(ctx, ref.SourceID); pending {
			t.Fatal("terminal reject left outbox stage pending")
		}
		cur1, ok, _ := store.Load(ctx, ref.SourceID)
		if !ok || cur1.CommittedOffset != 500 || cur1.LastTurnSeq != 0 {
			t.Fatalf("cursor after terminal reject = %+v (ok=%v), want offset=500 LastTurnSeq=0", cur1, ok)
		}
		// Poll 2 emits the successor cleanly at turn_seq=1.
		if err := engine.Sync(ctx); err != nil {
			t.Fatalf("poll 2 failed: %v", err)
		}
		if len(uploaded) != 1 {
			t.Fatalf("expected 1 uploaded successor batch, got %d", len(uploaded))
		}
		dec, err := DecodeBoundedIngestBatch(bytes.NewReader(uploaded[0].Payload))
		if err != nil {
			t.Fatal(err)
		}
		if len(dec.Turns) != 1 || dec.Turns[0].ContentText != "good-successor" || dec.Turns[0].TurnSeq != 1 {
			t.Fatalf("successor batch = %+v", dec.Turns)
		}
	})

	// (b) Transient / ACK-uncertain error keeps byte-identical replay and never advances cursor.
	t.Run("transient_error_preserves_byte_identical_replay", func(t *testing.T) {
		store := NewMemoryCursorStore()
		ref := SourceRef{Kind: "claude", SourceID: "claude:p1-3-trans", NativeSessionID: "s-trans"}
		parseCalls := 0
		provider := &stubProvider{
			ref: ref,
			parse: func(_ context.Context, _ SourceRef, cur SourceCursor) (ParseDelta, error) {
				parseCalls++
				if cur.CommittedOffset == 0 {
					return ParseDelta{
						IncarnationSeq: 1,
						Turns:          []TurnDraft{{Role: RoleUser, Content: "original-payload"}},
						NextOffset:     200,
						PrefixSHA256:   strings.Repeat("1", 64),
						TailSHA256:     strings.Repeat("2", 64),
					}, nil
				}
				return ParseDelta{IncarnationSeq: 1, NextOffset: cur.CommittedOffset, PrefixSHA256: cur.PrefixSHA256, TailSHA256: cur.TailSHA256}, nil
			},
		}
		uploader := &flakyUploader{failures: 1}
		engine, err := NewEngine(EngineOptions{
			Providers: []Provider{provider},
			Authority: testAuthority(ref),
			Scrubber:  ScrubberFunc{},
			Uploader:  uploader,
			Cursors:   store,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := engine.Sync(ctx); err == nil {
			t.Fatal("expected transient upload error on poll 1")
		}
		if _, pending, _ := store.LoadOutbox(ctx, ref.SourceID); !pending {
			t.Fatal("transient upload error dropped pending outbox stage")
		}
		if _, exists, _ := store.Load(ctx, ref.SourceID); exists {
			t.Fatal("transient upload error advanced cursor before ACK")
		}
		// Poll 2 replays byte-identical batch.
		if err := engine.Sync(ctx); err != nil {
			t.Fatalf("poll 2 replay failed: %v", err)
		}
		if len(uploader.payloads) != 2 || !bytes.Equal(uploader.payloads[0], uploader.payloads[1]) {
			t.Fatal("transient replay did not resend byte-identical payload")
		}
		if uploader.attempts[0] != uploader.attempts[1] {
			t.Fatalf("transient replay batch_id changed: %s vs %s", uploader.attempts[0], uploader.attempts[1])
		}
	})
}

type uploaderFunc func(context.Context, EncodedBatch) error

func (f uploaderFunc) Upload(ctx context.Context, b EncodedBatch) error { return f(ctx, b) }

// P1-4: Large unterminated tail (> threshold) MUST NOT allocate proportional
// RAM or advance cursor, and MUST succeed cleanly once '\n' is appended.
func TestP1_4_LargeUnterminatedTailZeroAdvanceThenCompletesOnNewline(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "unterminated-big.jsonl")
	const threshold = 128 << 10 // 128 KiB threshold for fast unit test
	// Write a 2 MiB unterminated JSON line (> 16x threshold) without trailing '\n'.
	prefix := `{"id":"big","text":"`
	payload := strings.Repeat("Z", 2<<20)
	suffix := `"}`
	if err := os.WriteFile(path, []byte(prefix+payload+suffix), 0o600); err != nil {
		t.Fatal(err)
	}

	scan1, err := ScanJSONLBounded(ctx, path, SourceCursor{SourceID: "p1-4"}, threshold, maxDeltaLines)
	if err != nil {
		t.Fatalf("ScanJSONLBounded on unterminated tail failed: %v", err)
	}
	if len(scan1.Records) != 0 || scan1.NextOffset != 0 || scan1.Malformed != nil || scan1.More {
		t.Fatalf("unterminated oversized tail changed cursor or returned records: %+v", scan1)
	}
	if scan1.PartialBytes != int64(len(prefix)+len(payload)+len(suffix)) {
		t.Fatalf("PartialBytes = %d, want %d", scan1.PartialBytes, len(prefix)+len(payload)+len(suffix))
	}

	// Verify bounded newline check uses fixed-size buffer via custom ReaderAt
	// that rejects any single ReadAt > 64 KiB when no newline exists.
	memReader := &maxReadCheckReader{
		data:    []byte(prefix + payload + suffix),
		maxRead: 64 << 10,
	}
	recs, consumed, _, _, more, oversized, _, mal, err := readRecordsWithDigests(
		ctx, memReader, 0, int64(len(memReader.data)), threshold, maxDeltaLines, true, nil, nil, true,
	)
	if err != nil {
		t.Fatalf("bounded scan on unterminated tail violated 64 KiB read cap: %v", err)
	}
	if len(recs) != 0 || consumed != 0 || more || oversized || mal != nil {
		t.Fatalf("unexpected result for unterminated oversized tail: recs=%d consumed=%d more=%v oversized=%v mal=%v",
			len(recs), consumed, more, oversized, mal)
	}

	// Now append '\n' and verify the exact oversized line is scanned cleanly.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("\n"); err != nil {
		f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	scan2, err := ScanJSONLBounded(ctx, path, SourceCursor{SourceID: "p1-4"}, threshold, maxDeltaLines)
	if err != nil {
		t.Fatalf("ScanJSONLBounded after appending newline failed: %v", err)
	}
	if len(scan2.Records) != 1 || !scan2.OversizedSingleLine || !scan2.LocalBudgetStopped || scan2.Malformed != nil {
		t.Fatalf("scan2 = recs:%d oversized:%v budgetStopped:%v mal:%v",
			len(scan2.Records), scan2.OversizedSingleLine, scan2.LocalBudgetStopped, scan2.Malformed)
	}
	if scan2.NextOffset != int64(len(prefix)+len(payload)+len(suffix)+1) {
		t.Fatalf("scan2.NextOffset = %d, want %d", scan2.NextOffset, len(prefix)+len(payload)+len(suffix)+1)
	}
}

type maxReadCheckReader struct {
	data    []byte
	maxRead int
}

func (r *maxReadCheckReader) ReadAt(p []byte, off int64) (int, error) {
	if len(p) > r.maxRead {
		return 0, fmt.Errorf("ReadAt len=%d exceeds fixed buffer cap %d", len(p), r.maxRead)
	}
	if off >= int64(len(r.data)) {
		return 0, io.EOF
	}
	n := copy(p, r.data[off:])
	if off+int64(n) >= int64(len(r.data)) {
		return n, io.EOF
	}
	return n, nil
}

// P1-7: Validate the actual encoded & decompressed outbound JSON batch against
// the binding JSON Schema `contracts/v2/archive-ingest-request.schema.json`.
func TestP1_7_EncodedBatchConformsToBindingV2ArchiveIngestSchema(t *testing.T) {
	schemaPath := filepath.Join("..", "..", "..", "contracts", "v2", "archive-ingest-request.schema.json")
	schemaBytes, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatalf("failed to read schema %s: %v", schemaPath, err)
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource("archive-ingest-request.schema.json", bytes.NewReader(schemaBytes)); err != nil {
		t.Fatal(err)
	}
	schema, err := compiler.Compile("archive-ingest-request.schema.json")
	if err != nil {
		t.Fatal(err)
	}

	instanceID := "11111111-2222-3333-4444-555555555555"
	ref := SourceRef{
		Kind:            "claude",
		SourceID:        "claude:schema-check",
		NativeSessionID: "sess-schema-001",
		GitBranch:       "feature/v2-wire",
		ModifiedAt:      time.Date(2026, 6, 10, 12, 30, 45, 123456000, time.UTC),
	}
	store := NewMemoryCursorStore()
	uploader := &flakyUploader{}
	provider := &stubProvider{
		ref: ref,
		parse: func(context.Context, SourceRef, SourceCursor) (ParseDelta, error) {
			return ParseDelta{
				IncarnationSeq: 1,
				NextOffset:     42,
				Session: &CollectedSession{
					HarnessKind:     "claude",
					NativeSessionID: "sess-schema-001",
					GitBranch:       "feature/v2-wire",
					HeadOID:         strings.Repeat("a", 40),
					StartedAt:       time.Date(2026, 6, 10, 12, 0, 0, 500000000, time.UTC),
				},
				Turns: []TurnDraft{
					{
						NativeEntryID: "entry-1",
						Role:          RoleUser,
						Content:       "hello v2 schema",
						OccurredAt:    time.Date(2026, 6, 10, 12, 1, 0, 0, time.UTC),
					},
					{
						NativeEntryID:     "entry-2",
						Role:              RoleToolCall,
						ToolName:          "Read",
						ToolClass:         ToolClassFile,
						FilesTouched:      []string{"daemon/internal/collector/batch.go"},
						StructuredPayload: json.RawMessage(`{"path":"daemon/internal/collector/batch.go"}`),
						OccurredAt:        time.Date(2026, 6, 10, 12, 2, 0, 999999999, time.UTC),
					},
				},
			}, nil
		},
	}
	engine, err := NewEngine(EngineOptions{
		InstanceID: instanceID,
		Providers:  []Provider{provider},
		Authority:  testAuthority(ref),
		Scrubber:   ScrubberFunc{},
		Uploader:   uploader,
		Cursors:    store,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(uploader.batches) != 1 {
		t.Fatalf("expected 1 uploaded batch, got %d", len(uploader.batches))
	}
	batch := uploader.batches[0]
	if !isLowerUUID(batch.BatchID) {
		t.Fatalf("batch_id %q is not UUID-form", batch.BatchID)
	}
	if batch.CompressedBytes > MaxBatchCompressedBytes || batch.DecompressedBytes > MaxBatchDecompressedBytes {
		t.Fatalf("batch caps violated: comp=%d decomp=%d", batch.CompressedBytes, batch.DecompressedBytes)
	}

	gz, err := gzip.NewReader(bytes.NewReader(batch.Payload))
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	rawJSON, err := io.ReadAll(gz)
	if err != nil {
		t.Fatal(err)
	}

	var doc any
	if err := json.Unmarshal(rawJSON, &doc); err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(doc); err != nil {
		t.Fatalf("outbound batch FAILED contracts/v2/archive-ingest-request.schema.json validation:\nerr: %v\npayload: %s", err, rawJSON)
	}

	// Verify exact required root structure via DecodeBoundedArchiveIngestRequest.
	req, err := DecodeBoundedArchiveIngestRequest(bytes.NewReader(batch.Payload))
	if err != nil {
		t.Fatalf("DecodeBoundedArchiveIngestRequest failed: %v", err)
	}
	if req.SchemaVersion != ArchiveIngestSchemaVersion || req.InstanceID != instanceID || req.BatchID != batch.BatchID {
		t.Fatalf("decoded v2 envelope mismatch: %+v", req)
	}
	if len(req.Sessions) != 1 || len(req.Sessions[0].Turns) != 2 {
		t.Fatalf("decoded sessions/turns mismatch: %+v", req.Sessions)
	}
}

// P2-1: Engine.Sync MUST stop at the 64 MiB local threshold per poll instead
// of looping More 32x (~2 GiB) inside one Sync call.
func TestP2_1_EngineStopsAtLocalBudgetThresholdPerSyncPoll(t *testing.T) {
	ctx := context.Background()
	store := NewMemoryCursorStore()
	uploader := &flakyUploader{}
	ref := SourceRef{Kind: "claude", SourceID: "claude:p2-1", NativeSessionID: "s-p2-1"}
	parseCalls := 0
	provider := &stubProvider{
		ref: ref,
		parse: func(_ context.Context, _ SourceRef, cur SourceCursor) (ParseDelta, error) {
			parseCalls++
			switch cur.CommittedOffset {
			case 0:
				return ParseDelta{
					IncarnationSeq:     1,
					Turns:              []TurnDraft{{Role: RoleUser, Content: "poll-1-chunk"}},
					NextOffset:         MaxLocalReadBytes,
					PrefixSHA256:       strings.Repeat("a", 64),
					TailSHA256:         strings.Repeat("b", 64),
					More:               true,
					LocalBudgetStopped: true,
				}, nil
			case MaxLocalReadBytes:
				return ParseDelta{
					IncarnationSeq: 1,
					Turns:          []TurnDraft{{Role: RoleUser, Content: "poll-2-chunk"}},
					NextOffset:     MaxLocalReadBytes + 100,
					PrefixSHA256:   strings.Repeat("a", 64),
					TailSHA256:     strings.Repeat("c", 64),
					More:           false,
				}, nil
			default:
				return ParseDelta{IncarnationSeq: 1, NextOffset: cur.CommittedOffset, PrefixSHA256: cur.PrefixSHA256, TailSHA256: cur.TailSHA256}, nil
			}
		},
	}
	engine, err := NewEngine(EngineOptions{
		Providers: []Provider{provider},
		Authority: testAuthority(ref),
		Scrubber:  ScrubberFunc{},
		Uploader:  uploader,
		Cursors:   store,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Sync 1 MUST stop after hitting the 64 MiB local threshold (only 1 parse call, 1 batch).
	if err := engine.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if parseCalls != 1 || len(uploader.batches) != 1 {
		t.Fatalf("Sync 1 did not stop at local budget threshold: parseCalls=%d batches=%d", parseCalls, len(uploader.batches))
	}

	// Sync 2 processes the remaining lines cleanly.
	if err := engine.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if parseCalls != 2 || len(uploader.batches) != 2 {
		t.Fatalf("Sync 2 did not process remaining lines: parseCalls=%d batches=%d", parseCalls, len(uploader.batches))
	}
}
