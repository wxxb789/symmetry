package workroom

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/contracts"
	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/phx"
)

// Socket is the minimal websocket surface used by the relay client.
type Socket = phx.Socket

// Dialer opens one websocket transport.
type Dialer = phx.Dialer

// AuthSubprotocol encodes a bearer token into Phoenix's auth subprotocol.
func AuthSubprotocol(token string) string { return phx.AuthSubprotocol(token) }

// Client joins one workroom topic and reconnects with the durable cursor.
type Client struct {
	BaseURL     string
	Token       string
	RunID       string
	WorkroomID  string
	RunFence    func(runID string) (claimID string, generation int64, runtimeEpoch int64, ok bool)
	Relay       *Relay
	Dial        Dialer
	Heartbeat   time.Duration
	MinBackoff  time.Duration
	MaxBackoff  time.Duration
	ReadTimeout time.Duration
	// HealthyResetAfter is the minimum joined time before a disconnect resets
	// reconnect backoff to MinBackoff; shorter sessions keep backing off.
	HealthyResetAfter time.Duration

	mu       sync.Mutex
	channel  *phx.Channel
	pullRef  map[string]pullRefEntry
	cmdQ     *commandQueue
	joinedAt atomic.Pointer[time.Time]

	joinReadyOnce sync.Once
	joinReadyCh   chan struct{}
}

const (
	maxCommandQueueSize      = 256
	defaultHealthyResetAfter = 10 * time.Second
)

type pullRefEntry struct {
	kind string
	at   time.Time
}

// commandQueue decouples incoming supervisory commands from the single socket
// read loop without a fixed channel capacity so a >128 command burst can NEVER
// block the read loop that must deliver correlated `phx_reply` ACKs (P1-07).
// `seen` covers both queued and executing ids until `complete` releases them.
// `deferred` records skipped excess durable commands so the worker re-pulls
// once the queue drains to half capacity.
type commandQueue struct {
	mu       sync.Mutex
	items    []json.RawMessage
	seen     map[string]struct{}
	notify   chan struct{}
	closed   bool
	deferred bool
}

func newCommandQueue() *commandQueue {
	return &commandQueue{seen: map[string]struct{}{}, notify: make(chan struct{}, 1)}
}

func (q *commandQueue) push(raw json.RawMessage) error {
	id, err := queuedCommandID(raw)
	if err != nil {
		return err
	}
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return nil
	}
	if id != "" {
		if _, duplicate := q.seen[id]; duplicate {
			q.mu.Unlock()
			return nil
		}
	}
	if len(q.items) >= maxCommandQueueSize {
		// Control keeps un-ACKed commands durable; dropping the excess here
		// bounds memory while a worker drains the accepted batch.
		q.deferred = true
		q.mu.Unlock()
		return nil
	}
	q.items = append(q.items, append(json.RawMessage(nil), raw...))
	if id != "" {
		q.seen[id] = struct{}{}
	}
	q.mu.Unlock()
	select {
	case q.notify <- struct{}{}:
	default:
	}
	return nil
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

// complete releases an executing command id so a later pull may retry it.
func (q *commandQueue) complete(id string) {
	if id == "" {
		return
	}
	q.mu.Lock()
	delete(q.seen, id)
	q.mu.Unlock()
}

func (q *commandQueue) deferredPullReady() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.deferred && len(q.items) <= maxCommandQueueSize/2
}

func (q *commandQueue) clearDeferred() {
	q.mu.Lock()
	q.deferred = false
	q.mu.Unlock()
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

// purgeQuarantined drops any queued unexecuted supervisory command whose
// `covered_room_seq` or payload references a quarantined/redacted room sequence
// or event ID so redacted input can NEVER execute after quarantine (P1-06).
func (q *commandQueue) purgeQuarantined(targetSeq int64, targetEventID string) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return 0
	}
	kept := q.items[:0]
	removed := 0
	for _, raw := range q.items {
		if commandReferencesQuarantined(raw, targetSeq, targetEventID) {
			if id, err := queuedCommandID(raw); err == nil && id != "" {
				delete(q.seen, id)
			}
			removed++
			continue
		}
		kept = append(kept, raw)
	}
	for i := len(kept); i < len(q.items); i++ {
		q.items[i] = nil
	}
	q.items = kept
	return removed
}

