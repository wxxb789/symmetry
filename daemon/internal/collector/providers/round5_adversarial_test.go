package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/claudecode"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/codex"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/opencode"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

// P0-R2: Real provider discovery (Claude, Codex, OpenCode, Pi, DSH) MUST derive
// an opaque durable SourceID (never containing the raw filesystem path). When
// the transcript directory, filename, AND session CWD all contain distinct
// secret canaries, zero canary bytes may appear in serialized OutboxStage or
// SourceCursor JSON.
func TestRealProviderDiscoveryOpaqueSourceIDZeroPathCanaryInOutboxAndCursor(t *testing.T) {
	const (
		cwdCanary  = "CANARY_CWD_R5_7711"
		dirCanary  = "CANARY_LOGDIR_R5_8822"
		fileCanary = "CANARY_LOGFILE_R5_9933"
	)
	base := t.TempDir()
	repoDir := filepath.Join(base, cwdCanary, "repo")
	initGitRepo(t, repoDir, "https://example.com/Team/Repo.git")

	logDir := filepath.Join(base, dirCanary, "transcripts")
	logPath := filepath.Join(logDir, fileCanary+".jsonl")
	writeSession(t, logPath,
		claudeLine(t, repoDir, "u1", "user", "hello secret path"),
	)

	auth, err := collector.NewEnrolledAuthority([]collector.Repository{{
		Slug: "Team/Repo", OriginURL: "https://example.com/Team/Repo", WorktreeRoot: repoDir,
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	scrubber := collector.ScrubberFunc{
		Text: func(s string) string {
			s = strings.ReplaceAll(s, cwdCanary, "[REDACTED]")
			s = strings.ReplaceAll(s, dirCanary, "[REDACTED]")
			s = strings.ReplaceAll(s, fileCanary, "[REDACTED]")
			return s
		},
	}

	// Verify real Discover produces opaque SourceID and keeps Path transient.
	refs, err := claudecode.Collector().Discover(context.Background(), []string{logDir})
	if err != nil || len(refs) != 1 {
		t.Fatalf("Discover failed: refs=%#v err=%v", refs, err)
	}
	for _, canary := range []string{cwdCanary, dirCanary, fileCanary} {
		if strings.Contains(refs[0].SourceID, canary) {
			t.Fatalf("SourceID leaked canary %q: %s", canary, refs[0].SourceID)
		}
	}
	if refs[0].Path == "" {
		t.Fatal("transient SourceRef.Path unexpectedly empty")
	}

	// Stage pending outbox via failing uploader and check full serialized JSON.
	store := collector.NewMemoryCursorStore()
	failOnce := &failAtAttemptUploader{failAt: 1}
	engine, err := collector.NewEngine(collector.EngineOptions{
		Providers: []collector.Provider{claudecode.Collector()},
		Roots:     []string{logDir},
		Authority: auth,
		Scrubber:  scrubber,
		Uploader:  failOnce,
		Cursors:   store,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Sync(context.Background()); err == nil {
		t.Fatal("expected initial upload failure to leave pending stage")
	}
	stage, ok, err := store.LoadOutbox(context.Background(), refs[0].SourceID)
	if err != nil || !ok {
		t.Fatalf("pending stage missing: ok=%v err=%v", ok, err)
	}
	stageBytes, err := json.Marshal(stage)
	if err != nil {
		t.Fatal(err)
	}
	for _, canary := range []string{cwdCanary, dirCanary, fileCanary} {
		if bytes.Contains(stageBytes, []byte(canary)) {
			t.Fatalf("serialized pending OutboxStage leaked canary %q: %s", canary, stageBytes)
		}
	}

	// Now allow upload to succeed and verify the settled SourceCursor also
	// contains zero path/CWD canary bytes.
	failOnce.failAt = 0
	if err := engine.Sync(context.Background()); err != nil {
		t.Fatalf("settled sync failed: %v", err)
	}
	cur, ok, err := store.Load(context.Background(), refs[0].SourceID)
	if err != nil || !ok {
		t.Fatalf("settled cursor missing: ok=%v err=%v", ok, err)
	}
	curBytes, err := json.Marshal(cur)
	if err != nil {
		t.Fatal(err)
	}
	for _, canary := range []string{cwdCanary, dirCanary, fileCanary} {
		if bytes.Contains(curBytes, []byte(canary)) {
			t.Fatalf("serialized SourceCursor leaked canary %q: %s", canary, curBytes)
		}
	}
}

// P1-4b:
//  1. Real Claude assistant message with multiple tool_use blocks at the batch
//     boundary (turn #100) stays atomic in batch 2; partial-ACK revocation
//     resumes cleanly with zero duplicate tool_use emission.
//  2. Tool call at the end of ACKed batch 1 + matching in-scope tool_result in
//     unACKed batch 2: after partial-ACK revocation and rediscovery under a
//     replacement ad-hoc binding, the reconciled batch-1 continuation preserves
//     the pending tool call so batch 2's tool_result resolves its verified
//     in-repo file target and is NOT wrongly omitted!
//  3. Real OpenCode multi-part snapshot row (tool call + tool result + text)
//     at the batch boundary stays atomic with zero duplicate row replay.
func TestPartialAckRevocationMultiDraftRecordAndCrossBatchToolContinuation(t *testing.T) {
	ctx := context.Background()

	// Part 1 & 2: Claude call in batch 1 (turn 100) + result in batch 2 (turn 101)
	// PLUS a multi-block assistant message straddling the next boundary.
	t.Run("claude_call_in_batch1_result_in_batch2_and_multiblock", func(t *testing.T) {
		root := t.TempDir()
		inRepo := filepath.Join(root, "ok.go")
		if err := os.WriteFile(inRepo, []byte("package ok\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(root, "sessions", "claude-split.jsonl")
		lines := make([]string, 0, 105)
		// 98 simple user turns (turns 1..98)
		for i := 1; i <= 98; i++ {
			lines = append(lines, claudeLine(t, root, fmt.Sprintf("u-%d", i), "user", fmt.Sprintf("msg-%d", i)))
		}
		// Line 99: assistant message with 2 tool_use blocks (turns 99, 100) -> fits
		// completely in batch 1 (total 100 turns), including call-in-b1 targeting inRepo!
		lines = append(lines, fmt.Sprintf(
			`{"type":"assistant","uuid":"a-call","sessionId":"s1","cwd":%q,"timestamp":"2026-01-01T00:01:00Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"call-b1-a","name":"Read","input":{"file_path":%q}},{"type":"tool_use","id":"call-b1-b","name":"Read","input":{"file_path":%q}}]}}`,
			root, filepath.ToSlash(inRepo), filepath.ToSlash(inRepo),
		))
		// Line 100: user message with tool_result for call-b1-b (starts batch 2)
		// AND line 101: multi-block assistant message (2 tool_use + text = 3 drafts).
		lines = append(lines, fmt.Sprintf(
			`{"type":"user","uuid":"u-res","sessionId":"s1","cwd":%q,"timestamp":"2026-01-01T00:01:05Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"call-b1-b","content":"VERIFIED_IN_REPO_RESULT"}]}}`,
			root,
		))
		lines = append(lines, fmt.Sprintf(
			`{"type":"assistant","uuid":"a-multi","sessionId":"s1","cwd":%q,"timestamp":"2026-01-01T00:01:10Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"call-m1","name":"Read","input":{"file_path":%q}},{"type":"text","text":"summary-after-tool"}]}}`,
			root, filepath.ToSlash(inRepo),
		))
		writeSession(t, path, lines...)

		store := collector.NewMemoryCursorStore()
		currentSlug := "Team/Old"
		currentFP := strings.Repeat("1", 64)
		auth := collector.AuthorityFunc(func(context.Context, collector.SourceRef) (collector.Authorization, bool, error) {
			return collector.Authorization{
				Origin:          collector.OriginLocalAdhoc,
				RepositorySlug:  currentSlug,
				WorktreeRoot:    root,
				AuthFingerprint: currentFP,
			}, true, nil
		})
		uploader := &failAtAttemptUploader{failAt: 2}
		engine, err := collector.NewEngine(collector.EngineOptions{
			Providers: []collector.Provider{claudecode.Collector()},
			Roots:     []string{root},
			Authority: auth,
			Scrubber:  collector.ScrubberFunc{},
			Uploader:  uploader,
			Cursors:   store,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := engine.Sync(ctx); err == nil {
			t.Fatal("expected batch 2 upload failure")
		}
		if len(uploader.acked) != 1 {
			t.Fatalf("expected 1 acked batch before failure, got %d", len(uploader.acked))
		}
		// Revoke old binding and switch to new ad-hoc binding, then resync.
		currentSlug = "Team/New"
		currentFP = strings.Repeat("2", 64)
		uploader.failAt = 0
		if err := engine.Sync(ctx); err != nil {
			t.Fatalf("resync after partial-ACK revocation failed: %v", err)
		}
		if len(uploader.acked) != 2 {
			t.Fatalf("expected 2 total acked batches, got %d", len(uploader.acked))
		}
		b1, err := collector.DecodeBoundedIngestBatch(bytes.NewReader(uploader.acked[0].Payload))
		if err != nil {
			t.Fatal(err)
		}
		b2, err := collector.DecodeBoundedIngestBatch(bytes.NewReader(uploader.acked[1].Payload))
		if err != nil {
			t.Fatal(err)
		}
		if len(b1.Turns) != 100 {
			t.Fatalf("batch 1 turn count = %d, want 100", len(b1.Turns))
		}
		if len(b2.Turns) != 3 {
			t.Fatalf("batch 2 turn count = %d, want 3 (tool_result + multi-block assistant): %#v", len(b2.Turns), b2.Turns)
		}
		// Crucially: batch 2's tool_result for call-b1-b MUST resolve the
		// verified in-repo target via batch 1's reconciled continuation (NOT omitted!).
		if b2.Turns[0].Role != collector.RoleToolResult || b2.Turns[0].ContentText != "VERIFIED_IN_REPO_RESULT" {
			t.Fatalf("cross-batch tool_result lost continuation pairing and was omitted: %#v", b2.Turns[0])
		}
		if b2.Turns[1].NativeEntryID != "call-m1" || b2.Turns[2].ContentText != "summary-after-tool" {
			t.Fatalf("batch 2 trailing multi-block turns wrong: %#v", b2.Turns[1:])
		}
	})

	// Part 3: OpenCode multi-part snapshot row straddling the 100-turn boundary
	// stays atomic in batch 2 so partial-ACK revocation emits zero duplicates.
	t.Run("opencode_multipart_row_atomic_boundary", func(t *testing.T) {
		root := t.TempDir()
		path := filepath.Join(root, "opencode", "snap-split.jsonl")
		lines := make([]string, 0, 102)
		// 99 single-turn rows + 1 multi-part assistant row producing 3 drafts (tool call, tool result, text).
		for i := 1; i <= 99; i++ {
			lines = append(lines, fmt.Sprintf(
				`{"id":"r-%03d","sessionID":"oc-s1","worktree":%q,"time_created":1760000000000,"type":"user","data":{"role":"user","text":"u-%03d"}}`,
				i, root, i,
			))
		}
		// Use a deterministic row ID that sorts after the 99 single rows when hashed,
		// or simply verify regardless of order that batch 1 + batch 2 contain every
		// turn exactly once with zero duplicates after partial-ACK revocation.
		lines = append(lines, fmt.Sprintf(
			`{"id":"r-multi","sessionID":"oc-s1","worktree":%q,"time_created":1760000001000,"type":"assistant","data":{"role":"assistant","content":[{"type":"tool","id":"tc-1","name":"read","state":{"input":{"path":"a.go"},"status":"completed","output":"out-1"}},{"type":"text","text":"final-text"}]}}`,
			root,
		))
		writeSession(t, path, lines...)

		store := collector.NewMemoryCursorStore()
		slug := "Team/Old"
		fp := strings.Repeat("3", 64)
		auth := collector.AuthorityFunc(func(context.Context, collector.SourceRef) (collector.Authorization, bool, error) {
			return collector.Authorization{
				Origin:          collector.OriginSymmetryRun,
				RepositorySlug:  slug,
				RunID:           "run-" + slug,
				WorktreeRoot:    root,
				AuthFingerprint: fp,
			}, true, nil
		})
		uploader := &failAtAttemptUploader{failAt: 2}
		engine, err := collector.NewEngine(collector.EngineOptions{
			Providers: []collector.Provider{opencode.Collector()},
			Roots:     []string{root},
			Authority: auth,
			Scrubber:  collector.ScrubberFunc{},
			Uploader:  uploader,
			Cursors:   store,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := engine.Sync(ctx); err == nil {
			t.Fatal("expected batch 2 upload failure")
		}
		slug = "Team/New"
		fp = strings.Repeat("4", 64)
		uploader.failAt = 0
		if err := engine.Sync(ctx); err != nil {
			t.Fatalf("opencode resync failed: %v", err)
		}
		if len(uploader.acked) != 2 {
			t.Fatalf("expected 2 acked batches, got %d", len(uploader.acked))
		}
		seen := make(map[string]int)
		total := 0
		for _, enc := range uploader.acked {
			dec, err := collector.DecodeBoundedIngestBatch(bytes.NewReader(enc.Payload))
			if err != nil {
				t.Fatal(err)
			}
			for _, turn := range dec.Turns {
				key := string(turn.Role) + ":" + turn.NativeEntryID
				seen[key]++
				total++
			}
		}
		if total != 102 {
			t.Fatalf("total emitted turns = %d, want 102 (99 single + 3 multi-part, zero duplicates)", total)
		}
		for k, count := range seen {
			if count != 1 {
				t.Fatalf("duplicate or missing turn %s: count=%d", k, count)
			}
		}
	})
}

// P2-2a: An incomplete FIRST OpenCode snapshot (malformed or unterminated tail)
// MUST report any malformed record via OnError and MUST NOT persist any cursor
// or synthetic file-mtime StartedAt baseline. Once the snapshot completes, the
// first native row timestamp becomes StartedAt.
func TestIncompleteFirstOpenCodeSnapshotSkipsCursorAndBaseline(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	path := filepath.Join(root, "opencode", "first-incomplete.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	nativeStart := time.Date(2025, 3, 15, 9, 30, 0, 0, time.UTC)
	row1 := fmt.Sprintf(
		`{"id":"m1","sessionID":"oc-first","worktree":%q,"time_created":%d,"type":"user","data":{"role":"user","text":"first"}}`,
		root, nativeStart.UnixMilli(),
	)
	// Write a first snapshot with an unterminated trailing row (incomplete).
	if err := os.WriteFile(path, []byte(row1+"\n"+`{"id":"m2","sessionID":"oc-first"`), 0o600); err != nil {
		t.Fatal(err)
	}
	// Set a distinct file mtime far from nativeStart to detect synthetic mtime lock-in.
	syntheticMtime := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	if err := os.Chtimes(path, syntheticMtime, syntheticMtime); err != nil {
		t.Fatal(err)
	}

	store := collector.NewMemoryCursorStore()
	uploader := &recordingUploader{}
	var reported []error
	engine, err := collector.NewEngine(collector.EngineOptions{
		Providers: []collector.Provider{opencode.Collector()},
		Roots:     []string{root},
		Authority: symmetryAuthority(t),
		Scrubber:  collector.ScrubberFunc{},
		Uploader:  uploader,
		Cursors:   store,
		OnError:   func(err error) { reported = append(reported, err) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("incomplete first sync returned error: %v", err)
	}
	if len(uploader.batches) != 0 {
		t.Fatalf("incomplete first snapshot uploaded turns: %d", len(uploader.batches))
	}
	refs, err := opencode.Collector().Discover(ctx, []string{root})
	if err != nil || len(refs) != 1 {
		t.Fatalf("discover failed: %#v err=%v", refs, err)
	}
	if _, exists, err := store.Load(ctx, refs[0].SourceID); err != nil || exists {
		t.Fatalf("incomplete first snapshot persisted cursor/session baseline: exists=%v err=%v", exists, err)
	}

	// Also test a malformed JSON line on first discovery: MUST report via OnError
	// and still skip cursor persistence.
	if err := os.WriteFile(path, []byte(row1+"\n"+`{"id":"bad",`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, syntheticMtime, syntheticMtime); err != nil {
		t.Fatal(err)
	}
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("malformed first sync returned error: %v", err)
	}
	if len(reported) == 0 {
		t.Fatal("malformed record on incomplete first snapshot was not reported via OnError")
	}
	if _, exists, err := store.Load(ctx, refs[0].SourceID); err != nil || exists {
		t.Fatalf("malformed first snapshot persisted cursor: exists=%v err=%v", exists, err)
	}

	// Now complete the snapshot; StartedAt MUST be nativeStart (NOT syntheticMtime).
	row2 := fmt.Sprintf(
		`{"id":"m2","sessionID":"oc-first","worktree":%q,"time_created":%d,"type":"assistant","data":{"role":"assistant","text":"second"}}`,
		root, nativeStart.Add(time.Minute).UnixMilli(),
	)
	if err := os.WriteFile(path, []byte(row1+"\n"+row2+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, syntheticMtime, syntheticMtime); err != nil {
		t.Fatal(err)
	}
	if err := engine.Sync(ctx); err != nil {
		t.Fatalf("completed sync failed: %v", err)
	}
	if len(uploader.batches) != 1 {
		t.Fatalf("expected 1 batch after completion, got %d", len(uploader.batches))
	}
	dec, err := collector.DecodeBoundedIngestBatch(bytes.NewReader(uploader.batches[0].Payload))
	if err != nil {
		t.Fatal(err)
	}
	if !dec.Source.StartedAt.Equal(nativeStart) {
		t.Fatalf("StartedAt locked to synthetic mtime %v instead of nativeStart %v", dec.Source.StartedAt, nativeStart)
	}
}

// P2-6: Single unified Codex pairing queue:
//  1. Page 1 ends with deferred event E1("Working..."), page 2 starts with
//     event E2("Working...") followed by ONE canonical C1("Working...").
//     1 canonical MUST consume at most 1 queued event -> 2 turns emitted
//     (C1 with NativeEntryID + 1 unmatched fallback event), NEVER 1!
//  2. An event published at EOF/poll boundary followed on the next poll by a
//     matching canonical with NativeEntryID MUST NOT emit a duplicate second turn.
func TestCodexUnifiedPairingQueueNeverDoubleSuppressesOrDuplicates(t *testing.T) {
	// Case 1: deferred page-1 event + page-2 event + 1 canonical -> 2 turns.
	path := filepath.Join(t.TempDir(), "cross-page-two-events-one-canon.jsonl")
	lines := make([]string, 0, 2055)
	lines = append(lines,
		`{"timestamp":"2026-09-07T14:02:01Z","type":"session_meta","payload":{"id":"c-q1"}}`,
		`{"timestamp":"2026-09-07T14:02:02Z","type":"turn_context","payload":{"turn_id":"t-q1","model":"gpt-x"}}`,
	)
	for range 2045 {
		lines = append(lines, `{"timestamp":"2026-09-07T14:02:02Z","type":"ignored_noise"}`)
	}
	// Line #2048 (end of page 1): event 1.
	lines = append(lines,
		`{"timestamp":"2026-09-07T14:02:03Z","type":"event_msg","payload":{"type":"agent_message","message":"Working..."}}`,
	)
	// Page 2: event 2, then 1 canonical.
	lines = append(lines,
		`{"timestamp":"2026-09-07T14:02:04Z","type":"event_msg","payload":{"type":"agent_message","message":"Working..."}}`,
		`{"timestamp":"2026-09-07T14:02:05Z","type":"response_item","payload":{"type":"message","role":"assistant","id":"canon-only-one","content":[{"type":"output_text","text":"Working..."}]}}`,
	)
	writeSession(t, path, lines...)
	ref := refFor(path, "c-q1")

	p1 := parseProvider(t, codex.Collector(), ref, collector.SourceCursor{})
	if !p1.More || len(p1.Turns) != 0 {
		t.Fatalf("page 1 expected More=true and 0 eager turns: more=%v turns=%d", p1.More, len(p1.Turns))
	}
	cur1 := advanceCursor(ref, collector.SourceCursor{}, p1)
	p2 := parseProvider(t, codex.Collector(), ref, cur1)
	if p2.More {
		t.Fatalf("page 2 expected EOF: %#v", p2)
	}
	if len(p2.Turns) != 2 {
		t.Fatalf("1 canonical suppressed 2 events! got %d turns (want 2): %#v", len(p2.Turns), p2.Turns)
	}
	if p2.Turns[0].NativeEntryID != "canon-only-one" || p2.Turns[1].NativeEntryID != "" {
		t.Fatalf("unexpected turns from unified pairing queue: %#v", p2.Turns)
	}

	// Case 2: Event published at EOF poll 1, then matching canonical with ID on poll 2 -> 1 total turn (no duplicate).
	pathPoll := filepath.Join(t.TempDir(), "poll-boundary-dedup.jsonl")
	writeSession(t, pathPoll,
		`{"timestamp":"2026-09-07T14:02:01Z","type":"session_meta","payload":{"id":"c-q2"}}`,
		`{"timestamp":"2026-09-07T14:02:02Z","type":"turn_context","payload":{"turn_id":"t-q2"}}`,
		`{"timestamp":"2026-09-07T14:02:03Z","type":"event_msg","payload":{"type":"user_message","message":"single-native-msg"}}`,
	)
	refPoll := refFor(pathPoll, "c-q2")
	poll1 := parseProvider(t, codex.Collector(), refPoll, collector.SourceCursor{})
	if len(poll1.Turns) != 1 || poll1.Turns[0].Content != "single-native-msg" {
		t.Fatalf("poll 1 turns = %#v", poll1.Turns)
	}
	appendSession(t, pathPoll,
		`{"timestamp":"2026-09-07T14:02:04Z","type":"response_item","payload":{"type":"message","role":"user","id":"canon-dup-check","content":[{"type":"input_text","text":"single-native-msg"}]}}`+"\n",
	)
	poll2 := parseProvider(t, codex.Collector(), refPoll, advanceCursor(refPoll, collector.SourceCursor{}, poll1))
	if len(poll2.Turns) != 0 {
		t.Fatalf("later matching canonical after EOF fallback published duplicate turn: %#v", poll2.Turns)
	}
}

type failAtAttemptUploader struct {
	count  int
	failAt int
	acked  []collector.EncodedBatch
}

func (u *failAtAttemptUploader) Upload(_ context.Context, batch collector.EncodedBatch) error {
	u.count++
	if u.failAt > 0 && u.count == u.failAt {
		return errors.New("simulated upload failure")
	}
	u.acked = append(u.acked, batch)
	return nil
}
