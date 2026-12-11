package workroom

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/contracts"
)

// FleetClient maintains a persistent Phoenix Channel join on `fleet:<team_id>`
// authenticated with the enrolled `:instance_token` so Control's Phoenix Presence
// tracker observes real live daemon connectivity (P2-05).
type FleetClient struct {
	BaseURL     string
	Token       string
	TeamID      string
	Dial        Dialer
	Heartbeat   time.Duration
	MinBackoff  time.Duration
	MaxBackoff  time.Duration
	ReadTimeout time.Duration
	// HealthyResetAfter is the minimum joined time before a disconnect resets
	// reconnect backoff to MinBackoff; shorter sessions keep backing off.
	HealthyResetAfter time.Duration

	ref      atomic.Int64
	writeMu  sync.Mutex
	joinedAt atomic.Pointer[time.Time]

	joinReadyOnce sync.Once
	joinReadyCh   chan struct{}
}

// NewFleetClient constructs a Phoenix Presence client for `fleet:<teamID>`.
func NewFleetClient(baseURL, token, teamID string, dial Dialer) *FleetClient {
	return &FleetClient{
		BaseURL:           baseURL,
		Token:             token,
		TeamID:            teamID,
		Dial:              dial,
		Heartbeat:         25 * time.Second,
		MinBackoff:        500 * time.Millisecond,
		MaxBackoff:        15 * time.Second,
		ReadTimeout:       75 * time.Second,
		HealthyResetAfter: defaultHealthyResetAfter,
		joinReadyCh:       make(chan struct{}),
	}
}

// WaitInitialJoin blocks until the initial `fleet:<team_id>` `phx_join` reply
// succeeds or ctx expires.
func (f *FleetClient) WaitInitialJoin(ctx context.Context) error {
	if f.joinReadyCh == nil {
		return nil
	}
	select {
	case <-f.joinReadyCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *FleetClient) signalJoinReady() {
	if f.joinReadyCh == nil {
		return
	}
	f.joinReadyOnce.Do(func() {
		close(f.joinReadyCh)
	})
}

func (f *FleetClient) markJoined() {
	now := time.Now()
	f.joinedAt.Store(&now)
	f.signalJoinReady()
}

// Run keeps `fleet:<team_id>` joined with exponential backoff until ctx is canceled.
func (f *FleetClient) Run(ctx context.Context) error {
	if strings.TrimSpace(f.TeamID) == "" {
		return errors.New("fleet presence client requires team_id")
	}
	if f.Dial == nil {
		return errors.New("fleet presence client requires a websocket dialer")
	}
	minBackoff, maxBackoff := normalizeBackoff(f.MinBackoff, f.MaxBackoff, 500*time.Millisecond, 15*time.Second)
	healthyAfter := f.HealthyResetAfter
	if healthyAfter <= 0 {
		healthyAfter = defaultHealthyResetAfter
	}
	backoff := minBackoff

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		_ = f.session(ctx)
		joinedAt := f.joinedAt.Swap(nil)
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

func (f *FleetClient) session(ctx context.Context) error {
	f.joinedAt.Store(nil)
	protocols := []string{"phoenix"}
	if f.Token != "" {
		protocols = append(protocols, AuthSubprotocol(f.Token))
	}
	socket, err := f.Dial(ctx, f.socketURL(), protocols, nil)
	if err != nil {
		return err
	}
	var closeOnce sync.Once
	closeSocket := func() {
		closeOnce.Do(func() {
			_ = socket.Close()
		})
	}

	sessionDone := make(chan struct{})
	heartbeatErr := make(chan error, 1)
	var wg sync.WaitGroup
	defer func() {
		close(sessionDone)
		closeSocket()
		wg.Wait()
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

	joinRef := f.nextRef()
	topic := "fleet:" + f.TeamID
	joinFrame, err := json.Marshal([]any{joinRef, joinRef, topic, "phx_join", map[string]any{}})
	if err != nil {
		return err
	}
	if err := f.writeRaw(socket, joinFrame); err != nil {
		return err
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := f.heartbeat(ctx, sessionDone, socket); err != nil {
			select {
			case heartbeatErr <- err:
			default:
			}
			closeSocket()
		}
	}()

	readTimeout := f.ReadTimeout
	if readTimeout <= 0 {
		readTimeout = 75 * time.Second
	}
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		_ = socket.SetReadDeadline(time.Now().Add(readTimeout))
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
		if err := f.handleFrame(joinRef, topic, payload); err != nil {
			return err
		}
	}
}

func (f *FleetClient) handleFrame(joinRef, expectedTopic string, payload []byte) error {
	if err := contracts.ScanWireJSON(payload); err != nil {
		return fmt.Errorf("scan fleet phoenix frame: %w", err)
	}
	var frame []json.RawMessage
	if err := json.Unmarshal(payload, &frame); err != nil {
		return fmt.Errorf("decode fleet phoenix frame: %w", err)
	}
	if len(frame) < 4 {
		return nil
	}
	var topic, event string
	if err := json.Unmarshal(frame[2], &topic); err != nil {
		return nil
	}
	if err := json.Unmarshal(frame[3], &event); err != nil {
		return fmt.Errorf("decode fleet phoenix event: %w", err)
	}
	var body json.RawMessage
	if len(frame) >= 5 {
		body = frame[4]
	}
	switch event {
	case "phx_reply":
		var ref string
		_ = json.Unmarshal(frame[1], &ref)
		if ref == joinRef && topic == expectedTopic {
			var reply struct {
				Status   string          `json:"status"`
				Response json.RawMessage `json:"response"`
			}
			if err := json.Unmarshal(body, &reply); err != nil {
				return fmt.Errorf("decode fleet join reply: %w", err)
			}
			if reply.Status != "ok" {
				return fmt.Errorf("fleet join rejected: %s", string(reply.Response))
			}
			f.markJoined()
		}
		return nil
	case "phx_error", "phx_close":
		if topic == expectedTopic {
			return fmt.Errorf("fleet channel %s", event)
		}
		return nil
	default:
		return nil
	}
}

func (f *FleetClient) heartbeat(ctx context.Context, stop <-chan struct{}, socket Socket) error {
	hb := f.Heartbeat
	if hb <= 0 {
		hb = 25 * time.Second
	}
	ticker := time.NewTicker(hb)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-stop:
			return nil
		case <-ticker.C:
			frame, err := json.Marshal([]any{nil, f.nextRef(), "phoenix", "heartbeat", map[string]any{}})
			if err != nil {
				return err
			}
			if err := f.writeRaw(socket, frame); err != nil {
				return err
			}
		}
	}
}

func (f *FleetClient) writeRaw(socket Socket, frame []byte) error {
	f.writeMu.Lock()
	defer f.writeMu.Unlock()
	return socket.WriteText(frame)
}

func (f *FleetClient) nextRef() string {
	return strconv.FormatInt(f.ref.Add(1), 10)
}

func (f *FleetClient) socketURL() string {
	parsed, err := url.Parse(f.BaseURL)
	if err != nil {
		return f.BaseURL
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
	parsed.RawQuery = query.Encode()
	return parsed.String()
}
