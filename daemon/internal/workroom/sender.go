package workroom

import (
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
	err := s.push(ctx, "run:chunk", "run-chunk", chunk)
	if err == nil {
		return nil
	}
	var replyErr *phx.ReplyError
	if errors.As(err, &replyErr) {
		if expected, ok := chunkSeqGapExpected(replyErr.Response); ok {
			return &ChunkSeqGapError{Expected: expected}
		}
	}
	return err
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

// TurnStarted publishes one live turn start (`run:turn_started`).
func (s *Sender) TurnStarted(ctx context.Context, started gen.RunTurnStarted) error {
	return s.push(ctx, "run:turn_started", "run-turn-started", started)
}

// DiffUpdated publishes one scrubbed diff projection (`run:diff_update`).
func (s *Sender) DiffUpdated(ctx context.Context, projection gen.DiffProjectionRequest) error {
	return s.push(ctx, "run:diff_update", "diff-projection-request", projection)
}

func (s *Sender) push(ctx context.Context, event, schemaName string, payload any) error {
	if s == nil || s.channel == nil {
		return errors.New("workroom sender is not joined")
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	value, err := contracts.DecodeWireValue(raw)
	if err != nil {
		return err
	}
	if err := s.validator.Validate(schemaName, value); err != nil {
		return fmt.Errorf("validate %s payload: %w", schemaName, err)
	}
	_, err = s.channel.Push(ctx, event, value)
	return err
}
