package contractfake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/contracts"
	"github.com/wxxb789/symmetry/daemon/internal/phx"
)

// Phoenix is one contract-checked Phoenix V2 socket server.
type Phoenix struct {
	topic     string
	validator *contracts.Validator

	mu        sync.Mutex
	joinReply any
	inbox     chan []byte
	events    []phx.Frame
	closed    bool
}

// NewPhoenix starts a fake socket for one topic.
func NewPhoenix(topic string) (*Phoenix, error) {
	validator, err := contracts.Shared()
	if err != nil {
		return nil, err
	}
	return &Phoenix{
		topic:     topic,
		validator: validator,
		joinReply: map[string]any{},
		inbox:     make(chan []byte, 32),
	}, nil
}

// SetJoinResponse replaces the `phx_reply` join payload.
func (p *Phoenix) SetJoinResponse(response any) {
	p.mu.Lock()
	p.joinReply = response
	p.mu.Unlock()
}

// Dialer returns a phx.Dialer bound to this fake.
func (p *Phoenix) Dialer() phx.Dialer {
	return func(context.Context, string, []string, http.Header) (phx.Socket, error) {
		return p, nil
	}
}

// Events returns every event frame observed after the join.
func (p *Phoenix) Events() []phx.Frame {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]phx.Frame, len(p.events))
	copy(out, p.events)
	return out
}

// WriteText implements phx.Socket.
func (p *Phoenix) WriteText(raw []byte) error {
	frame, err := phx.Decode(raw)
	if err != nil {
		return err
	}
	switch frame.Event {
	case "phx_join":
		p.mu.Lock()
		reply := p.joinReply
		p.mu.Unlock()
		return p.reply(frame, "ok", reply)
	case "heartbeat":
		return nil
	}

	p.mu.Lock()
	p.events = append(p.events, frame)
	p.mu.Unlock()
	if schemaName, ok := phoenixPayloadSchema[frame.Event]; ok && len(frame.Payload) > 0 {
		value, err := contracts.DecodeWireValue(frame.Payload)
		if err != nil {
			return fmt.Errorf("contractfake: decode %s payload: %w", frame.Event, err)
		}
		if err := p.validator.Validate(schemaName, value); err != nil {
			return fmt.Errorf("contractfake: validate %s payload: %w", frame.Event, err)
		}
	}
	switch frame.Event {
	case "run:chunk":
		var chunk struct {
			RunID    string `json:"run_id"`
			TurnID   string `json:"turn_id"`
			ChunkSeq int64  `json:"chunk_seq"`
		}
		if err := json.Unmarshal(frame.Payload, &chunk); err != nil {
			return err
		}
		return p.reply(frame, "ok", map[string]any{
			"accepted":  true,
			"run_id":    chunk.RunID,
			"turn_id":   chunk.TurnID,
			"chunk_seq": chunk.ChunkSeq,
		})
	case "run:command_ack":
		var ack struct {
			CommandID string `json:"command_id"`
		}
		if err := json.Unmarshal(frame.Payload, &ack); err != nil {
			return err
		}
		return p.reply(frame, "ok", map[string]any{
			"accepted":   true,
			"command_id": ack.CommandID,
		})
	default:
		return p.reply(frame, "ok", map[string]any{})
	}
}

func (p *Phoenix) reply(frame phx.Frame, status string, response any) error {
	raw, err := phx.Encode(frame.JoinRef, frame.Ref, frame.Topic, "phx_reply", map[string]any{
		"status":   status,
		"response": response,
	})
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return errors.New("contractfake: socket closed")
	}
	p.inbox <- raw
	return nil
}

// ReadMessage implements phx.Socket.
func (p *Phoenix) ReadMessage() (int, []byte, error) {
	raw, ok := <-p.inbox
	if !ok {
		return 0, nil, io.EOF
	}
	return 1, raw, nil
}

// Close implements phx.Socket.
func (p *Phoenix) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.closed {
		p.closed = true
		close(p.inbox)
	}
	return nil
}

// SetReadDeadline implements phx.Socket.
func (p *Phoenix) SetReadDeadline(time.Time) error { return nil }

var phoenixPayloadSchema = map[string]string{
	"run:chunk":       "run-chunk",
	"run:command_ack": "run-command-ack",
}
