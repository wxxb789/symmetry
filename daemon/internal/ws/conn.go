// Package ws is a minimal RFC 6455 client for the Phoenix socket endpoint.
package ws

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	opContinuation = 0x0
	opText         = 0x1
	opBinary       = 0x2
	opClose        = 0x8
	opPing         = 0x9
	opPong         = 0xA

	maxPayload = 8 << 20
	guid       = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

	defaultWriteTimeout = 10 * time.Second
	closeWriteTimeout   = 2 * time.Second
)

// ErrClosed reports a peer close frame.
var ErrClosed = errors.New("websocket closed by peer")

// Conn is one established client websocket.
type Conn struct {
	conn         net.Conn
	reader       *bufio.Reader
	writeMu      sync.Mutex
	writeTimeout time.Duration
	closed       bool
}

// Dial opens a websocket with optional subprotocols and headers.
func Dial(ctx context.Context, rawURL string, protocols []string, headers http.Header) (*Conn, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	var secure bool
	switch parsed.Scheme {
	case "ws":
		secure = false
	case "wss":
		secure = true
	default:
		return nil, fmt.Errorf("unsupported websocket scheme %q", parsed.Scheme)
	}

	dialer := &net.Dialer{Timeout: 10 * time.Second}
	addr := dialAddress(parsed, secure)
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("dial websocket %s: %w", addr, err)
	}
	if secure {
		tlsConn := tls.Client(conn, &tls.Config{ServerName: parsed.Hostname(), MinVersion: tls.VersionTLS12})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("tls handshake: %w", err)
		}
		conn = tlsConn
	}

	key, err := websocketKey()
	if err != nil {
		_ = conn.Close()
		return nil, err
	}

	path := parsed.RequestURI()
	if path == "" {
		path = "/"
	}

	var request strings.Builder
	fmt.Fprintf(&request, "GET %s HTTP/1.1\r\n", path)
	fmt.Fprintf(&request, "Host: %s\r\n", parsed.Host)
	request.WriteString("Upgrade: websocket\r\n")
	request.WriteString("Connection: Upgrade\r\n")
	fmt.Fprintf(&request, "Sec-WebSocket-Key: %s\r\n", key)
	request.WriteString("Sec-WebSocket-Version: 13\r\n")
	if len(protocols) > 0 {
		fmt.Fprintf(&request, "Sec-WebSocket-Protocol: %s\r\n", strings.Join(protocols, ", "))
	}
	for name, values := range headers {
		for _, value := range values {
			fmt.Fprintf(&request, "%s: %s\r\n", name, value)
		}
	}
	request.WriteString("\r\n")

	if err := conn.SetDeadline(time.Now().Add(15 * time.Second)); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if _, err := io.WriteString(conn, request.String()); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("write websocket handshake: %w", err)
	}

	reader := bufio.NewReaderSize(conn, 32*1024)
	response, err := http.ReadResponse(reader, &http.Request{Method: http.MethodGet})
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("read websocket handshake: %w", err)
	}
	if response.StatusCode != http.StatusSwitchingProtocols {
		_ = response.Body.Close()
		_ = conn.Close()
		return nil, fmt.Errorf("websocket upgrade rejected with status %d", response.StatusCode)
	}
	if got := response.Header.Get("Sec-WebSocket-Accept"); got != acceptKey(key) {
		_ = conn.Close()
		return nil, errors.New("websocket accept key mismatch")
	}
	if err := conn.SetDeadline(time.Time{}); err != nil {
		_ = conn.Close()
		return nil, err
	}

	return &Conn{conn: conn, reader: reader, writeTimeout: defaultWriteTimeout}, nil
}

// WriteText writes one masked text frame.
func (c *Conn) WriteText(payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.writeFrame(opText, payload)
}

// ReadMessage reads one complete text/binary message, transparently handling ping/pong.
func (c *Conn) ReadMessage() (int, []byte, error) {
	var assembled []byte
	opcode := -1

	for {
		frameOpcode, fin, payload, err := c.readFrame()
		if err != nil {
			return 0, nil, err
		}

		switch frameOpcode {
		case opPing:
			c.writeMu.Lock()
			_ = c.writeFrame(opPong, payload)
			c.writeMu.Unlock()
			continue
		case opPong:
			continue
		case opClose:
			c.writeMu.Lock()
			_ = c.writeFrame(opClose, nil)
			c.writeMu.Unlock()
			return 0, nil, ErrClosed
		case opContinuation:
			if opcode == -1 {
				return 0, nil, errors.New("websocket continuation without initial frame")
			}
		case opText, opBinary:
			if opcode != -1 {
				return 0, nil, errors.New("websocket new message before continuation finished")
			}
			opcode = int(frameOpcode)
		default:
			return 0, nil, fmt.Errorf("unsupported websocket opcode %d", frameOpcode)
		}

		assembled = append(assembled, payload...)
		if len(assembled) > maxPayload {
			return 0, nil, errors.New("websocket message exceeds payload limit")
		}
		if fin {
			return opcode, assembled, nil
		}
	}
}

