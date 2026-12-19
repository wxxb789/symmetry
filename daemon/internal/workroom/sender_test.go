package workroom

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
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

func TestRunChunkRejectsMissingReplyEnvelope(t *testing.T) {
	const roomID = "0193ad10-0000-7000-8000-000000000001"
	const topic = "workroom:" + roomID
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	socket := newDuplexFakeSocket()
	session, err := phx.Dial(ctx, phx.Options{
		BaseURL: "http://127.0.0.1:4000",
		Dial: func(context.Context, string, []string, http.Header) (phx.Socket, error) {
			return socket, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	socket.inCh <- mustJoinReplyFrame(t, topic, "1", roomID, 0, 0, 0)
	channel, err := session.Join(ctx, topic, map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	<-socket.outCh // phx_join
	validator, err := contracts.Shared()
	if err != nil {
		t.Fatal(err)
	}
	sender := &Sender{channel: channel, validator: validator}
	chunk := gen.RunChunk{
		ClaimId: "0193ad11-0000-7000-8000-000000000033", Generation: 1,
		RunId: "0193ad11-0000-7000-8000-000000000011", TurnId: "turn-1", ChunkSeq: 3, Text: "hello",
	}
	for _, tc := range []struct{ name, response string }{
		{"empty object", "{}"}, {"missing", ""}, {"null", "null"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result := make(chan error, 1)
			go func() { result <- sender.RunChunk(ctx, chunk) }()
			select {
			case raw := <-socket.outCh:
				frame, err := phx.Decode(raw)
				if err != nil || frame.Event != "run:chunk" {
					t.Fatalf("expected run:chunk frame, got %s (%v)", raw, err)
				}
				reply := map[string]any{"status": "ok"}
				if tc.response != "" {
					reply["response"] = json.RawMessage(tc.response)
				}
				encoded, err := phx.Encode(frame.JoinRef, frame.Ref, topic, "phx_reply", reply)
				if err != nil {
					t.Fatal(err)
				}
				socket.inCh <- encoded
			case err := <-result:
				t.Fatalf("run:chunk failed before reaching the socket: %v", err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			if err := <-result; err == nil || !strings.Contains(err.Error(), "run:chunk reply:") {
				t.Fatalf("expected run:chunk reply rejection for %q, got %v", tc.response, err)
			}
		})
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
