package workroom

import (
	"context"
	"encoding/base64"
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

	"github.com/wxxb789/symmetry/daemon/internal/contracts"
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
	RunID       string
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
	pending map[string]chan replyResult
	pullRef map[string]string
	ref     atomic.Int64
	cmdQ    *commandQueue
	writeMu sync.Mutex
}

// commandQueue decouples incoming supervisory commands from the single socket
// read loop without a fixed channel capacity so a >128 command burst can NEVER
// block the read loop that must deliver correlated `phx_reply` ACKs (P1-07).
type commandQueue struct {
	mu     sync.Mutex
	items  []json.RawMessage
	notify chan struct{}
	closed bool
}

func newCommandQueue() *commandQueue {
	return &commandQueue{notify: make(chan struct{}, 1)}
}

func (q *commandQueue) push(raw json.RawMessage) {
	copied := append(json.RawMessage(nil), raw...)
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return
	}
	q.items = append(q.items, copied)
	q.mu.Unlock()
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

func (q *commandQueue) pop(ctx context.Context) (json.RawMessage, bool) {
	for {
		q.mu.Lock()
		if len(q.items) > 0 {
			item := q.items[0]
			q.items[0] = nil
			q.items = q.items[1:]
			if len(q.items) == 0 {
				q.items = nil
			}
			q.mu.Unlock()
			return item, true
		}
		closed := q.closed
		q.mu.Unlock()
		if closed {
			return nil, false
		}
		select {
		case <-ctx.Done():
			return nil, false
		case <-q.notify:
		}
	}
}

func (q *commandQueue) close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

type replyResult struct {
	Status   string
	Response json.RawMessage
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
		pending:     map[string]chan replyResult{},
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

	// Phoenix Endpoint auth_token subprotocol format: base64url.bearer.phx.<base64url-no-pad(token)>
	// plus explicit vsn=2.0.0 serializer query parameter (P1-02).
	protocols := []string{"phoenix"}
	if c.Token != "" {
		protocols = append(protocols, AuthSubprotocol(c.Token))
	}

	socket, err := c.Dial(ctx, c.socketURL(), protocols, nil)
	if err != nil {
		return err
	}

	c.mu.Lock()
	c.socket = socket
	c.joinRef = c.nextRef()
	c.pending = map[string]chan replyResult{}
	c.pullRef = map[string]string{}
	cmdQ := newCommandQueue()
	c.cmdQ = cmdQ
	joinRef := c.joinRef
	c.mu.Unlock()

	// P1-07: Execute supervisory commands on a dedicated worker goroutine draining an
	// unbounded in-memory queue so the single socket read loop NEVER blocks on backlog
	// (>128 commands) while awaiting correlated `phx_reply` ACKs!
	sessionCtx, cancelSession := context.WithCancel(ctx)
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		for {
			rawCmd, ok := cmdQ.pop(sessionCtx)
			if !ok {
				return
			}
			if c.Relay != nil {
				_ = c.Relay.ApplyCommand(sessionCtx, rawCmd)
			}
		}
	}()

	defer func() {
		cancelSession()
		cmdQ.close()
		c.mu.Lock()
		c.socket = nil
		c.cmdQ = nil
		for ref, ch := range c.pending {
			close(ch)
			delete(c.pending, ref)
		}
		c.pullRef = map[string]string{}
		c.mu.Unlock()
		_ = socket.Close()
		<-workerDone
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
		if c.Relay != nil && c.Relay.HasGap() {
			return ErrGap
		}
	}
}

func (c *Client) handleFrame(ctx context.Context, joinRef string, payload []byte) error {
	// P2-06: Scan every incoming WebSocket frame through the strict wire JSON scanner.
	if err := contracts.ScanWireJSON(payload); err != nil {
		return fmt.Errorf("scan phoenix frame: %w", err)
	}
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
		// P2-06: Strictly validate every live run:command frame before enqueuing.
		if _, err := decodeCommand(body); err != nil {
			return err
		}
		c.enqueueCommand(ctx, body)
		return nil
	case "room:diff_updated":
		return decodeDiffUpdated(body)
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
		c.mu.Lock()
		ch, ok := c.pending[ref]
		if ok {
			delete(c.pending, ref)
		}
		pullKind, isPull := c.pullRef[ref]
		if isPull {
			delete(c.pullRef, ref)
		}
		c.mu.Unlock()
		if ok {
			ch <- replyResult{Status: reply.Status, Response: reply.Response}
			return nil
		}
		if reply.Status == "ok" && len(reply.Response) > 0 {
			if isPull && pullKind == "events" {
				// P2-02: Apply authoritative timeline catch-up pull response to heal any lost tail event.
				if c.Relay != nil {
					if err := c.Relay.ApplyJoin(ctx, reply.Response); err != nil {
						return err
					}
				}
				return nil
			}
			c.handlePulledCommands(ctx, reply.Response)
		}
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
			if err := c.writeRaw(socket, frame); err != nil {
				return
			}
			// Authoritative command pull on heartbeat so missed post-commit commands
			// are recovered promptly without waiting for a reconnect (P1-07).
			pullRef := c.nextRef()
			c.mu.Lock()
			if c.pullRef != nil {
				c.pullRef[pullRef] = "commands"
			}
			c.mu.Unlock()
			_ = c.writeFrame(c.currentJoinRef(), pullRef, "pull_commands", map[string]any{})

			// P2-02: Authoritative timeline catch-up pull on heartbeat to heal a lost final
			// broadcast even when no subsequent room event ever arrives.
			if c.Relay != nil {
				eventsRef := c.nextRef()
				c.mu.Lock()
				if c.pullRef != nil {
					c.pullRef[eventsRef] = "events"
				}
				c.mu.Unlock()
				_ = c.writeFrame(c.currentJoinRef(), eventsRef, "pull_events", map[string]any{
					"after_seq":         c.Relay.Cursor(),
					"redaction_version": c.Relay.RedactionVersion(),
				})
			}
		}
	}
}

