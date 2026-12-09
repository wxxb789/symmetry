package collector

import (
	"encoding/json"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func buildTestTurns(t *testing.T, ref SourceRef, drafts ...TurnDraft) []CollectedTurn {
	t.Helper()
	cursor := SourceCursor{SourceID: ref.SourceID}
	delta := ParseDelta{IncarnationSeq: 1, Turns: drafts, NextOffset: 10}
	turns, state := BuildTurns(ref, cursor, delta, PassThroughScrubber(), func() time.Time {
		return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	})
	if state.LastTurnSeq != len(turns) {
		t.Fatalf("last turn seq = %d, turns = %d", state.LastTurnSeq, len(turns))
	}
	return turns
}

func TestBuildTurnsTruncatesToolOutputHeadTail(t *testing.T) {
	ref := SourceRef{SourceID: "src", NativeSessionID: "session", Origin: OriginSymmetryRun}
	turns := buildTestTurns(t, ref, TurnDraft{
		Role:     RoleToolResult,
		ToolName: "bash",
		Content:  strings.Repeat("a", 40<<10),
	})
	if len(turns) != 1 {
		t.Fatalf("turns = %d", len(turns))
	}
	turn := turns[0]
	if len(turn.ContentText) > MaxContentTextBytes || !turn.ContentTruncated || turn.OmittedBytes == 0 {
		t.Fatalf("unexpected truncation result: len=%d truncated=%v omitted=%d",
			len(turn.ContentText), turn.ContentTruncated, turn.OmittedBytes)
	}
	if !strings.Contains(turn.ContentText, "[TRUNCATED]") {
		t.Fatalf("missing truncation marker")
	}
	if !strings.HasPrefix(turn.ContentText, strings.Repeat("a", 1024)) {
		t.Fatalf("missing head excerpt")
	}
	var meta map[string]any
	if err := json.Unmarshal(turn.StructuredPayload, &meta); err != nil {
		t.Fatalf("truncation metadata: %v", err)
	}
	if meta["truncated"] != true || meta["omitted_bytes"].(float64) <= 0 || meta["scrubbed_sha256"] == "" {
		t.Fatalf("metadata = %#v", meta)
	}
}

func TestBuildTurnsTruncatesUTF8Safely(t *testing.T) {
	ref := SourceRef{SourceID: "src", NativeSessionID: "session", Origin: OriginSymmetryRun}
	turns := buildTestTurns(t, ref, TurnDraft{
		Role:    RoleUser,
		Content: strings.Repeat("é", 20_000),
	})
	if len(turns) != 1 {
		t.Fatalf("turns = %d", len(turns))
	}
	if len(turns[0].ContentText) > MaxContentTextBytes || !utf8.ValidString(turns[0].ContentText) {
		t.Fatalf("invalid truncation: len=%d", len(turns[0].ContentText))
	}
}

func TestBuildTurnsOmitsOversizedStructuredPayload(t *testing.T) {
	ref := SourceRef{SourceID: "src", NativeSessionID: "session", Origin: OriginSymmetryRun}
	payload, err := json.Marshal(map[string]string{"value": strings.Repeat("x", 17<<10)})
	if err != nil {
		t.Fatal(err)
	}
	turns := buildTestTurns(t, ref, TurnDraft{
		Role:              RoleToolCall,
		ToolName:          "read",
		Content:           "read",
		StructuredPayload: payload,
	})
	if string(turns[0].StructuredPayload) != OmittedStructuredPayloadRaw {
		t.Fatalf("payload not omitted: %s", turns[0].StructuredPayload)
	}
}

func TestBuildTurnsCapsFiles(t *testing.T) {
	ref := SourceRef{SourceID: "src", NativeSessionID: "session", Origin: OriginSymmetryRun}
	files := make([]string, 0, 200)
	for i := range 200 {
		files = append(files, "control/lib/"+strings.Repeat("segment", 8)+"/file"+strconv.Itoa(i)+".ex")
	}
	turns := buildTestTurns(t, ref, TurnDraft{
		Role:         RoleAssistant,
		Content:      "touched",
		FilesTouched: files,
	})
	if len(turns[0].FilesTouched) != MaxFilesTouched {
		t.Fatalf("files = %d", len(turns[0].FilesTouched))
	}
	if len(turns[0].FilesTouchedText) > MaxFilesTouchedTextBytes {
		t.Fatalf("files text bytes = %d", len(turns[0].FilesTouchedText))
	}
}

func TestBuildTurnsAdHocOpaqueToolOmission(t *testing.T) {
	root := t.TempDir()
	inside := filepath.Join(root, "internal", "a.go")
	ref := SourceRef{
		SourceID:         "src",
		NativeSessionID:  "session",
		Origin:           OriginLocalAdhoc,
		CWD:              root,
		WorktreeToplevel: root,
	}
	turns := buildTestTurns(t, ref, TurnDraft{
		Role:              RoleToolResult,
		ToolName:          "bash",
		Content:           "root:x:0:0",
		StructuredPayload: json.RawMessage(`{"exit_code":1,"stdout":"leak","status":"completed"}`),
		FilesTouched:      []string{inside},
		ToolTargets:       []string{inside},
	})
	turn := turns[0]
	if turn.ContentText != OmittedAdHocScope {
		t.Fatalf("body not omitted: %q", turn.ContentText)
	}
	var payload map[string]any
	if err := json.Unmarshal(turn.StructuredPayload, &payload); err != nil {
		t.Fatal(err)
	}
	if payload["stdout"] != nil {
		t.Fatalf("omitted payload leaked stdout: %#v", payload)
	}
	if payload["exit_code"].(float64) != 1 {
		t.Fatalf("exit code lost: %#v", payload)
	}
	if len(turn.FilesTouched) != 1 || turn.FilesTouched[0] != filepath.ToSlash(inside) &&
		turn.FilesTouched[0] != strings.ReplaceAll(inside, "\\", "/") {
		t.Fatalf("verified in-repo files lost: %#v", turn.FilesTouched)
	}
}

func TestBuildTurnsAdHocVerifiedStructuredToolRetained(t *testing.T) {
	root := t.TempDir()
	ref := SourceRef{
		SourceID: "src", NativeSessionID: "session", Origin: OriginLocalAdhoc,
		CWD: root, WorktreeToplevel: root,
	}
	inside := filepath.Join(root, "internal", "a.go")
	turns := buildTestTurns(t, ref, TurnDraft{
		Role:         RoleToolResult,
		ToolName:     "read",
		Content:      "package internal",
		FilesTouched: []string{inside},
		ToolTargets:  []string{inside},
	})
	if turns[0].ContentText != "package internal" {
		t.Fatalf("verified in-repo body changed: %q", turns[0].ContentText)
	}
}

func TestBuildTurnsAdHocUnverifiedTargetOmitted(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "elsewhere.txt")
	ref := SourceRef{
		SourceID: "src", NativeSessionID: "session", Origin: OriginLocalAdhoc,
		CWD: root, WorktreeToplevel: root,
	}
	turns := buildTestTurns(t, ref, TurnDraft{
		Role:        RoleToolResult,
		ToolName:    "read",
		Content:     "outside content",
		ToolTargets: []string{outside},
	})
	if turns[0].ContentText != OmittedAdHocScope {
		t.Fatalf("outside target kept: %q", turns[0].ContentText)
	}
}

