package copilot_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/copilot"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/adaptertest"
)

const hookNoise = `{"type":"hook.start","data":{"hookType":"preToolUse"}}`

func chunk(message string, index, count int, content string) string {
	return fmt.Sprintf(`{"type":"assistant.message","data":{"messageId":%q,"content":%q,"chunkIndex":%d,"chunkCount":%d}}`, message, content, index, count)
}

// A partial chunk waits for its response to finish, and is published before any
// record that follows it. Each poll below lists the entries it publishes.
func TestDeferredChunkPublishesBeforeWhatFollows(t *testing.T) {
	t.Parallel()
	const userEntry = "0c0a0000-0000-4000-8000-000000000040"
	head := fixture(t, "events-chunked.jsonl")[:3] // header, prompt, chunk 0 of 2
	first := []string{userEntry, chunkEntry + "#0"}
	cases := []struct {
		name  string
		tail  []string
		polls [][]string
	}{
		{"end of file", nil, [][]string{first}},
		{"final chunk", fixture(t, "events-chunked.jsonl")[3:], [][]string{first, {chunkEntry + "#1"}}},
		{"user message", []string{`{"type":"user.message","data":{"content":"stop","messageId":"u2"}}`}, [][]string{first, {"u2"}}},
		{"tool start", []string{`{"type":"tool.execution_start","data":{"toolCallId":"c1","toolName":"bash"}}`}, [][]string{first, {"c1"}}},
		{"tool result", []string{`{"type":"tool.execution_complete","id":"r1","data":{"toolCallId":"c0","success":true}}`}, [][]string{first, {"r1:c0"}}},
		{"another message", []string{`{"type":"assistant.message","data":{"messageId":"m2","content":"other"}}`}, [][]string{first, {"m2"}}},
		{"compaction", []string{`{"type":"session.compaction_complete","id":"k1","data":{"success":true,"summaryContent":"brief"}}`}, [][]string{first, {"k1"}}},
		{"three chunks", []string{chunk("m3", 0, 3, "a"), chunk("m3", 1, 3, "b"), chunk("m3", 2, 3, "c")},
			[][]string{first, {"m3#0", "m3#1"}, {"m3#2"}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			reader := open(t, chunkedID, slices.Concat(head, c.tail)...)
			for i, want := range c.polls {
				delta := reader.Poll()
				if got := entries(delta.Turns); !slices.Equal(got, want) || delta.More != (i < len(c.polls)-1) {
					t.Fatalf("poll %d = %q more:%v, want %q", i+1, got, delta.More, want)
				}
			}
			if len(reader.Cursor.Deferred) != 0 {
				t.Fatalf("still queued: %+v", reader.Cursor.Deferred)
			}
		})
	}
}

// A chunk keeps the model it was written under, even when a model change and a
// page boundary come before it is published. Cursor state holds neither its
// text nor a model name.
func TestDeferredChunkKeepsItsModel(t *testing.T) {
	t.Parallel()
	header := `{"type":"session.start","data":{"selectedModel":"model-a","context":{"cwd":"/work"}}}`
	change := `{"type":"session.model_change","data":{"newModel":"model-b"}}`
	for name, gap := range map[string]int{"same page": 0, "next page": adaptertest.PageLines - 2} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			lines := slices.Concat(
				[]string{header, chunk("m1", 0, 2, "under-a")},
				adaptertest.Repeat(hookNoise, gap),
				[]string{change, chunk("m1", 1, 2, "under-b")},
			)
			reader := open(t, chunkedID, lines...)
			var got []string
			for {
				delta := reader.Poll()
				state, err := json.Marshal([]any{delta.Continuation, delta.Deferred})
				if err != nil {
					t.Fatal(err)
				}
				for _, secret := range []string{"under-a", "model-a", "model-b", `"m1"`} {
					if strings.Contains(string(state), secret) {
						t.Fatalf("cursor state holds %s: %s", secret, state)
					}
				}
				for _, turn := range delta.Turns {
					got = append(got, turn.Content+"@"+turn.Model)
				}
				if !delta.More {
					break
				}
			}
			if want := []string{"under-a@model-a", "under-b@model-b"}; !slices.Equal(got, want) {
				t.Fatalf("turns = %q, want %q", got, want)
			}
		})
	}
}

// A chunk queued on an earlier page survives a failed upload: the resumed scan
// publishes every chunk once, with consecutive turn numbers.
func TestChunkAcrossPollsIsNeitherReplayedNorLost(t *testing.T) {
	t.Parallel()
	log := fixture(t, "events-chunked.jsonl")
	root := t.TempDir()
	adaptertest.Write(t, filepath.Join(root, "session-state", chunkedID, "events.jsonl"),
		slices.Concat(log[:3], adaptertest.Repeat(hookNoise, adaptertest.PageLines-3), log[3:])...)
	engine := adaptertest.NewEngine(t, copilot.Collector(), root)
	engine.FailUpload = 2
	if err := engine.Sync(); !errors.Is(err, adaptertest.ErrUpload) {
		t.Fatalf("sync = %v", err)
	}
	engine.Rebind()
	engine.MustSync()

	want := []string{"Explain the patch.", "The patch adds", " a retry."}
	if got := engine.Contents(); !slices.Equal(got, want) {
		t.Fatalf("uploaded %q, want %q", got, want)
	}
	for i, turn := range engine.Turns {
		if turn.TurnSeq != i+1 {
			t.Fatalf("turn %d has turn_seq %d", i, turn.TurnSeq)
		}
	}
}
