package workroom

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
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
	// HealthyResetAfter is the minimum joined time before a disconnect resets
	// reconnect backoff to MinBackoff; shorter sessions keep backing off.
	HealthyResetAfter time.Duration

	mu       sync.Mutex
	socket   Socket
	joinRef  string
	pending  map[string]chan replyResult
	pullRef  map[string]pullRefEntry
	ref      atomic.Int64
	cmdQ     *commandQueue
	writeMu  sync.Mutex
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

type replyResult struct {
	Status   string
	Response json.RawMessage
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
		pending:           map[string]chan replyResult{},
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
	minBackoff, maxBackoff := normalizeBackoff(c.MinBackoff, c.MaxBackoff, 200*time.Millisecond, 5*time.Second)
	healthyAfter := c.HealthyResetAfter
	if healthyAfter <= 0 {
		healthyAfter = defaultHealthyResetAfter
	}
	backoff := minBackoff
	for {
		_ = c.session(ctx)
		joinedAt := c.joinedAt.Swap(nil)
		if ctx.Err() != nil {
			return ctx.Err()
		}

		delay := backoff
		if joinedAt != nil && time.Since(*joinedAt) >= healthyAfter {
			delay = minBackoff
			backoff = minBackoff
		} else {
			backoff = nextBackoff(backoff, minBackoff, maxBackoff)
		}

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func normalizeBackoff(min, max, defaultMin, defaultMax time.Duration) (time.Duration, time.Duration) {
	if min <= 0 {
		min = defaultMin
	}
	if max < min {
		max = defaultMax
		if max < min {
			max = min
		}
	}
	return min, max
}

func nextBackoff(current, min, max time.Duration) time.Duration {
	next := current * 2
	if next > max {
		return max
	}
	if next < min {
		return min
	}
	return next
}

func (c *Client) session(ctx context.Context) error {
	c.joinedAt.Store(nil)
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
	var closeOnce sync.Once
	closeSocket := func() {
		closeOnce.Do(func() {
			_ = socket.Close()
		})
	}

	c.mu.Lock()
	c.socket = socket
	c.joinRef = c.nextRef()
	c.pending = map[string]chan replyResult{}
	c.pullRef = map[string]pullRefEntry{}
	cmdQ := newCommandQueue()
	c.cmdQ = cmdQ
	joinRef := c.joinRef
	c.mu.Unlock()

	// P1-07: Execute supervisory commands on a dedicated worker goroutine draining an
	// in-memory queue so the single socket read loop NEVER blocks on backlog
	// (>128 commands) while awaiting correlated `phx_reply` ACKs!
	sessionCtx, cancelSession := context.WithCancel(ctx)
	sessionDone := make(chan struct{})
	heartbeatErr := make(chan error, 1)
	var wg sync.WaitGroup
	defer func() {
		cancelSession()
		close(sessionDone)
		closeSocket()
		cmdQ.close()
		c.mu.Lock()
		c.socket = nil
		c.cmdQ = nil
		for ref, ch := range c.pending {
			close(ch)
			delete(c.pending, ref)
		}
		c.mu.Unlock()
		wg.Wait()
		c.mu.Lock()
		c.pullRef = map[string]pullRefEntry{}
		c.mu.Unlock()
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		select {
		case <-ctx.Done():
			closeSocket()
		case <-sessionDone:
		}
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
				if err := c.pull(socket, "pull_commands", "commands", map[string]any{}); err == nil {
					cmdQ.clearDeferred()
				}
			}
		}
	}()

	if err := c.writeFrame(joinRef, joinRef, "phx_join", map[string]any{
		"after_seq":         cursor,
		"redaction_version": version,
	}); err != nil {
		return err
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := c.heartbeat(sessionCtx, socket); err != nil {
			select {
			case heartbeatErr <- err:
			default:
			}
			closeSocket()
		}
	}()

	for {
		_ = socket.SetReadDeadline(time.Now().Add(c.ReadTimeout))
		_, payload, err := socket.ReadMessage()
		if err != nil {
			select {
			case hbErr := <-heartbeatErr:
				return hbErr
			default:
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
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
		// P1-06: On live redaction_applied / quarantined_tombstone, purge any queued
		// unexecuted commands referencing the redacted seq/event before worker executes them!
		c.maybePurgeFromRoomEvent(body)
		return c.Relay.ApplyRoomEvent(ctx, body)
	case "run:token_delta":
		err := c.Relay.ApplyChunk(ctx, body)
		if errors.Is(err, ErrInactiveTurn) {
			return nil
		}
		return err
	case "run:turn_started":
		return c.Relay.TurnStarted(ctx, body)
	case "run:turn_ended":
		return c.Relay.TurnEnded(ctx, body)
	case "run:command":
		// P2-06: Strictly validate every live run:command frame before enqueuing.
		if _, err := decodeCommand(body); err != nil {
			return err
		}
		return c.enqueueCommand(ctx, body)
	case "room:diff_updated":
		return decodeDiffUpdated(body)
	default:
		return nil
	}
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
		pullEntry, isPull := c.pullRef[ref]
		if isPull {
			delete(c.pullRef, ref)
		}
		c.mu.Unlock()
		if ok {
			ch <- replyResult{Status: reply.Status, Response: reply.Response}
			return nil
		}
		if reply.Status == "ok" && len(reply.Response) > 0 {
			if isPull && pullEntry.kind == "events" {
				// P2-02 & P1-06: Apply authoritative timeline catch-up pull response without regressing newer live state.
				if c.Relay != nil {
					if err := c.Relay.ApplyPull(ctx, reply.Response); err != nil {
						return err
					}
				}
				return nil
			}
			if err := c.handlePulledCommands(ctx, reply.Response); err != nil {
				return err
			}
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
		c.markJoined()
		return nil
	}
	if err := c.Relay.ApplyJoin(ctx, reply.Response); err != nil {
		return err
	}
	c.markJoined()
	return nil
}

func (c *Client) heartbeat(ctx context.Context, socket Socket) error {
	ticker := time.NewTicker(c.Heartbeat)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			ref := c.nextRef()
			frame, err := json.Marshal([]any{nil, ref, "phoenix", "heartbeat", map[string]any{}})
			if err != nil {
				return err
			}
			if err := c.writeRaw(socket, frame); err != nil {
				return err
			}
			// Authoritative command pull on heartbeat so missed post-commit commands
			// are recovered promptly without waiting for a reconnect (P1-07).
			if err := c.pull(socket, "pull_commands", "commands", map[string]any{}); err != nil {
				return err
			}

			// P2-02: Authoritative timeline catch-up pull on heartbeat to heal a lost final
			// broadcast even when no subsequent room event ever arrives.
			if c.Relay != nil {
				if err := c.pull(socket, "pull_events", "events", map[string]any{
					"after_seq":         c.Relay.Cursor(),
					"redaction_version": c.Relay.RedactionVersion(),
				}); err != nil {
					return err
				}
			}
		}
	}
}

func (c *Client) pull(socket Socket, event, kind string, payload any) error {
	ref := c.nextRef()
	frame, err := json.Marshal([]any{c.currentJoinRef(), ref, "workroom:" + c.WorkroomID, event, payload})
	if err != nil {
		return err
	}
	now := time.Now()
	c.mu.Lock()
	if c.pullRef != nil {
		c.prunePullRefLocked(now)
		c.pullRef[ref] = pullRefEntry{kind: kind, at: now}
	}
	c.mu.Unlock()
	if err := c.writeRaw(socket, frame); err != nil {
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
// `cut_seq`, and any new events/tombstones) before returning (P1-06).
func (c *Client) PullEventsNow(ctx context.Context) (int64, error) {
	cursor, version := int64(0), int64(0)
	if c.Relay != nil {
		cursor, version = c.Relay.Cursor(), c.Relay.RedactionVersion()
	}
	resp, err := c.pushAndWait(ctx, "pull_events", map[string]any{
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