func TestBuildTurnsAdHocSensitiveTargetOmitted(t *testing.T) {
	root := t.TempDir()
	secret := filepath.Join(root, ".ssh", "id_rsa")
	ref := SourceRef{
		SourceID: "src", NativeSessionID: "session", Origin: OriginLocalAdhoc,
		CWD: root, WorktreeToplevel: root,
	}
	turns := buildTestTurns(t, ref, TurnDraft{
		Role:        RoleToolResult,
		ToolName:    "read",
		Content:     "PRIVATE KEY",
		ToolTargets: []string{secret},
	})
	if turns[0].ContentText != OmittedAdHocScope {
		t.Fatalf("sensitive target kept: %q", turns[0].ContentText)
	}
}

func TestBuildTurnsAdHocMCPToolOmitted(t *testing.T) {
	root := t.TempDir()
	inside := filepath.Join(root, "a.go")
	ref := SourceRef{
		SourceID: "src", NativeSessionID: "session", Origin: OriginLocalAdhoc,
		CWD: root, WorktreeToplevel: root,
	}
	turns := buildTestTurns(t, ref, TurnDraft{
		Role:         RoleToolResult,
		ToolName:     "mcp__github__get_file",
		Content:      "private repo content",
		ToolTargets:  []string{inside},
		FilesTouched: []string{inside},
	})
	if turns[0].ContentText != OmittedAdHocScope {
		t.Fatalf("MCP body kept: %q", turns[0].ContentText)
	}
	if len(turns[0].FilesTouched) != 1 {
		t.Fatalf("verified files must survive MCP omission: %#v", turns[0].FilesTouched)
	}
}

