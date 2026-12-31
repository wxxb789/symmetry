package collector

import (
	"encoding/json"
	"math/rand/v2"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestOversizedContentKeepsAHeadTailExcerptWithExactAccounting(t *testing.T) {
	t.Parallel()
	random := rand.New(rand.NewPCG(3, 9))
	runes := []rune("a é 漢 😀\n")
	for range 30 {
		var b strings.Builder
		b.WriteString("HEAD")
		for target := MaxContentTextBytes + random.IntN(4096); b.Len() < target; {
			b.WriteRune(runes[random.IntN(len(runes))])
		}
		b.WriteString("TAIL")
		full := b.String()
		for _, role := range []Role{RoleToolResult, RoleToolCall, RoleAssistant} {
			turns, _, _ := build(t, SourceRef{}, SourceCursor{},
				ParseDelta{Turns: []TurnDraft{{Role: role, Content: full}}}, identityScrubber{})
			turn := turns[0]
			budget, kept := MaxContentTextBytes, len(turn.ContentText)
			if role != RoleAssistant {
				budget, kept = ToolOutputExcerptBytes, kept-len(contentTruncationMarker)
				if !strings.HasPrefix(turn.ContentText, "HEAD") || !strings.HasSuffix(turn.ContentText, "TAIL") {
					t.Fatalf("%s: excerpt lost its head or tail", role)
				}
			}
			var meta truncationMetadata
			if err := json.Unmarshal(turn.StructuredPayload, &meta); err != nil {
				t.Fatal(err)
			}
			if !turn.ContentTruncated || len(turn.ContentText) > budget || !utf8.ValidString(turn.ContentText) ||
				turn.OmittedBytes != len(full)-kept || meta.OmittedBytes != turn.OmittedBytes ||
				turn.ContentSHA256 != hashHex([]byte(turn.ContentText)) || meta.ScrubbedSHA256 != hashHex([]byte(full)) {
				t.Fatalf("%s: len=%d omitted=%d of %d", role, len(turn.ContentText), turn.OmittedBytes, len(full))
			}
		}
	}
}

func TestFileMetadataIsCappedSoOneTurnStaysEncodable(t *testing.T) {
	t.Parallel()
	for name, path := range map[string]func(int) string{
		"many":  func(i int) string { return "dir\\f" + itoa(i) },
		"large": func(i int) string { return itoa(i) + strings.Repeat("p", MaxPathBytes*2) },
	} {
		files := make([]string, MaxFilesTouched*2)
		for i := range files {
			files[i] = path(i)
		}
		full := strings.Repeat("m", MaxContentTextBytes*2)
		turns, _, _ := build(t, SourceRef{}, SourceCursor{}, ParseDelta{Turns: []TurnDraft{{
			Role: RoleToolResult, Content: full, Model: full, ToolName: full, NativeEntryID: full, ParentEntryID: full,
			FilesTouched: files, StructuredPayload: []byte(`{"v":"` + full + `"}`),
		}}}, identityScrubber{})
		turn := turns[0]
		if len(turn.FilesTouched) == 0 || len(turn.FilesTouched) > MaxFilesTouched ||
			metadataBytes(turn.FilesTouched) > MaxFileMetadataBytes || len(turn.FilesTouchedText) > MaxFilesTouchedTextBytes ||
			strings.Contains(turn.FilesTouched[0], `\`) {
			t.Errorf("%s: %d files, %d bytes", name, len(turn.FilesTouched), metadataBytes(turn.FilesTouched))
		}
		if _, err := EncodeIngestBatch(testSource(), 1, turns); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
