// Package phx owns the daemon's Phoenix V2 channel transport.
package phx

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/contracts"
)

const (
	// VSN is the Phoenix V2 serializer version carried on the socket query string.
	VSN = "2.0.0"
	// AuthSubprotocolPrefix is the Phoenix bearer subprotocol prefix.
	AuthSubprotocolPrefix = "base64url.bearer.phx."
	// TopicPhoenix routes heartbeat frames.
	TopicPhoenix = "phoenix"

	eventJoin      = "phx_join"
	eventReply     = "phx_reply"
	eventError     = "phx_error"
	eventClose     = "phx_close"
	eventHeartbeat = "heartbeat"
)

// ErrMalformedFrame reports a websocket message that is not a Phoenix V2 frame tuple.
var ErrMalformedFrame = errors.New("phx: malformed frame")

// Frame is one decoded Phoenix V2 `[join_ref, ref, topic, event, payload]` message.
type Frame struct {
	JoinRef string
	Ref     string
	Topic   string
	Event   string
	Payload json.RawMessage
}

// Decode strictly scans and decodes one Phoenix V2 frame.
func Decode(raw []byte) (Frame, error) {
	if failure := contracts.ScanWireJSON(raw); failure != nil {
		return Frame{}, fmt.Errorf("phx: scan frame: %w", failure)
	}
	var tuple []json.RawMessage
	if err := json.Unmarshal(raw, &tuple); err != nil {
		return Frame{}, fmt.Errorf("phx: decode frame: %w", err)
	}
	if len(tuple) < 4 {
		return Frame{}, fmt.Errorf("%w: %d-element tuple", ErrMalformedFrame, len(tuple))
	}
	frame := Frame{Payload: json.RawMessage("null")}
	for index, target := range []*string{&frame.JoinRef, &frame.Ref, &frame.Topic, &frame.Event} {
		if string(tuple[index]) == "null" {
			continue
		}
		if err := json.Unmarshal(tuple[index], target); err != nil {
			return Frame{}, fmt.Errorf("%w: tuple[%d]: %v", ErrMalformedFrame, index, err)
		}
	}
	if len(tuple) >= 5 {
		frame.Payload = tuple[4]
	}
	return frame, nil
}

// Encode builds one Phoenix V2 frame. An empty joinRef serializes as JSON null.
func Encode(joinRef, ref, topic, event string, payload any) ([]byte, error) {
	var join any
	if joinRef != "" {
		join = joinRef
	}
	return json.Marshal([]any{join, ref, topic, event, payload})
}

// Reply is the body of a `phx_reply` event.
type Reply struct {
	Status   string          `json:"status"`
	Response json.RawMessage `json:"response"`
}

// IsReply reports a `phx_reply` frame.
func (f Frame) IsReply() bool { return f.Event == eventReply }

// IsChannelClose reports a `phx_error` or `phx_close` frame.
func (f Frame) IsChannelClose() bool { return f.Event == eventError || f.Event == eventClose }

// Reply decodes a `phx_reply` frame body.
func (f Frame) Reply() (Reply, error) {
	if f.Event != eventReply {
		return Reply{}, fmt.Errorf("%w: event %q is not a reply", ErrMalformedFrame, f.Event)
	}
	var reply Reply
	if err := json.Unmarshal(f.Payload, &reply); err != nil {
		return Reply{}, fmt.Errorf("phx: decode reply: %w", err)
	}
	return reply, nil
}

// AuthSubprotocol encodes a bearer token into Phoenix's auth subprotocol.
func AuthSubprotocol(token string) string {
	return AuthSubprotocolPrefix + base64.RawURLEncoding.EncodeToString([]byte(token))
}

// SocketURL derives the Phoenix socket endpoint for a control base URL.
func SocketURL(baseURL, runID string) (string, error) {
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return "", fmt.Errorf("phx: parse control URL: %w", err)
	}
	switch parsed.Scheme {
	case "https":
		parsed.Scheme = "wss"
	case "http":
		parsed.Scheme = "ws"
	case "ws", "wss":
	default:
		return "", fmt.Errorf("phx: unsupported socket scheme %q", parsed.Scheme)
	}
	// `http` has already been rewritten to `ws`, so this single check covers
	// both plaintext control base URLs and an explicit plaintext socket URL.
	if parsed.Scheme == "ws" && !isLoopback(parsed.Hostname()) {
		return "", errors.New("phx: socket URL must use wss outside loopback development")
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/") + "/socket/websocket"
	query := parsed.Query()
	query.Set("vsn", VSN)
	if runID != "" {
		query.Set("run_id", runID)
	}
	parsed.RawQuery = query.Encode()
	return parsed.String(), nil
}

// isLoopback matches the control client's loopback policy: the literal
// `localhost` in any case, or any loopback IP literal.
func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
