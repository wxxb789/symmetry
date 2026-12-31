package workroom

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/phx"
)

var sentChunk = gen.RunChunk{ClaimId: claimID, RunId: runID, TurnId: "turn-1", ChunkSeq: 3, Text: "hello"}

// chunkSender joins a client whose run:chunk frames are counted and, when reply
// is non-nil, answered with it.
func chunkSender(t *testing.T, reply map[string]any) (*Sender, *int) {
	t.Helper()
	client, socket := newClient(t, nil)
	sent := new(int)
	client.Dial = scriptReplies(socket, func(frame phx.Frame) map[string]any {
		if frame.Event != "run:chunk" {
			return nil
		}
		*sent++
		return reply
	})
	startSession(t, client)
	sender, err := client.Sender()
	if err != nil {
		t.Fatal(err)
	}
	return sender, sent
}

func TestRunChunkSendsOnlyContractValidPayloads(t *testing.T) {
	t.Parallel()
	sender, sent := chunkSender(t, nil)

	if err := sender.RunChunk(context.Background(), sentChunk); err != nil || *sent != 1 {
		t.Fatalf("valid chunk: err=%v sent=%d", err, *sent)
	}
	invalid := sentChunk
	invalid.TurnId = ""
	if err := sender.RunChunk(context.Background(), invalid); err == nil || *sent != 1 {
		t.Fatalf("invalid chunk: err=%v sent=%d", err, *sent)
	}
}

func TestChunkReplyMustAcknowledgeThatChunk(t *testing.T) {
	t.Parallel()
	ack := func(run, turn string, seq int) string {
		return string(marshal(map[string]any{"accepted": true, "run_id": run, "turn_id": turn, "chunk_seq": seq}))
	}
	for name, response := range map[string]string{
		"missing":          "",
		"null":             "null",
		"empty object":     "{}",
		"another run":      ack(claimID, "turn-1", 3),
		"another turn":     ack(runID, "turn-2", 3),
		"another sequence": ack(runID, "turn-1", 4),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if err := validateChunkReply(json.RawMessage(response), sentChunk); err == nil {
				t.Fatalf("reply %q was accepted", response)
			}
		})
	}
	if err := validateChunkReply(json.RawMessage(ack(runID, "turn-1", 3)), sentChunk); err != nil {
		t.Fatal(err)
	}

	// The same check guards the sending path.
	sender, _ := chunkSender(t, map[string]any{"status": "ok"})
	if err := sender.RunChunk(context.Background(), sentChunk); err == nil {
		t.Fatal("reply without a response was accepted")
	}
}

func TestChunkSeqGapExposesTheExpectedSequence(t *testing.T) {
	t.Parallel()
	rejection := func(code string, context map[string]any) map[string]any {
		return map[string]any{"status": "error", "response": map[string]any{"error": code, "retry": "after_refresh", "context": context}}
	}
	for _, tc := range []struct {
		name     string
		reply    map[string]any
		expected int64
	}{
		{"watermark", rejection("chunk_seq_gap", map[string]any{"expected_chunk_seq": 7}), 7},
		{"zero watermark", rejection("chunk_seq_gap", map[string]any{"expected_chunk_seq": 0}), 0},
		{"no watermark", rejection("chunk_seq_gap", nil), 0},
		{"another error", rejection("turn_not_active", map[string]any{"expected_chunk_seq": 7}), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sender, _ := chunkSender(t, tc.reply)

			err := sender.RunChunk(context.Background(), sentChunk)

			var gap *ChunkSeqGapError
			isGap := errors.As(err, &gap)
			if err == nil || isGap != (tc.expected > 0) || (isGap && gap.Expected != tc.expected) {
				t.Fatalf("err = %v, want expected seq %d", err, tc.expected)
			}
		})
	}
}
