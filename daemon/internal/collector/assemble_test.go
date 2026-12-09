package collector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func managedRef(sourceID, sessionID string) SourceRef {
	return SourceRef{
		Kind: "test", SourceID: sourceID, NativeSessionID: sessionID,
		Binding: Binding{Origin: OriginSymmetryRun, RepositorySlug: "symmetry", RunID: "run-1"},
	}
}

func adHocRef(sourceID, sessionID, root string) SourceRef {
	return SourceRef{
		Kind: "test", SourceID: sourceID, NativeSessionID: sessionID,
		CWD: root, WorktreeToplevel: root,
		Binding: Binding{Origin: OriginLocalAdhoc, RepositorySlug: "symmetry"},
	}
}

func buildTestTurns(t *testing.T, ref SourceRef, drafts ...TurnDraft) []CollectedTurn {
	t.Helper()
	turns, _, err := BuildTurns(ref, SourceCursor{SourceID: ref.SourceID}, ParseDelta{
		IncarnationSeq: 1, Turns: drafts, NextOffset: 10, FileID: "file-1",
	}, ScrubberFunc{})
	if err != nil {
		t.Fatal(err)
	}
	return turns
}

func TestBuildTurnsRequiresScrubber(t *testing.T) {
	ref := managedRef("src", "session")
	_, _, err := BuildTurns(ref, SourceCursor{SourceID: "src"}, ParseDelta{
		IncarnationSeq: 1,
		Turns:          []TurnDraft{{Role: RoleUser, Content: "prompt"}},
	}, nil)
	if !errors.Is(err, ErrScrubberRequired) {
		t.Fatalf("expected a fail-closed scrubber error, got %v", err)
	}
}

func TestNewEngineRequiresAuthorityAndScrubber(t *testing.T) {
	base := EngineOptions{
		Providers: []Provider{&stubProvider{}},
		Uploader:  &flakyUploader{},
		Cursors:   NewMemoryCursorStore(),
	}
	if _, err := NewEngine(base); !errors.Is(err, ErrEngineConfig) {
		t.Fatalf("missing authority and scrubber must fail closed: %v", err)
	}
	base.Scrubber = ScrubberFunc{}
	if _, err := NewEngine(base); !errors.Is(err, ErrEngineConfig) {
		t.Fatalf("missing authority must fail closed: %v", err)
	}
	base.Authority = AuthorityFunc(func(context.Context, SourceRef) (Authorization, bool, error) {
		return Authorization{}, false, nil
	})
	if _, err := NewEngine(base); err != nil {
		t.Fatalf("configured engine rejected: %v", err)
	}
}

func TestBuildTurnsScrubsToolNameAndPathMetadata(t *testing.T) {
	ref := managedRef("src", "session")
	scrubber := ScrubberFunc{Text: func(text string) string {
		return strings.ReplaceAll(text, "hunter2", "[REDACTED]")
	}}
	turns, _, err := BuildTurns(ref, SourceCursor{SourceID: "src"}, ParseDelta{
		IncarnationSeq: 1,
		Turns: []TurnDraft{{
			Role:         RoleToolCall,
			ToolName:     "read hunter2",
			Content:      "hunter2",
			FilesTouched: []string{"/repo/hunter2/notes.txt"},
		}},
	}, scrubber)
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 1 {
		t.Fatalf("turns = %d", len(turns))
	}
	if strings.Contains(turns[0].ToolName, "hunter2") || strings.Contains(turns[0].ContentText, "hunter2") {
		t.Fatalf("tool metadata was not scrubbed: %#v", turns[0])
	}
	if len(turns[0].FilesTouched) != 1 || strings.Contains(turns[0].FilesTouched[0], "hunter2") {
		t.Fatalf("path metadata was not scrubbed: %#v", turns[0].FilesTouched)
	}
	if strings.Contains(turns[0].FilesTouchedText, "hunter2") {
		t.Fatalf("search text was not scrubbed: %q", turns[0].FilesTouchedText)
	}
}

