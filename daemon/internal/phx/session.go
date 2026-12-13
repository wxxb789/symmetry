package phx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// Socket is the minimal websocket surface required by a Phoenix session.
type Socket interface {
	WriteText([]byte) error
	ReadMessage() (int, []byte, error)
	Close() error
	SetReadDeadline(time.Time) error
}

// Dialer opens one websocket transport.
type Dialer func(ctx context.Context, rawURL string, protocols []string, headers http.Header) (Socket, error)

// Options configures one Phoenix socket session.
type Options struct {
	BaseURL      string
	Token        string
	RunID        string
	Dial         Dialer
	Heartbeat    time.Duration
	ReadTimeout  time.Duration
	ReplyTimeout time.Duration
	// OnHeartbeat runs after each heartbeat frame write; its error closes the session.
	OnHeartbeat func(ctx context.Context, channel *Channel) error
}

// ErrClosed reports a session closed by its owner or peer.
var ErrClosed = errors.New("phx: session closed")

// ReplyError reports a non-ok `phx_reply`.
type ReplyError struct {
	Topic    string
	Event    string
	Status   string
	Response json.RawMessage
}

func (e *ReplyError) Error() string {
	return fmt.Sprintf("phx: %s %s rejected (%s): %s", e.Topic, e.Event, e.Status, string(e.Response))
}

// ChannelError reports a channel-level `phx_error` or `phx_close`.
type ChannelError struct {
	Topic   string
	Event   string
	Payload json.RawMessage
}

func (e *ChannelError) Error() string {
	return fmt.Sprintf("phx: channel %s %s: %s", e.Topic, e.Event, string(e.Payload))
}

// Session owns one socket, its joined channels, heartbeat, and reply correlation.
type Session struct {
	options Options
	socket  Socket

	writeMu sync.Mutex
	ref     atomic.Int64

	mu       sync.Mutex
	channels map[string]*Channel
	pending  map[string]chan Reply

	done     chan struct{}
	failOnce sync.Once
	err      error

	ctx       context.Context
	startOnce sync.Once
	watchOnce sync.Once
}

// Dial opens the socket. Its read and heartbeat loops start on the first Join so
// a join frame is written before any read can observe a fake socket that
// returns EOF while idle; cancellation is monitored from the start of that
// join write so it can close a socket blocked in WriteText.
func Dial(ctx context.Context, options Options) (*Session, error) {
	if options.Dial == nil {
		return nil, errors.New("phx: a websocket dialer is required")
	}
	if options.BaseURL == "" {
		return nil, errors.New("phx: control base URL is required")
	}
	if options.Heartbeat <= 0 {
		options.Heartbeat = 30 * time.Second
	}
	if options.ReadTimeout <= 0 {
		options.ReadTimeout = 60 * time.Second
	}
	if options.ReplyTimeout <= 0 {
		options.ReplyTimeout = 10 * time.Second
	}

	rawURL, err := SocketURL(options.BaseURL, options.RunID)
	if err != nil {
		return nil, err
	}
	protocols := []string{"phoenix"}
	if options.Token != "" {
		protocols = append(protocols, AuthSubprotocol(options.Token))
	}
	socket, err := options.Dial(ctx, rawURL, protocols, nil)
	if err != nil {
		return nil, err
	}

	session := &Session{
		options:  options,
		socket:   socket,
		channels: map[string]*Channel{},
		pending:  map[string]chan Reply{},
		done:     make(chan struct{}),
		ctx:      ctx,
	}
	return session, nil
}

// Done closes when the session fails or Close is called.
func (s *Session) Done() <-chan struct{} {
	if s == nil {
		return nil
	}
	return s.done
}

// Err reports why the session stopped, or nil while it is live.
func (s *Session) Err() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// Close tears the socket down. It is idempotent.
func (s *Session) Close() error {
	if s == nil {
		return nil
	}
	s.fail(ErrClosed)
	return nil
}