func TestBuildTurnsSymmetryRunKeepsOpaqueOutput(t *testing.T) {
	ref := SourceRef{SourceID: "src", NativeSessionID: "session", Origin: OriginSymmetryRun}
	turns := buildTestTurns(t, ref, TurnDraft{
		Role:     RoleToolResult,
		ToolName: "bash",
		Content:  "build output",
	})
	if turns[0].ContentText != "build output" {
		t.Fatalf("symmetry run body lost: %q", turns[0].ContentText)
	}
}

func TestBuildTurnsUnknownAdHocToolResultOmitted(t *testing.T) {
	root := t.TempDir()
	ref := SourceRef{
		SourceID: "src", NativeSessionID: "session", Origin: OriginLocalAdhoc,
		CWD: root, WorktreeToplevel: root,
	}
	turns := buildTestTurns(t, ref, TurnDraft{Role: RoleToolResult, Content: "unknown"})
	if turns[0].ContentText != OmittedAdHocScope {
		t.Fatalf("unknown tool result kept: %q", turns[0].ContentText)
	}
}

func TestBuildTurnsScrubsBeforeCaps(t *testing.T) {
	ref := SourceRef{SourceID: "src", NativeSessionID: "session", Origin: OriginSymmetryRun}
	scrubber := ScrubberFunc{
		Text: func(text string) string {
			return strings.ReplaceAll(text, "canary", "[REDACTED]")
		},
		Payload: func(payload json.RawMessage) json.RawMessage {
			return json.RawMessage(strings.ReplaceAll(string(payload), "canary", "[REDACTED]"))
		},
	}
	turns, _ := BuildTurns(ref, SourceCursor{SourceID: "src"}, ParseDelta{
		IncarnationSeq: 1,
		Turns: []TurnDraft{{
			Role:              RoleToolCall,
			ToolName:          "read",
			Content:           "canary value",
			StructuredPayload: json.RawMessage(`{"key":"canary"}`),
		}},
	}, scrubber, func() time.Time { return time.Unix(0, 0) })
	if strings.Contains(turns[0].ContentText, "canary") ||
		strings.Contains(string(turns[0].StructuredPayload), "canary") {
		t.Fatalf("scrubber did not run before assembly: %#v", turns[0])
	}
}

func TestBuildTurnsMarksImportedSeedRange(t *testing.T) {
	ref := SourceRef{
		SourceID: "src", NativeSessionID: "session", Origin: OriginSymmetryRun,
		Seed: &SeedLineage{SourceSessionID: "other", UpToTurnSeq: 1},
	}
	turns := buildTestTurns(t, ref,
		TurnDraft{Role: RoleUser, Content: "imported"},
		TurnDraft{Role: RoleAssistant, Content: "own"},
	)
	if !turns[0].IsImportedSeed || turns[1].IsImportedSeed {
		t.Fatalf("seed flags = %v, %v", turns[0].IsImportedSeed, turns[1].IsImportedSeed)
	}
}

func TestBuildTurnsRewriteStartsNewSequence(t *testing.T) {
	ref := SourceRef{SourceID: "src", NativeSessionID: "session", Origin: OriginSymmetryRun}
	cursor := SourceCursor{SourceID: "src", IncarnationState: IncarnationState{IncarnationSeq: 1, LastTurnSeq: 7}}
	turns, state := BuildTurns(ref, cursor, ParseDelta{
		IncarnationSeq: 2,
		Rewritten:      true,
		Turns:          []TurnDraft{{Role: RoleUser, Content: "rewritten"}},
	}, PassThroughScrubber(), func() time.Time { return time.Unix(0, 0) })
	if len(turns) != 1 || turns[0].IncarnationSeq != 2 || turns[0].TurnSeq != 1 || state.LastTurnSeq != 1 {
		t.Fatalf("rewrite sequence not restarted: %#v %#v", turns, state)
	}
}