func TestBuildTurnsDerivesToolTextFromScrubbedStructuredValue(t *testing.T) {
	ref := managedRef("src", "session")
	scrubber := ScrubberFunc{Payload: func(payload json.RawMessage) json.RawMessage {
		var object map[string]any
		if json.Unmarshal(payload, &object) != nil {
			return payload
		}
		delete(object, "password")
		encoded, err := json.Marshal(object)
		if err != nil {
			return payload
		}
		return encoded
	}}
	turns, _, err := BuildTurns(ref, SourceCursor{SourceID: "src"}, ParseDelta{
		IncarnationSeq: 1,
		Turns: []TurnDraft{{
			Role:              RoleToolCall,
			ToolName:          "read",
			ToolClass:         ToolClassFile,
			StructuredPayload: json.RawMessage(`{"password":"custom-secret","path":"/repo/a.go"}`),
		}},
	}, scrubber)
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 1 {
		t.Fatalf("turns = %d", len(turns))
	}
	if strings.Contains(turns[0].ContentText, "custom-secret") ||
		strings.Contains(string(turns[0].StructuredPayload), "custom-secret") {
		t.Fatalf("scrubbed secret survived a second projection: %#v", turns[0])
	}
	if turns[0].ContentText != string(turns[0].StructuredPayload) {
		t.Fatalf("tool text is not the scrubbed structured value: %q vs %q",
			turns[0].ContentText, turns[0].StructuredPayload)
	}
}

func TestBuildTurnsAdHocFailsClosedWithoutVerifiedTarget(t *testing.T) {
	root := t.TempDir()
	inside := filepath.Join(root, "internal", "a.go")
	if err := os.MkdirAll(filepath.Dir(inside), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inside, []byte("package internal"), 0o600); err != nil {
		t.Fatal(err)
	}
	ref := adHocRef("src", "session", root)
	cases := []struct {
		name  string
		draft TurnDraft
	}{
		{name: "no targets", draft: TurnDraft{Role: RoleToolResult, ToolName: "read", ToolClass: ToolClassFile, Content: "body"}},
		{name: "blank target", draft: TurnDraft{
			Role: RoleToolResult, ToolName: "read", ToolClass: ToolClassFile, Content: "body",
			ToolTargets: []ToolTarget{{Path: " "}},
		}},
		{name: "shell class", draft: TurnDraft{
			Role: RoleToolResult, ToolName: "exec_command", ToolClass: ToolClassShell, Content: "body",
			ToolTargets: []ToolTarget{{Path: inside}},
		}},
		{name: "mcp class", draft: TurnDraft{
			Role: RoleToolResult, ToolName: "provider_tool", ToolClass: ToolClassMCP, Content: "body",
			ToolTargets: []ToolTarget{{Path: inside}},
		}},
		{name: "unknown class", draft: TurnDraft{
			Role: RoleToolResult, ToolName: "mystery", ToolClass: ToolClassOther, Content: "body",
			ToolTargets: []ToolTarget{{Path: inside}},
		}},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			turns := buildTestTurns(t, ref, testCase.draft)
			if len(turns) != 1 || turns[0].ContentText != OmittedAdHocScope {
				t.Fatalf("unverified body was kept: %#v", turns)
			}
		})
	}
}

