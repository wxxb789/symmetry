package workroom

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/wxxb789/symmetry/daemon/internal/contracts"
	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/phx"
)

// Sender pushes the daemon's contract-typed realtime events on a joined workroom
// channel. Every payload is validated against the compiled Draft 2020-12 schema
// before the frame reaches the socket.
type Sender struct {
	channel   *phx.Channel
	validator *contracts.Validator
}

// Sender returns a typed sender bound to the live workroom channel.
func (c *Client) Sender() (*Sender, error) {
	channel := c.currentChannel()
	if channel == nil {
		return nil, errors.New("workroom socket is not connected")
	}
	validator, err := contracts.Shared()
	if err != nil {
		return nil, fmt.Errorf("load contract validator: %w", err)
	}
	return &Sender{channel: channel, validator: validator}, nil
}

// RunChunk publishes one live token chunk (`run:chunk`).
func (s *Sender) RunChunk(ctx context.Context, chunk gen.RunChunk) error {
	response, err := s.push(ctx, "run:chunk", "run-chunk", chunk)
	if err == nil {
		return validateChunkReply(response, chunk)
	}
	var replyErr *phx.ReplyError
	if errors.As(err, &replyErr) {
		if expected, ok := chunkSeqGapExpected(replyErr.Response); ok {
			return &ChunkSeqGapError{Expected: expected}
		}
	}
	return err
}

func validateChunkReply(response json.RawMessage, chunk gen.RunChunk) error {
	trimmed := bytes.TrimSpace(response)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("{}")) {
		return nil
	}
	value, err := contracts.DecodeWireValue(trimmed)
	if err != nil {
		return fmt.Errorf("workroom: decode run:chunk reply: %w", err)
	}
	validator, err := contracts.Shared()
	if err != nil {
		return fmt.Errorf("load contract validator: %w", err)
	}
	if err := validator.Validate("workroom-chunk-reply", value); err != nil {
		return fmt.Errorf("validate run:chunk reply: %w", err)
	}
	var reply struct {
		Accepted bool   `json:"accepted"`
		RunID    string `json:"run_id"`
		TurnID   string `json:"turn_id"`
		ChunkSeq int64  `json:"chunk_seq"`
	}
	if err := json.Unmarshal(trimmed, &reply); err != nil {
		return fmt.Errorf("workroom: decode run:chunk reply: %w", err)
	}
	if !reply.Accepted || reply.RunID != chunk.RunId || reply.TurnID != chunk.TurnId || reply.ChunkSeq != chunk.ChunkSeq {
		return fmt.Errorf("workroom: run:chunk reply did not acknowledge (%s, %s, %d)", chunk.RunId, chunk.TurnId, chunk.ChunkSeq)
	}
	return nil
}

// ChunkSeqGapError reports Control's authoritative next chunk sequence after it
// rejected a frame as a gap: the previous frame already advanced the stream
// (its reply was lost), so a producer must resume at Expected instead of
// replaying the rejected sequence forever.
type ChunkSeqGapError struct {
	Expected int64
}

func (e *ChunkSeqGapError) Error() string {
	return fmt.Sprintf("workroom: Control expects chunk_seq %d", e.Expected)
}

func chunkSeqGapExpected(response json.RawMessage) (int64, bool) {
	var envelope struct {
		Error   gen.ErrorCode `json:"error"`
		Context struct {
			ExpectedChunkSeq int64 `json:"expected_chunk_seq"`
		} `json:"context"`
	}
	if err := json.Unmarshal(response, &envelope); err != nil {
		return 0, false
	}
	if envelope.Error != gen.ErrorChunkSeqGap || envelope.Context.ExpectedChunkSeq < 1 {
		return 0, false
	}
	return envelope.Context.ExpectedChunkSeq, true
}

func (s *Sender) push(ctx context.Context, event, schemaName string, payload any) (json.RawMessage, error) {
	if s == nil || s.channel == nil {
		return nil, errors.New("workroom sender is not joined")
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	value, err := contracts.DecodeWireValue(raw)
	if err != nil {
		return nil, err
	}
	if err := s.validator.Validate(schemaName, value); err != nil {
		return nil, fmt.Errorf("validate %s payload: %w", schemaName, err)
	}
	return s.channel.Push(ctx, event, value)
}