// AckCommand pushes a correlated durable command acknowledgement and waits for the server reply (P1-07).
func (c *Client) AckCommand(ctx context.Context, command Command) error {
	return c.AckCommandOutcome(ctx, command, "")
}

// AckCommandOutcome sends a correlated `run:command_ack` with optional terminal outcome (`applied`/`rejected`/`unknown`).
func (c *Client) AckCommandOutcome(ctx context.Context, command Command, outcome string) error {
	return c.AckCommandOutcomeForTurn(ctx, command, outcome, "")
}

// AckCommandOutcomeForTurn sends a correlated `run:command_ack` carrying the daemon-verified
// `applied_in_turn_id` when a native steer was actually applied to a live turn (P1-03, P1-07).
func (c *Client) AckCommandOutcomeForTurn(ctx context.Context, command Command, outcome, appliedTurnID string) error {
	payload := map[string]any{
		"run_id":      command.RunID,
		"command_seq": command.CommandSeq,
		"command_id":  command.ID,
	}
	if outcome != "" {
		payload["outcome"] = outcome
	}
	if appliedTurnID != "" {
		payload["applied_in_turn_id"] = appliedTurnID
	}
	_, err := c.pushAndWait(ctx, "run:command_ack", payload)
	return err
}

// PushDiffUpdate pushes a live scrubbed worktree diff projection over the connected Workroom Channel (P2-08/P2-09).
func (c *Client) PushDiffUpdate(ctx context.Context, payload map[string]any) error {
	_, err := c.pushAndWait(ctx, "run:diff_update", payload)
	return err
}

func (c *Client) pushAndWait(ctx context.Context, event string, payload any) (json.RawMessage, error) {
	ref := c.nextRef()
	ch := make(chan replyResult, 1)

	c.mu.Lock()
	if c.pending == nil {
		c.pending = map[string]chan replyResult{}
	}
	c.pending[ref] = ch
	c.mu.Unlock()

	if err := c.writeFrame(c.currentJoinRef(), ref, event, payload); err != nil {
		c.mu.Lock()
		delete(c.pending, ref)
		c.mu.Unlock()
		return nil, err
	}

	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	select {
	case result, ok := <-ch:
		if !ok {
			return nil, errors.New("workroom socket closed awaiting push reply")
		}
		if result.Status != "ok" {
			return nil, fmt.Errorf("workroom push %s rejected: %s", event, string(result.Response))
		}
		return result.Response, nil
	case <-waitCtx.Done():
		c.mu.Lock()
		delete(c.pending, ref)
		c.mu.Unlock()
		return nil, waitCtx.Err()
	}
}

func (c *Client) handlePulledCommands(ctx context.Context, response json.RawMessage) {
	if c.Relay == nil {
		return
	}
	var pulled struct {
		Commands []json.RawMessage `json:"commands"`
	}
	if err := json.Unmarshal(response, &pulled); err != nil {
		return
	}
	for _, raw := range pulled.Commands {
		c.enqueueCommand(ctx, raw)
	}
}

func (c *Client) enqueueCommand(ctx context.Context, raw json.RawMessage) {
	c.mu.Lock()
	q := c.cmdQ
	c.mu.Unlock()
	if q == nil {
		// Unit tests driving handleFrame directly without session(): execute inline only if no worker.
		if c.Relay != nil {
			_ = c.Relay.ApplyCommand(ctx, raw)
		}
		return
	}
	q.push(raw)
}

// AuthSubprotocol encodes a bearer token into Phoenix's `base64url.bearer.phx.<token>` subprotocol.
func AuthSubprotocol(token string) string {
	return "base64url.bearer.phx." + base64.RawURLEncoding.EncodeToString([]byte(token))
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
	return c.writeRaw(socket, frame)
}

func (c *Client) writeRaw(socket Socket, frame []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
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
	query := parsed.Query()
	query.Set("vsn", "2.0.0")
	if c.RunID != "" {
		query.Set("run_id", c.RunID)
	}
	parsed.RawQuery = query.Encode()
	return parsed.String()
}