// Close sends a close frame and closes the transport.
func (c *Conn) Close() error {
	if !c.writeMu.TryLock() {
		// A frame write is in flight (possibly blocked on a half-open peer):
		// close the transport immediately so that write can never hold shutdown
		// behind the full write deadline.
		return c.conn.Close()
	}
	if !c.closed {
		c.closed = true
		timeout := c.writeTimeout
		if timeout <= 0 || timeout > closeWriteTimeout {
			timeout = closeWriteTimeout
		}
		_ = c.writeFrameWithin(opClose, nil, timeout)
	}
	c.writeMu.Unlock()
	return c.conn.Close()
}

// SetReadDeadline bounds the next read.
func (c *Conn) SetReadDeadline(deadline time.Time) error {
	return c.conn.SetReadDeadline(deadline)
}

// SetWriteTimeout bounds every subsequent frame write; a stalled peer can never
// hold the connection open past this deadline.
func (c *Conn) SetWriteTimeout(timeout time.Duration) {
	c.writeMu.Lock()
	c.writeTimeout = timeout
	c.writeMu.Unlock()
}

func (c *Conn) writeFrame(opcode byte, payload []byte) error {
	return c.writeFrameWithin(opcode, payload, c.writeTimeout)
}

func (c *Conn) writeFrameWithin(opcode byte, payload []byte, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = defaultWriteTimeout
	}
	if err := c.conn.SetWriteDeadline(time.Now().Add(timeout)); err != nil {
		return err
	}

	header := make([]byte, 0, 14)
	header = append(header, 0x80|opcode)

	length := len(payload)
	switch {
	case length <= 125:
		header = append(header, byte(length)|0x80)
	case length <= 65535:
		header = append(header, 126|0x80)
		header = binary.BigEndian.AppendUint16(header, uint16(length))
	default:
		header = append(header, 127|0x80)
		header = binary.BigEndian.AppendUint64(header, uint64(length))
	}

	mask := make([]byte, 4)
	if _, err := rand.Read(mask); err != nil {
		return err
	}
	header = append(header, mask...)

	masked := make([]byte, length)
	for index, value := range payload {
		masked[index] = value ^ mask[index%4]
	}

	if err := writeAll(c.conn, header); err != nil {
		return err
	}
	return writeAll(c.conn, masked)
}

func (c *Conn) readFrame() (opcode byte, fin bool, payload []byte, err error) {
	head := make([]byte, 2)
	if _, err = io.ReadFull(c.reader, head); err != nil {
		return 0, false, nil, err
	}

	fin = head[0]&0x80 != 0
	opcode = head[0] & 0x0F
	masked := head[1]&0x80 != 0
	length := int64(head[1] & 0x7F)

	switch length {
	case 126:
		extended := make([]byte, 2)
		if _, err = io.ReadFull(c.reader, extended); err != nil {
			return 0, false, nil, err
		}
		length = int64(binary.BigEndian.Uint16(extended))
	case 127:
		extended := make([]byte, 8)
		if _, err = io.ReadFull(c.reader, extended); err != nil {
			return 0, false, nil, err
		}
		length = int64(binary.BigEndian.Uint64(extended))
	}

	if length < 0 || length > maxPayload {
		return 0, false, nil, errors.New("websocket frame exceeds payload limit")
	}

	var mask []byte
	if masked {
		mask = make([]byte, 4)
		if _, err = io.ReadFull(c.reader, mask); err != nil {
			return 0, false, nil, err
		}
	}

	payload = make([]byte, length)
	if _, err = io.ReadFull(c.reader, payload); err != nil {
		return 0, false, nil, err
	}

	if masked {
		for index := range payload {
			payload[index] ^= mask[index%4]
		}
	}

	return opcode, fin, payload, nil
}

func websocketKey() (string, error) {
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(nonce), nil
}

func acceptKey(key string) string {
	digest := sha1.Sum([]byte(key + guid))
	return base64.StdEncoding.EncodeToString(digest[:])
}

func writeAll(writer io.Writer, data []byte) error {
	for len(data) > 0 {
		written, err := writer.Write(data)
		if err != nil {
			return err
		}
		data = data[written:]
	}
	return nil
}

// dialAddress returns the TCP address for a parsed websocket URL, supplying the scheme's
// standard port when the origin omits one so portless production origins
// (`wss://control.example.com/socket`) still dial the right service.
func dialAddress(parsed *url.URL, secure bool) string {
	port := parsed.Port()
	switch {
	case port != "":
	case secure:
		port = "443"
	default:
		port = "80"
	}
	return net.JoinHostPort(parsed.Hostname(), port)
}