func queuedCommandID(raw json.RawMessage) (string, error) {
	var meta struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		return "", err
	}
	return meta.ID, nil
}

func commandReferencesQuarantined(raw json.RawMessage, targetSeq int64, targetEventID string) bool {
	var meta struct {
		CoveredRoomSeq *int64          `json:"covered_room_seq"`
		Payload        json.RawMessage `json:"payload"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		return false
	}
	if targetSeq > 0 && meta.CoveredRoomSeq != nil && *meta.CoveredRoomSeq == targetSeq {
		return true
	}
	if targetEventID != "" && len(meta.Payload) > 0 && strings.Contains(string(meta.Payload), targetEventID) {
		return true
	}
	return false
}

// NewClient builds a relay client for the configured control origin.
func NewClient(baseURL, token, workroomID string, relay *Relay, dial Dialer) *Client {
	return &Client{
		BaseURL:           baseURL,
		Token:             token,
		WorkroomID:        workroomID,
		Relay:             relay,
		Dial:              dial,
		Heartbeat:         30 * time.Second,
		MinBackoff:        200 * time.Millisecond,
		MaxBackoff:        5 * time.Second,
		ReadTimeout:       60 * time.Second,
		HealthyResetAfter: defaultHealthyResetAfter,
		pullRef:           map[string]pullRefEntry{},
		joinReadyCh:       make(chan struct{}),
	}
}

// WaitInitialJoin blocks until the live relay has completed its first authoritative
// `phx_join` snapshot/delta catch-up (so local redaction_version & tombstones are
// synchronized) or ctx expires (P1-06).
func (c *Client) WaitInitialJoin(ctx context.Context) error {
	c.mu.Lock()
	ch := c.joinReadyCh
	c.mu.Unlock()
	if ch == nil {
		return nil
	}
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Client) signalJoinReady() {
	c.joinReadyOnce.Do(func() {
		c.mu.Lock()
		ch := c.joinReadyCh
		c.mu.Unlock()
		if ch != nil {
			close(ch)
		}
	})
}

func (c *Client) markJoined() {
	now := time.Now()
	c.joinedAt.Store(&now)
	c.signalJoinReady()
}

// Run relays until the context is canceled.
func (c *Client) Run(ctx context.Context) error {
	policy := phx.Backoff{Min: c.MinBackoff, Max: c.MaxBackoff, HealthyAfter: c.HealthyResetAfter}.
		Normalize(200*time.Millisecond, 5*time.Second)
	return phx.Run(ctx, policy, func(ctx context.Context) (time.Duration, error) {
		err := c.session(ctx)
		var joined time.Duration
		if at := c.joinedAt.Swap(nil); at != nil {
			joined = time.Since(*at)
		}
		return joined, err
	})
}

func (c *Client) session(ctx context.Context) error {
	c.joinedAt.Store(nil)
	cursor, version := int64(0), int64(0)
	if c.Relay != nil {
		cursor, version = c.Relay.Cursor(), c.Relay.RedactionVersion()
	}

	session, err := phx.Dial(ctx, phx.Options{
		BaseURL:     c.BaseURL,
		Token:       c.Token,
		RunID:       c.RunID,
		Dial:        c.Dial,
		Heartbeat:   c.Heartbeat,
		ReadTimeout: c.ReadTimeout,
		OnHeartbeat: c.heartbeatPulls,
	})
	if err != nil {
		return err
	}
	defer session.Close()

	channel, err := session.Join(ctx, "workroom:"+c.WorkroomID, map[string]any{
		"protocol_version":  gen.ProtocolVersion,
		"after_seq":         cursor,
		"redaction_version": version,
	})
	if err != nil {
		return err
	}
	if c.Relay != nil {
		if err := c.Relay.ApplyJoin(ctx, channel.JoinReply()); err != nil {
			return err
		}
	}

	sessionCtx, cancelSession := context.WithCancel(ctx)
	cmdQ := newCommandQueue()
	c.mu.Lock()
	c.channel = channel
	c.cmdQ = cmdQ
	c.mu.Unlock()
	c.markJoined()

	var wg sync.WaitGroup
	defer func() {
		cancelSession()
		cmdQ.close()
		wg.Wait()
		c.mu.Lock()
		c.channel = nil
		c.cmdQ = nil
		c.pullRef = map[string]pullRefEntry{}
		c.mu.Unlock()
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			rawCmd, ok := cmdQ.pop(sessionCtx)
			if !ok {
				return
			}
			if c.Relay != nil {
				_ = c.Relay.ApplyCommand(sessionCtx, rawCmd)
			}
			if id, err := queuedCommandID(rawCmd); err == nil {
				cmdQ.complete(id)
			}
			if cmdQ.deferredPullReady() {
				if err := c.pull(channel, "pull_commands", "commands", map[string]any{}); err == nil {
					cmdQ.clearDeferred()
				}
			}
		}
	}()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-session.Done():
			if err := c.drainFrames(ctx, channel); err != nil {
				return err
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return session.Err()
		case frame := <-channel.Frames():
			if err := c.handleFrame(ctx, frame); err != nil {
				return err
			}
			if c.Relay != nil && c.Relay.HasGap() {
				return ErrGap
			}
		}
	}
}

// drainFrames applies every frame already buffered before a socket failure so
// an authoritative join/live pair that arrived together is never dropped.
func (c *Client) drainFrames(ctx context.Context, channel *phx.Channel) error {
	for {
		select {
		case frame := <-channel.Frames():
			if err := c.handleFrame(ctx, frame); err != nil {
				return err
			}
		default:
			return nil
		}
	}
}

// PurgeQuarantinedCommands evicts any queued unexecuted supervisory commands
// referencing the quarantined event/seq from the live client command queue (P1-06).
func (c *Client) PurgeQuarantinedCommands(targetSeq int64, targetEventID string) int {
	c.mu.Lock()
	q := c.cmdQ
	c.mu.Unlock()
	if q == nil {
		return 0
	}
	return q.purgeQuarantined(targetSeq, targetEventID)
}

func (c *Client) handleFrame(ctx context.Context, frame phx.Frame) error {
	if frame.IsReply() {
		return c.handleReply(ctx, frame)
	}
	if frame.IsChannelClose() {
		return fmt.Errorf("workroom channel %s", frame.Event)
	}
	switch frame.Event {
	case "room:event":
		c.maybePurgeFromRoomEvent(frame.Payload)
		if c.Relay == nil {
			return nil
		}
		return c.Relay.ApplyRoomEvent(ctx, frame.Payload)
	case "run:token_delta":
		if c.Relay == nil {
			return nil
		}
		err := c.Relay.ApplyChunk(ctx, frame.Payload)
		if errors.Is(err, ErrInactiveTurn) {
			return nil
		}
		return err
	case "run:turn_started":
		if c.Relay == nil {
			return nil
		}
		return c.Relay.TurnStarted(ctx, frame.Payload)
	case "run:turn_ended":
		if c.Relay == nil {
			return nil
		}
		return c.Relay.TurnEnded(ctx, frame.Payload)
	case "run:command":
		if _, err := decodeCommand(frame.Payload); err != nil {
			return err
		}
		return c.enqueueCommand(ctx, frame.Payload)
	case "room:state_updated":
		return decodeStateUpdated(frame.Payload)
	default:
		return nil
	}
}

func (c *Client) handleReply(ctx context.Context, frame phx.Frame) error {
	reply, err := frame.Reply()
	if err != nil {
		return err
	}

	c.mu.Lock()
	pullEntry, isPull := c.pullRef[frame.Ref]
	if isPull {
		delete(c.pullRef, frame.Ref)
	}
	c.mu.Unlock()

	if isPull {
		if reply.Status != "ok" {
			return fmt.Errorf("workroom push rejected: %s", string(reply.Response))
		}
		if len(reply.Response) == 0 {
			return nil
		}
		if pullEntry.kind == "events" {
			if c.Relay != nil {
				return c.Relay.ApplyPull(ctx, reply.Response)
			}
			return nil
		}
		return c.handlePulledCommands(ctx, reply.Response)
	}
	if reply.Status == "error" {
		return fmt.Errorf("workroom push rejected: %s", string(reply.Response))
	}
	return nil
}

func (c *Client) maybePurgeFromRoomEvent(body json.RawMessage) {
	var ev struct {
		Kind            string `json:"kind"`
		Seq             int64  `json:"seq"`
		RedactedEventID string `json:"redacted_event_id"`
		Payload         struct {
			TargetSeq     int64  `json:"target_seq"`
			TargetEventID string `json:"target_event_id"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(body, &ev); err != nil {
		return
	}
	switch ev.Kind {
	case "redaction_applied":
		if ev.Payload.TargetSeq > 0 || ev.Payload.TargetEventID != "" {
			c.PurgeQuarantinedCommands(ev.Payload.TargetSeq, ev.Payload.TargetEventID)
		}
	case "quarantined_tombstone":
		if ev.Seq > 0 || ev.RedactedEventID != "" {
			c.PurgeQuarantinedCommands(ev.Seq, ev.RedactedEventID)
		}
	}
}

// heartbeatPulls recovers missed durable commands and lost final broadcasts on
// every heartbeat without blocking the socket read loop (P1-07, P2-02).
func (c *Client) heartbeatPulls(_ context.Context, channel *phx.Channel) error {
	if err := c.pull(channel, "pull_commands", "commands", map[string]any{}); err != nil {
		return err
	}
	if c.Relay == nil {
		return nil
	}
	return c.pull(channel, "pull_events", "events", map[string]any{
		"after_seq":         c.Relay.Cursor(),
		"redaction_version": c.Relay.RedactionVersion(),
	})
}

func (c *Client) pull(channel *phx.Channel, event, kind string, payload any) error {
	ref, err := channel.SendWithRef(event, payload, func(ref string) {
		now := time.Now()
		c.mu.Lock()
		c.prunePullRefLocked(now)
		c.pullRef[ref] = pullRefEntry{kind: kind, at: now}
		c.mu.Unlock()
	})
	if err != nil {
		c.mu.Lock()
		delete(c.pullRef, ref)
		c.mu.Unlock()
		return err
	}
	return nil
}

func (c *Client) prunePullRefLocked(now time.Time) {
	ttl := 2 * c.Heartbeat
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	for ref, entry := range c.pullRef {
		if now.Sub(entry.at) > ttl {
			delete(c.pullRef, ref)
		}
	}
}

// PullEventsNow pushes a synchronous `pull_events` frame over the live channel and
// applies Control's authoritative repeatable-read response (`redaction_version`,
// `room_seq`, and any new events/tombstones) before returning (P1-06).
func (c *Client) PullEventsNow(ctx context.Context) (int64, error) {
	cursor, version := int64(0), int64(0)
	if c.Relay != nil {
		cursor, version = c.Relay.Cursor(), c.Relay.RedactionVersion()
	}
	channel := c.currentChannel()
	if channel == nil {
		return 0, errors.New("workroom socket is not connected")
	}
	resp, err := channel.Push(ctx, "pull_events", map[string]any{
		"after_seq":         cursor,
		"redaction_version": version,
	})
	if err != nil {
		return 0, err
	}
	if c.Relay != nil {
		if err := c.Relay.ApplyPull(ctx, resp); err != nil {
			return 0, err
		}
		return c.Relay.RedactionVersion(), nil
	}
	return version, nil
}

// AckCommand pushes a correlated durable command acknowledgement and waits for the server reply (P1-07).
func (c *Client) AckCommand(ctx context.Context, command Command) error {
	return c.AckCommandOutcome(ctx, command, "")
}

// AckCommandOutcome sends a correlated `run:command_ack` with optional terminal outcome (`applied`/`rejected`/`unknown`).
func (c *Client) AckCommandOutcome(ctx context.Context, command Command, outcome string) error {
	return c.AckCommandOutcomeForTurn(ctx, command, outcome, "")
}

// AckCommandOutcomeForTurn sends a correlated `run:command_ack` carrying the settled
// outcome and daemon-verified `turn_id` for abort/approve_tool settlement (P1-03, P1-07).
// Steer delivery acknowledgements pass an empty outcome (never settling steer over WS).
func (c *Client) AckCommandOutcomeForTurn(ctx context.Context, command Command, outcome, turnID string) error {
	payload := map[string]any{
		"run_id":      command.RunID,
		"command_seq": command.CommandSeq,
		"command_id":  command.ID,
	}
	if c.RunFence == nil {
		return fmt.Errorf("workroom: run:command_ack for run %s requires RunFence lookup", command.RunID)
	}
	claimID, generation, runtimeEpoch, ok := c.RunFence(command.RunID)
	if !ok || claimID == "" {
		return fmt.Errorf("workroom: missing run fence for run %s", command.RunID)
	}
	payload["claim_id"] = claimID
	payload["generation"] = generation
	payload["runtime_epoch"] = runtimeEpoch
	if outcome != "" {
		payload["outcome"] = outcome
	}
	if turnID != "" {
		payload["turn_id"] = turnID
	}
	response, err := c.pushAndWait(ctx, "run:command_ack", payload)
	if err != nil {
		return err
	}
	return validateCommandAckReply(response, command.ID)
}

func validateCommandAckReply(response json.RawMessage, expectedCommandID string) error {
	trimmed := bytes.TrimSpace(response)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("{}")) {
		return nil
	}
	value, err := contracts.DecodeWireValue(trimmed)
	if err != nil {
		return fmt.Errorf("workroom: decode run:command_ack reply: %w", err)
	}
	validator, err := contracts.Shared()
	if err != nil {
		return fmt.Errorf("load contract validator: %w", err)
	}
	if err := validator.Validate("workroom-command-ack-reply", value); err != nil {
		return fmt.Errorf("validate run:command_ack reply: %w", err)
	}
	var reply struct {
		Accepted  bool   `json:"accepted"`
		CommandID string `json:"command_id"`
	}
	if err := json.Unmarshal(trimmed, &reply); err != nil {
		return fmt.Errorf("decode run:command_ack reply: %w", err)
	}
	if !reply.Accepted || reply.CommandID != expectedCommandID {
		return fmt.Errorf("run:command_ack reply for %s was not accepted (accepted=%v command_id=%q)", expectedCommandID, reply.Accepted, reply.CommandID)
	}
	return nil
}

func (c *Client) pushAndWait(ctx context.Context, event string, payload any) (json.RawMessage, error) {
	channel := c.currentChannel()
	if channel == nil {
		return nil, errors.New("workroom socket is not connected")
	}
	return channel.Push(ctx, event, payload)
}

func (c *Client) handlePulledCommands(ctx context.Context, response json.RawMessage) error {
	if c.Relay == nil {
		return nil
	}
	var pulled struct {
		Commands []json.RawMessage `json:"commands"`
	}
	if err := json.Unmarshal(response, &pulled); err != nil {
		return nil
	}
	for _, raw := range pulled.Commands {
		if err := c.enqueueCommand(ctx, raw); err != nil {
			return err
		}
	}
	return nil
}

func (c *Client) enqueueCommand(ctx context.Context, raw json.RawMessage) error {
	c.mu.Lock()
	q := c.cmdQ
	c.mu.Unlock()
	if q == nil {
		// Unit tests driving handleFrame directly without session(): execute inline only if no worker.
		if c.Relay != nil {
			return c.Relay.ApplyCommand(ctx, raw)
		}
		return nil
	}
	return q.push(raw)
}

func (c *Client) currentChannel() *phx.Channel {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.channel
}
