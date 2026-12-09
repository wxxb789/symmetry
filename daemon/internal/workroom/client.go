package workroom

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Socket is the minimal websocket surface used by the relay client.
type Socket interface {
	WriteText([]byte) error
	ReadMessage() (int, []byte, error)
	Close() error
	SetReadDeadline(time.Time) error
}

// Dialer opens one websocket transport.
type Dialer func(ctx context.Context, rawURL string, protocols []string, headers http.Header) (Socket, error)

// Client joins one workroom topic and reconnects with the durable cursor.
type Client struct {
	BaseURL     string
	Token       string
	WorkroomID  string
	Relay       *Relay
	Dial        Dialer
	Heartbeat   time.Duration
	MinBackoff  time.Duration
	MaxBackoff  time.Duration
	ReadTimeout time.Duration

	mu      sync.Mutex
	socket  Socket
	joinRef string
	ref     atomic.Int64
}

// NewClient builds a relay client for the configured control origin.
func NewClient(baseURL, token, workroomID string, relay *Relay, dial Dialer) *Client {
	return &Client{
		BaseURL:     baseURL,
		Token:       token,
		WorkroomID:  workroomID,
		Relay:       relay,
		Dial:        dial,
		Heartbeat:   30 * time.Second,
		MinBackoff:  200 * time.Millisecond,
		MaxBackoff:  5 * time.Second,
		ReadTimeout: 60 * time.Second,
	}
}

// Run relays until the context is canceled.
func (c *Client) Run(ctx context.Context) error {
	backoff := c.MinBackoff
	for {
		err := c.session(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil {
			err = io.EOF
		}

		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}

		backoff *= 2
		if backoff > c.MaxBackoff {
			backoff = c.MaxBackoff
		}
	}
}

func (c *Client) session(ctx context.Context) error {
	cursor, version := int64(0), int64(0)
	if c.Relay != nil {
		cursor, version = c.Relay.Cursor(), c.Relay.RedactionVersion()
	}

	socket, err := c.Dial(ctx, c.socketURL(), []string{"phoenix", c.Token}, nil)
	if err != nil {
		return err
	}

	c.mu.Lock()
	c.socket = socket
	c.joinRef = c.nextRef()
	joinRef := c.joinRef
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.socket = nil
		c.mu.Unlock()
		_ = socket.Close()
	}()

	if err := c.writeFrame(joinRef, joinRef, "phx_join", map[string]any{
		"after_seq":         cursor,
		"redaction_version": version,
	}); err != nil {
		return err
	}

	stopHeartbeat := make(chan struct{})
	defer close(stopHeartbeat)
	go c.heartbeat(stopHeartbeat, socket)

	for {
		_ = socket.SetReadDeadline(time.Now().Add(c.ReadTimeout))
		_, payload, err := socket.ReadMessage()
		if err != nil {
			return err
		}

		if err := c.handleFrame(ctx, joinRef, payload); err != nil {
			return err
		}
	}
}

func (c *Client) handleFrame(ctx context.Context, joinRef string, payload []byte) error {
	var frame []json.RawMessage
	if err := json.Unmarshal(payload, &frame); err != nil {
		return fmt.Errorf("decode phoenix frame: %w", err)
	}
	if len(frame) < 4 {
		return nil
	}

	var event string
	if err := json.Unmarshal(frame[3], &event); err != nil {
		return fmt.Errorf("decode phoenix event: %w", err)
	}

	var body json.RawMessage
	if len(frame) >= 5 {
		body = frame[4]
	}

	switch event {
	case "phx_reply":
		return c.handleReply(ctx, joinRef, frame[1], body)
	case "phx_error", "phx_close":
		return fmt.Errorf("workroom channel %s", event)
	case "room:event":
		return c.Relay.ApplyRoomEvent(ctx, body)
	case "run:token_delta":
		err := c.Relay.ApplyChunk(ctx, body)
		if errors.Is(err, ErrInactiveTurn) {
			return nil
		}
		return err
	case "run:turn_started":
		return c.Relay.TurnStarted(ctx, body)
	case "run:command":
		return c.Relay.ApplyCommand(ctx, body)
	default:
		return nil
	}
}

func (c *Client) handleReply(ctx context.Context, joinRef string, refRaw json.RawMessage, body json.RawMessage) error {
	var ref string
	if err := json.Unmarshal(refRaw, &ref); err != nil {
		return nil
	}

	var reply struct {
		Status   string          `json:"status"`
		Response json.RawMessage `json:"response"`
	}
	if err := json.Unmarshal(body, &reply); err != nil {
		return fmt.Errorf("decode phoenix reply: %w", err)
	}

	if ref != joinRef {
		if reply.Status == "error" {
			return fmt.Errorf("workroom push rejected: %s", string(reply.Response))
		}
		return nil
	}

	if reply.Status != "ok" {
		return fmt.Errorf("workroom join rejected: %s", string(reply.Response))
	}
	if c.Relay == nil {
		return nil
	}
	return c.Relay.ApplyJoin(ctx, reply.Response)
}

func (c *Client) heartbeat(stop <-chan struct{}, socket Socket) {
	ticker := time.NewTicker(c.Heartbeat)
	defer ticker.Stop()

	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			ref := c.nextRef()
			frame, err := json.Marshal([]any{nil, ref, "phoenix", "heartbeat", map[string]any{}})
			if err != nil {
				return
			}
			if err := socket.WriteText(frame); err != nil {
				return
			}
		}
	}
}

// AckCommand pushes a durable command acknowledgement.
func (c *Client) AckCommand(_ context.Context, command Command) error {
	ref := c.nextRef()
	return c.writeFrame(c.currentJoinRef(), ref, "run:command_ack", map[string]any{
		"run_id":      command.RunID,
		"command_seq": command.CommandSeq,
		"command_id":  command.ID,
	})
}

func (c *Client) writeFrame(joinRef, ref, event string, payload any) error {
	frame, err := json.Marshal([]any{joinRef, ref, "workroom:" + c.WorkroomID, event, payload})
	if err != nil {
		return err
	}

	c.mu.Lock()
	socket := c.socket
	c.mu.Unlock()
	if socket == nil {
		return errors.New("workroom socket is not connected")
	}
	return socket.WriteText(frame)
}

func (c *Client) currentJoinRef() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.joinRef
}

func (c *Client) nextRef() string {
	return strconv.FormatInt(c.ref.Add(1), 10)
}

func (c *Client) socketURL() string {
	parsed, err := url.Parse(c.BaseURL)
	if err != nil {
		return c.BaseURL
	}
	switch parsed.Scheme {
	case "https":
		parsed.Scheme = "wss"
	default:
		parsed.Scheme = "ws"
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/") + "/socket/websocket"
	return parsed.String()
}