// Join joins topic and returns its channel after an ok `phx_reply`.
func (s *Session) Join(ctx context.Context, topic string, payload any) (*Channel, error) {
	if topic == "" {
		return nil, errors.New("phx: join topic is required")
	}
	channel := &Channel{session: s, topic: topic, frames: make(chan Frame, 1)}
	ref := s.nextRef()
	channel.joinRef = ref

	s.mu.Lock()
	if s.stopped() {
		s.mu.Unlock()
		return nil, s.closedErr()
	}
	if _, joined := s.channels[topic]; joined {
		s.mu.Unlock()
		return nil, fmt.Errorf("phx: topic %s is already joined", topic)
	}
	s.channels[topic] = channel
	s.mu.Unlock()

	// Monitor cancellation before the first blocking socket write: a half-open
	// socket can block WriteText past the caller's stop window, and only
	// fail/Close can interrupt it.
	s.watch()
	replyCh, err := s.writeRequest(ref, ref, topic, eventJoin, payload)
	if err != nil {
		s.removeChannel(topic, channel)
		return nil, err
	}
	s.start()
	response, err := s.awaitReply(ctx, ref, topic, eventJoin, replyCh)
	if err != nil {
		s.removeChannel(topic, channel)
		return nil, err
	}
	channel.joinReply = response
	channel.joined.Store(true)
	return channel, nil
}

func (s *Session) removeChannel(topic string, channel *Channel) {
	s.mu.Lock()
	if s.channels[topic] == channel {
		delete(s.channels, topic)
	}
	s.mu.Unlock()
}

// Channel is one joined Phoenix topic.
type Channel struct {
	session   *Session
	topic     string
	joinRef   string
	joined    atomic.Bool
	joinReply json.RawMessage
	frames    chan Frame
}

// Topic returns the joined topic.
func (c *Channel) Topic() string { return c.topic }

// JoinRef returns the ref used by the successful join.
func (c *Channel) JoinRef() string { return c.joinRef }

// JoinReply returns the payload of the successful join reply.
func (c *Channel) JoinReply() json.RawMessage { return c.joinReply }

// Frames delivers every non-reply frame addressed to the topic.
func (c *Channel) Frames() <-chan Frame { return c.frames }

// Push writes one event and waits for its correlated reply.
func (c *Channel) Push(ctx context.Context, event string, payload any) (json.RawMessage, error) {
	if c == nil || c.session == nil {
		return nil, errors.New("phx: channel is not joined")
	}
	if !c.joined.Load() {
		return nil, errors.New("phx: channel is not joined")
	}
	if !c.session.isLive(ctx) {
		return nil, c.session.closedErr()
	}
	return c.session.request(ctx, c.joinRef, c.session.nextRef(), c.topic, event, payload)
}

// Send writes one event without waiting for a reply and returns its ref.
func (c *Channel) Send(event string, payload any) (string, error) {
	return c.SendWithRef(event, payload, nil)
}

// SendWithRef writes one event and invokes onRef with its ref before the frame
// reaches the socket, so a caller can register reply routing without a race.
func (c *Channel) SendWithRef(event string, payload any, onRef func(ref string)) (string, error) {
	if c == nil || c.session == nil {
		return "", errors.New("phx: channel is not joined")
	}
	if !c.joined.Load() {
		return "", errors.New("phx: channel is not joined")
	}
	if c.session.stopped() {
		return "", c.session.closedErr()
	}
	ref := c.session.nextRef()
	if onRef != nil {
		onRef(ref)
	}
	raw, err := Encode(c.joinRef, ref, c.topic, event, payload)
	if err != nil {
		return ref, err
	}
	if err := c.session.writeRaw(raw); err != nil {
		return ref, err
	}
	return ref, nil
}

func (s *Session) request(ctx context.Context, joinRef, ref, topic, event string, payload any) (json.RawMessage, error) {
	replyCh, err := s.writeRequest(joinRef, ref, topic, event, payload)
	if err != nil {
		return nil, err
	}
	return s.awaitReply(ctx, ref, topic, event, replyCh)
}

func (s *Session) writeRequest(joinRef, ref, topic, event string, payload any) (chan Reply, error) {
	replyCh := make(chan Reply, 1)
	s.mu.Lock()
	s.pending[ref] = replyCh
	s.mu.Unlock()

	cleanup := func() {
		s.mu.Lock()
		delete(s.pending, ref)
		s.mu.Unlock()
	}

	raw, err := Encode(joinRef, ref, topic, event, payload)
	if err != nil {
		cleanup()
		return nil, err
	}
	if err := s.writeRaw(raw); err != nil {
		cleanup()
		return nil, err
	}
	return replyCh, nil
}