func TestBuildTurnsAdHocVerifiedStructuredToolRetained(t *testing.T) {
	root := t.TempDir()
	inside := filepath.Join(root, "internal", "a.go")
	if err := os.MkdirAll(filepath.Dir(inside), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(inside, []byte("package internal"), 0o600); err != nil {
		t.Fatal(err)
	}
	ref := adHocRef("src", "session", root)
	turns := buildTestTurns(t, ref, TurnDraft{
		Role: RoleToolResult, ToolName: "read", ToolClass: ToolClassFile,
		Content: "package internal", FilesTouched: []string{inside}, ToolTargets: []ToolTarget{{Path: inside}},
	})
	if turns[0].ContentText != "package internal" {
		t.Fatalf("verified in-repo body changed: %q", turns[0].ContentText)
	}
	if len(turns[0].FilesTouched) != 1 || turns[0].FilesTouched[0] != "internal/a.go" {
		t.Fatalf("verified repo-relative path not stored: %#v", turns[0].FilesTouched)
	}
}

func TestBuildTurnsAdHocRejectsSymlinkToEnvLocal(t *testing.T) {
	root := t.TempDir()
	secret := filepath.Join(root, ".env.local")
	if err := os.WriteFile(secret, []byte("TEAM_TOKEN=abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "settings.txt")
	if err := os.Symlink(secret, alias); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	ref := adHocRef("src", "session", root)
	turns := buildTestTurns(t, ref, TurnDraft{
		Role: RoleToolResult, ToolName: "read", ToolClass: ToolClassFile,
		Content: "TEAM_TOKEN=abc", ToolTargets: []ToolTarget{{Path: "settings.txt"}},
	})
	if turns[0].ContentText != OmittedAdHocScope {
		t.Fatalf("symlinked .env.local body was archived: %q", turns[0].ContentText)
	}
}

func TestBuildTurnsAdHocResolvesDotDotAfterSymlink(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	proj := filepath.Join(root, "proj")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(proj, "up")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	ref := adHocRef("src", "session", root)
	turns := buildTestTurns(t, ref, TurnDraft{
		Role: RoleToolResult, ToolName: "read", ToolClass: ToolClassFile,
		Content: "outside", ToolTargets: []ToolTarget{{Path: "proj/up/../proj/secret.txt"}},
	})
	if turns[0].ContentText != OmittedAdHocScope {
		t.Fatalf("dot-dot before symlink escaped the worktree: %q", turns[0].ContentText)
	}
}

func TestAmbiguousPathRejectsWindowsDriveRelative(t *testing.T) {
	cases := []struct {
		goos string
		path string
		want bool
	}{
		{goos: "windows", path: `C:foo\bar`, want: true},
		{goos: "windows", path: `\foo\bar`, want: true},
		{goos: "windows", path: `\\server\share`, want: true},
		{goos: "windows", path: `C:\repo\a.go`, want: false},
		{goos: "windows", path: `repo\a.go`, want: false},
		{goos: "linux", path: "C:foo", want: false},
		{goos: "linux", path: "/repo/a.go", want: false},
		{goos: "linux", path: "", want: true},
	}
	for _, testCase := range cases {
		if got := ambiguousPath(testCase.goos, testCase.path); got != testCase.want {
			t.Fatalf("ambiguousPath(%q, %q) = %v, want %v", testCase.goos, testCase.path, got, testCase.want)
		}
	}
}

func TestBuildTurnsCapsSerializedMetadata(t *testing.T) {
	ref := managedRef("src", "session")
	files := make([]string, 0, 200)
	for index := range 200 {
		files = append(files, "control/lib/"+strings.Repeat("segment", 100)+"/file"+strconv.Itoa(index)+".ex")
	}
	payload, err := json.Marshal(map[string]string{"value": strings.Repeat("x", 64<<10)})
	if err != nil {
		t.Fatal(err)
	}
	turns, _, err := BuildTurns(ref, SourceCursor{SourceID: "src"}, ParseDelta{
		IncarnationSeq: 1,
		Turns: []TurnDraft{{
			Role:              RoleToolCall,
			ToolName:          strings.Repeat("t", 4096),
			Content:           strings.Repeat("c", 64<<10),
			StructuredPayload: payload,
			FilesTouched:      files,
		}},
	}, ScrubberFunc{})
	if err != nil {
		t.Fatal(err)
	}
	turn := turns[0]
	if len(turn.FilesTouched) > MaxFilesTouched {
		t.Fatalf("files = %d", len(turn.FilesTouched))
	}
	if metadataBytes(turn.FilesTouched) > MaxFileMetadataBytes {
		t.Fatalf("file metadata = %d", metadataBytes(turn.FilesTouched))
	}
	if len(turn.ToolName) > MaxToolNameBytes || len(turn.ContentText) > MaxContentTextBytes {
		t.Fatalf("field cap violated: %#v", turn)
	}
	batches, err := EncodeIngestBatch(BatchSource{
		HarnessKind: "test", NativeSessionID: "session", Origin: OriginSymmetryRun,
	}, 1, turns)
	if err != nil {
		t.Fatalf("a capped singleton must stay encodable: %v", err)
	}
	if len(batches) != 1 {
		t.Fatalf("batches = %d", len(batches))
	}
	decoded, err := DecodeBoundedIngestBatch(bytes.NewReader(batches[0].Payload))
	if err != nil {
		t.Fatalf("decoder rejected a capped singleton: %v", err)
	}
	if len(decoded.Turns) != 1 {
		t.Fatalf("decoded turns = %d", len(decoded.Turns))
	}
}

func TestBuildTurnsExcerptBudget(t *testing.T) {
	ref := managedRef("src", "session")
	original := strings.Repeat("a", 40<<10)
	turns := buildTestTurns(t, ref, TurnDraft{
		Role: RoleToolResult, ToolName: "bash", Content: original,
	})
	turn := turns[0]
	if len(turn.ContentText) > ToolOutputExcerptBytes {
		t.Fatalf("excerpt exceeds the total budget: %d", len(turn.ContentText))
	}
	if !strings.Contains(turn.ContentText, "[TRUNCATED]") {
		t.Fatal("missing truncation marker")
	}
	retained := len(turn.ContentText) - len(contentTruncationMarker)
	if turn.OmittedBytes != len(original)-retained {
		t.Fatalf("omitted bytes = %d, want %d", turn.OmittedBytes, len(original)-retained)
	}
}

func TestBuildTurnsCountsOmittedBytesAfterRuneRollback(t *testing.T) {
	ref := managedRef("src", "session")
	original := strings.Repeat("a", MaxContentTextBytes-1) + strings.Repeat("é", 100)
	turns := buildTestTurns(t, ref, TurnDraft{Role: RoleUser, Content: original})
	turn := turns[0]
	if !utf8.ValidString(turn.ContentText) {
		t.Fatal("truncation split a rune")
	}
	if turn.OmittedBytes != len(original)-len(turn.ContentText) {
		t.Fatalf("omitted bytes = %d, want %d", turn.OmittedBytes, len(original)-len(turn.ContentText))
	}
	if turn.OmittedBytes == 0 {
		t.Fatal("multibyte rollback dropped bytes without reporting them")
	}
}

func TestBuildTurnsStructuredPayloadCapMatchesWireEncoding(t *testing.T) {
	ref := managedRef("src", "session")
	payload := json.RawMessage(`{"value":"` + strings.Repeat("<", 3000) + `"}`)
	turns := buildTestTurns(t, ref, TurnDraft{
		Role: RoleToolCall, ToolName: "read", ToolClass: ToolClassFile,
		Content: "read", StructuredPayload: payload,
	})
	if wire := encodedPayloadBytes(turns[0].StructuredPayload); wire > MaxStructuredPayloadBytes {
		t.Fatalf("payload wire bytes = %d", wire)
	}
	batches, err := EncodeIngestBatch(BatchSource{
		HarnessKind: "test", NativeSessionID: "session", Origin: OriginSymmetryRun,
	}, 1, turns)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeBoundedIngestBatch(bytes.NewReader(batches[0].Payload)); err != nil {
		t.Fatalf("decoder rejected its own sender: %v", err)
	}
}

func TestBuildTurnsStructuredPayloadCapIsExactOnWire(t *testing.T) {
	ref := managedRef("src", "session")
	payload := json.RawMessage(`{"value":"` + strings.Repeat("<", 3000) + `"}`)
	if len(payload) >= MaxStructuredPayloadBytes {
		t.Fatalf("fixture must fit the raw cap: %d", len(payload))
	}
	turns := buildTestTurns(t, ref, TurnDraft{
		Role: RoleToolCall, ToolName: "read", ToolClass: ToolClassFile,
		StructuredPayload: payload,
	})
	turn := turns[0]
	if wire := encodedPayloadBytes(turn.StructuredPayload); wire < 0 || wire > MaxStructuredPayloadBytes {
		t.Fatalf("wire payload = %d", wire)
	}
	if !json.Valid(turn.StructuredPayload) {
		t.Fatalf("payload is not JSON: %s", turn.StructuredPayload)
	}
	if !strings.Contains(string(turn.StructuredPayload), "<<<") {
		t.Fatalf("payload was HTML-escaped on the wire: %s", turn.StructuredPayload[:32])
	}
	batches, err := EncodeIngestBatch(testBatchSource(), 1, turns)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeBoundedIngestBatch(bytes.NewReader(batches[0].Payload)); err != nil {
		t.Fatalf("decoder rejected its own sender: %v", err)
	}
}

func TestBuildTurnsOmittedPayloadDropsFreeFormStatus(t *testing.T) {
	root := t.TempDir()
	ref := adHocRef("src", "session", root)
	turns := buildTestTurns(t, ref, TurnDraft{
		Role: RoleToolResult, ToolName: "bash", ToolClass: ToolClassShell, Content: "root:x:0:0",
		StructuredPayload: json.RawMessage(`{"exit_code":1,"stdout":"leak","status":"completed"}`),
		ToolTargets:       []ToolTarget{{Path: filepath.Join(root, "a.go")}},
	})
	var payload map[string]any
	if err := json.Unmarshal(turns[0].StructuredPayload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload["stdout"] != nil || payload["status"] != nil {
		t.Fatalf("omitted payload leaked free-form text: %#v", payload)
	}
	if payload["exit_code"].(float64) != 1 {
		t.Fatalf("typed exit code lost: %#v", payload)
	}
}

func TestBuildTurnsSeedDigestsBindToIncarnation(t *testing.T) {
	ref := managedRef("src", "session")
	expectedContentSHA := hashHex([]byte("seeded"))
	expectedEntryDigest := SeedEntryDigest(RoleUser, "imported-only", expectedContentSHA)
	ref.Seed = &SeedLineage{
		SwitchID: "sw1", ReceiptSHA256: strings.Repeat("a", 64), TargetSessionID: "session",
		SourceSessionID: "old", SourceIncarnationSeq: 1, EntryDigests: []string{expectedEntryDigest},
	}
	cursor := SourceCursor{SourceID: "src"}
	turns, _, err := BuildTurns(ref, cursor, ParseDelta{
		IncarnationSeq: 1,
		Turns: []TurnDraft{
			{NativeEntryID: "imported-only", Role: RoleUser, Content: "seeded"},
			{NativeEntryID: "own", Role: RoleAssistant, Content: "new"},
		},
	}, ScrubberFunc{})
	if err != nil {
		t.Fatal(err)
	}
	if !turns[0].IsImportedSeed || turns[1].IsImportedSeed {
		t.Fatalf("digest ancestry = %v, %v", turns[0].IsImportedSeed, turns[1].IsImportedSeed)
	}
	rewritten, _, err := BuildTurns(ref, SourceCursor{SourceID: "src", IncarnationState: IncarnationState{IncarnationSeq: 1}}, ParseDelta{
		IncarnationSeq: 2, Rewritten: true,
		Turns: []TurnDraft{{NativeEntryID: "imported-only", Role: RoleUser, Content: "seeded"}},
	}, ScrubberFunc{})
	if err != nil {
		t.Fatal(err)
	}
	if rewritten[0].IsImportedSeed {
		t.Fatal("seed ancestry must not survive into a new incarnation")
	}
}

func TestBuildTurnsRewriteStartsNewSequence(t *testing.T) {
	ref := managedRef("src", "session")
	cursor := SourceCursor{SourceID: "src", IncarnationState: IncarnationState{IncarnationSeq: 1, LastTurnSeq: 7}}
	turns, state, err := BuildTurns(ref, cursor, ParseDelta{
		IncarnationSeq: 2,
		Rewritten:      true,
		Turns:          []TurnDraft{{Role: RoleUser, Content: "rewritten"}},
	}, ScrubberFunc{})
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 1 || turns[0].IncarnationSeq != 2 || turns[0].TurnSeq != 1 || state.LastTurnSeq != 1 {
		t.Fatalf("rewrite sequence not restarted: %#v %#v", turns, state)
	}
}

func TestBuildTurnsSymmetryRunKeepsOpaqueOutput(t *testing.T) {
	turns := buildTestTurns(t, managedRef("src", "session"), TurnDraft{
		Role: RoleToolResult, ToolName: "bash", ToolClass: ToolClassShell, Content: "build output",
	})
	if turns[0].ContentText != "build output" {
		t.Fatalf("symmetry run body lost: %q", turns[0].ContentText)
	}
}

func TestBuildTurnsUsesStableFallbackTimestamp(t *testing.T) {
	ref := managedRef("src", "session")
	ref.ModifiedAt = time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	first := buildTestTurns(t, ref, TurnDraft{Role: RoleUser, Content: "prompt"})
	second := buildTestTurns(t, ref, TurnDraft{Role: RoleUser, Content: "prompt"})
	if !first[0].OccurredAt.Equal(second[0].OccurredAt) || !first[0].OccurredAt.Equal(ref.ModifiedAt) {
		t.Fatalf("fallback timestamp is not replay-stable: %v vs %v", first[0].OccurredAt, second[0].OccurredAt)
	}
}

func TestBuildTurnsTruncationMetadataContract(t *testing.T) {
	ref := managedRef("src", "session")
	originalA := strings.Repeat("a", 20<<10) + "MIDDLE_ALPHA" + strings.Repeat("b", 20<<10)
	originalB := strings.Repeat("a", 20<<10) + "MIDDLE_BRAVO" + strings.Repeat("b", 20<<10)
	turnsA, _, err := BuildTurns(ref, SourceCursor{SourceID: "src"}, ParseDelta{
		IncarnationSeq: 1,
		Turns: []TurnDraft{{
			Role: RoleToolResult, ToolName: "Read", ToolClass: ToolClassFile, Content: originalA,
		}},
	}, ScrubberFunc{})
	if err != nil {
		t.Fatal(err)
	}
	turnsB, _, err := BuildTurns(ref, SourceCursor{SourceID: "src"}, ParseDelta{
		IncarnationSeq: 1,
		Turns: []TurnDraft{{
			Role: RoleToolResult, ToolName: "Read", ToolClass: ToolClassFile, Content: originalB,
		}},
	}, ScrubberFunc{})
	if err != nil {
		t.Fatal(err)
	}
	var metaA, metaB map[string]any
	if err := json.Unmarshal(turnsA[0].StructuredPayload, &metaA); err != nil {
		t.Fatalf("truncation metadata: %v", err)
	}
	if err := json.Unmarshal(turnsB[0].StructuredPayload, &metaB); err != nil {
		t.Fatalf("truncation metadata: %v", err)
	}
	if metaA["truncated"] != true || metaA["omitted_bytes"].(float64) <= 0 {
		t.Fatalf("metadata = %#v", metaA)
	}
	if turnsA[0].ContentText != turnsB[0].ContentText {
		t.Fatal("fixture retained excerpts should match")
	}
	if turnsA[0].ContentSHA256 != hashHex([]byte(turnsA[0].ContentText)) {
		t.Fatalf("content_sha256 must hash retained excerpt")
	}
	if metaA["scrubbed_sha256"] != hashHex([]byte(originalA)) {
		t.Fatalf("scrubbed_sha256 must hash original full scrubbed body: got %v, want %s", metaA["scrubbed_sha256"], hashHex([]byte(originalA)))
	}
	if metaA["scrubbed_sha256"] == metaB["scrubbed_sha256"] {
		t.Fatalf("distinct omitted middles produced identical scrubbed_sha256: %v", metaA["scrubbed_sha256"])
	}
}
