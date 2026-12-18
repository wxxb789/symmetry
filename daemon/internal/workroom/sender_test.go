package workroom

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/contractfake"
	"github.com/wxxb789/symmetry/daemon/internal/contracts"
	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/phx"
)

func TestTypedSendersPushContractValidEvents(t *testing.T) {
	const topic = "workroom:0193ad10-0000-7000-8000-000000000001"
	fake, err := contractfake.NewPhoenix(topic)
	if err != nil {
		t.Fatalf("fake phoenix: %v", err)
	}
	session, err := phx.Dial(context.Background(), phx.Options{
		BaseURL:   "http://127.0.0.1:4000",
		Dial:      fake.Dialer(),
		Heartbeat: time.Hour,
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer session.Close()
	channel, err := session.Join(context.Background(), topic, map[string]any{})
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	validator, err := contracts.Shared()
	if err != nil {
		t.Fatalf("validator: %v", err)
	}
	sender := &Sender{channel: channel, validator: validator}

	if err := sender.RunChunk(context.Background(), gen.RunChunk{
		ClaimId: "0193ad11-0000-7000-8000-000000000033", Generation: 1, RuntimeEpoch: 0,
		RunId: "0193ad11-0000-7000-8000-000000000011", TurnId: "turn-1", ChunkSeq: 3, Text: "hello",
	}); err != nil {
		t.Fatalf("run:chunk: %v", err)
	}

	events := fake.Events()
	if len(events) != 1 {
		t.Fatalf("events = %d, want 1", len(events))
	}
	if events[0].Event != "run:chunk" {
		t.Fatalf("event = %q, want run:chunk", events[0].Event)
	}
	var chunk gen.RunChunk
	if err := json.Unmarshal(events[0].Payload, &chunk); err != nil {
		t.Fatalf("decode chunk: %v", err)
	}
	if chunk.ChunkSeq != 3 || chunk.Text != "hello" {
		t.Fatalf("chunk payload = %+v", chunk)
	}

	if err := sender.RunChunk(context.Background(), gen.RunChunk{
		RunId: "0193ad11-0000-7000-8000-000000000011", ChunkSeq: 4, Text: "missing turn",
	}); err == nil {
		t.Fatal("expected schema rejection for missing turn_id")
	}
	if len(fake.Events()) != 1 {
		t.Fatal("invalid payload reached the socket")
	}
}

func TestChunkReplyMustMatchChunkIdentity(t *testing.T) {
	chunk := gen.RunChunk{
		RunId: "0193ad11-0000-7000-8000-000000000011", TurnId: "turn-1", ChunkSeq: 3,
	}
	if err := validateChunkReply(json.RawMessage(`{"accepted":true,"run_id":"0193ad11-0000-7000-8000-000000000011","turn_id":"turn-1","chunk_seq":3}`), chunk); err != nil {
		t.Fatalf("matching chunk reply: %v", err)
	}
	if err := validateChunkReply(json.RawMessage(`{"accepted":true,"run_id":"0193ad11-0000-7000-8000-000000000011","turn_id":"turn-1","chunk_seq":4}`), chunk); err == nil {
		t.Fatal("mismatched chunk_seq reply was accepted")
	}
	if err := validateChunkReply(json.RawMessage(`{"accepted":true,"run_id":"0193ad11-0000-7000-8000-000000000011","turn_id":"turn-2","chunk_seq":3}`), chunk); err == nil {
		t.Fatal("mismatched turn_id reply was accepted")
	}
}

// Control answers a stale live chunk with its expected watermark; the sender must
// expose that so a producer can resume contiguously instead of wedging the turn.
func TestChunkSeqGapExpectedDecodesControlWatermark(t *testing.T) {
	expected, ok := chunkSeqGapExpected(json.RawMessage(
		`{"error":"chunk_seq_gap","retry":"after_refresh","context":{"expected_chunk_seq":7}}`,
	))
	if !ok || expected != 7 {
		t.Fatalf("chunk_seq_gap decode = (%d, %v), want (7, true)", expected, ok)
	}
	for name, response := range map[string]string{
		"other code":  `{"error":"turn_not_active","retry":"never"}`,
		"no expected": `{"error":"chunk_seq_gap","retry":"after_refresh"}`,
		"zero":        `{"error":"chunk_seq_gap","retry":"after_refresh","context":{"expected_chunk_seq":0}}`,
		"malformed":   `not-json`,
	} {
		if _, ok := chunkSeqGapExpected(json.RawMessage(response)); ok {
			t.Fatalf("%s: response %s decoded as a chunk gap", name, response)
		}
	}
}