func (s *Session) awaitReply(ctx context.Context, ref, topic, event string, replyCh chan Reply) (json.RawMessage, error) {
	cleanup := func() {
		s.mu.Lock()
		delete(s.pending, ref)
		s.mu.Unlock()
	}
	timer := time.NewTimer(s.options.ReplyTimeout)
	defer timer.Stop()
	select {
	case reply := <-replyCh:
		if reply.Status != "ok" {
			return nil, &ReplyError{Topic: topic, Event: event, Status: reply.Status, Response: reply.Response}
		}
		return reply.Response, nil
	case <-timer.C:
		cleanup()
		return nil, fmt.Errorf("phx: %s %s reply timed out after %s", topic, event, s.options.ReplyTimeout)
	case <-ctx.Done():
		cleanup()
		return nil, ctx.Err()
	case <-s.done:
		cleanup()
		return nil, s.Err()
	}
}

func (s *Session) start() {
	s.startOnce.Do(func() {
		s.watch()
		go s.readLoop(s.ctx)
		go s.heartbeatLoop(s.ctx)
	})
}

// watch starts the context monitor once. Join starts it before the initial
// socket write so cancellation can close a socket blocked in WriteText.
func (s *Session) watch() {
	s.watchOnce.Do(func() { go s.watchContext(s.ctx) })
}

func (s *Session) readLoop(ctx context.Context) {
	readTimeout := s.options.ReadTimeout
	for {
		if !s.isLive(ctx) {
			return
		}
		_ = s.socket.SetReadDeadline(time.Now().Add(readTimeout))
		_, raw, err := s.socket.ReadMessage()
		if err != nil {
			s.fail(err)
			return
		}
		frame, err := Decode(raw)
		if err != nil {
			s.fail(err)
			return
		}
		if frame.Event == eventReply && s.resolve(frame) {
			continue
		}
		switch frame.Event {
		case eventError, eventClose:
			s.fail(&ChannelError{Topic: frame.Topic, Event: frame.Event, Payload: frame.Payload})
			return
		}
		s.deliver(ctx, frame)
	}
}

func (s *Session) resolve(frame Frame) bool {
	s.mu.Lock()
	replyCh, ok := s.pending[frame.Ref]
	if ok {
		delete(s.pending, frame.Ref)
	}
	s.mu.Unlock()
	if !ok {
		return false
	}
	reply, err := frame.Reply()
	if err != nil {
		reply = Reply{Status: "error", Response: json.RawMessage(strconv.Quote(err.Error()))}
	}
	select {
	case replyCh <- reply:
	default:
	}
	return true
}

func (s *Session) deliver(ctx context.Context, frame Frame) {
	s.mu.Lock()
	channel := s.channels[frame.Topic]
	s.mu.Unlock()
	if channel == nil {
		return
	}
	select {
	case channel.frames <- frame:
	case <-ctx.Done():
	case <-s.done:
	}
}

func (s *Session) heartbeatLoop(ctx context.Context) {
	ticker := time.NewTicker(s.options.Heartbeat)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.done:
			return
		case <-ticker.C:
		}
		channels := s.joinedChannels()
		if len(channels) == 0 {
			continue
		}
		raw, err := Encode("", s.nextRef(), TopicPhoenix, eventHeartbeat, map[string]any{})
		if err != nil {
			s.fail(err)
			return
		}
		if err := s.writeRaw(raw); err != nil {
			s.fail(err)
			return
		}
		if s.options.OnHeartbeat == nil {
			continue
		}
		for _, channel := range channels {
			if err := s.options.OnHeartbeat(ctx, channel); err != nil {
				s.fail(err)
				return
			}
		}
	}
}

func (s *Session) joinedChannels() []*Channel {
	s.mu.Lock()
	defer s.mu.Unlock()
	channels := make([]*Channel, 0, len(s.channels))
	for _, channel := range s.channels {
		if channel.joined.Load() {
			channels = append(channels, channel)
		}
	}
	return channels
}

func (s *Session) watchContext(ctx context.Context) {
	select {
	case <-ctx.Done():
		s.fail(ctx.Err())
	case <-s.done:
	}
}

func (s *Session) isLive(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		s.fail(ctx.Err())
		return false
	case <-s.done:
		return false
	default:
		return true
	}
}

// stopped reports a session whose socket has already been torn down.
func (s *Session) stopped() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

// closedErr returns the session's terminal cause, or ErrClosed while the
// failure is still being published.
func (s *Session) closedErr() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	return ErrClosed
}

func (s *Session) writeRaw(raw []byte) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.socket.WriteText(raw)
}

func (s *Session) nextRef() string {
	return strconv.FormatInt(s.ref.Add(1), 10)
}

func (s *Session) fail(err error) {
	if err == nil {
		err = ErrClosed
	}
	s.failOnce.Do(func() {
		s.mu.Lock()
		s.err = err
		s.mu.Unlock()
		close(s.done)
		_ = s.socket.Close()
	})
}
