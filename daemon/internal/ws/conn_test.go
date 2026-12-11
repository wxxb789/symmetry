package ws

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDialAndTextFrameRoundTrip(t *testing.T) {
	received := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, br, err := upgrade(w, r)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer conn.Close()

		opcode, payload, err := readTestFrame(br)
		if err != nil {
			t.Errorf("read frame: %v", err)
			return
		}
		if opcode != opText {
			t.Errorf("opcode = %d, want text", opcode)
		}
		received <- string(payload)
		if err := writeTestFrame(conn, opText, []byte("echo:"+string(payload))); err != nil {
			t.Errorf("write frame: %v", err)
		}
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, err := Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/socket", []string{"phoenix", "token"}, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	if err := conn.WriteText([]byte("hello")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if got := <-received; got != "hello" {
		t.Fatalf("server received %q", got)
	}

	opcode, payload, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if opcode != opText || string(payload) != "echo:hello" {
		t.Fatalf("got opcode %d payload %q", opcode, payload)
	}
}

func TestReadMessageAnswersPing(t *testing.T) {
	pong := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, br, err := upgrade(w, r)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer conn.Close()

		if err := writeTestFrame(conn, opPing, []byte("are-you-there")); err != nil {
			t.Errorf("write ping: %v", err)
			return
		}
		if err := writeTestFrame(conn, opText, []byte("after-ping")); err != nil {
			t.Errorf("write text: %v", err)
			return
		}

		opcode, payload, err := readTestFrame(br)
		if err != nil {
			t.Errorf("read pong: %v", err)
			return
		}
		if opcode == opPong && string(payload) == "are-you-there" {
			close(pong)
		}
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	conn, err := Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/socket", nil, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	_, payload, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(payload) != "after-ping" {
		t.Fatalf("payload = %q", payload)
	}
	select {
	case <-pong:
	case <-time.After(2 * time.Second):
		t.Fatal("client did not answer ping with pong")
	}
}

func upgrade(w http.ResponseWriter, r *http.Request) (net.Conn, *bufio.Reader, error) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		http.Error(w, "not websocket", http.StatusBadRequest)
		return nil, nil, io.ErrUnexpectedEOF
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	if key == "" {
		http.Error(w, "missing key", http.StatusBadRequest)
		return nil, nil, io.ErrUnexpectedEOF
	}

	hijacker, ok := w.(http.Hijacker)
	if !ok {
		return nil, nil, io.ErrUnexpectedEOF
	}
	conn, br, err := hijacker.Hijack()
	if err != nil {
		return nil, nil, err
	}

	digest := sha1.Sum([]byte(key + guid))
	accept := base64.StdEncoding.EncodeToString(digest[:])
	_, err = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\n"+
		"Upgrade: websocket\r\n"+
		"Connection: Upgrade\r\n"+
		"Sec-WebSocket-Accept: "+accept+"\r\n\r\n")
	return conn, br.Reader, err
}

func readTestFrame(br *bufio.Reader) (byte, []byte, error) {
	head := make([]byte, 2)
	if _, err := io.ReadFull(br, head); err != nil {
		return 0, nil, err
	}
	opcode := head[0] & 0x0F
	masked := head[1]&0x80 != 0
	length := int64(head[1] & 0x7F)
	if length == 126 {
		extended := make([]byte, 2)
		if _, err := io.ReadFull(br, extended); err != nil {
			return 0, nil, err
		}
		length = int64(binary.BigEndian.Uint16(extended))
	} else if length == 127 {
		extended := make([]byte, 8)
		if _, err := io.ReadFull(br, extended); err != nil {
			return 0, nil, err
		}
		length = int64(binary.BigEndian.Uint64(extended))
	}
	var mask []byte
	if masked {
		mask = make([]byte, 4)
		if _, err := io.ReadFull(br, mask); err != nil {
			return 0, nil, err
		}
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(br, payload); err != nil {
		return 0, nil, err
	}
	if masked {
		for index := range payload {
			payload[index] ^= mask[index%4]
		}
	}
	return opcode, payload, nil
}

func writeTestFrame(conn net.Conn, opcode byte, payload []byte) error {
	header := []byte{0x80 | opcode}
	switch {
	case len(payload) <= 125:
		header = append(header, byte(len(payload)))
	case len(payload) <= 65535:
		header = append(header, 126)
		header = binary.BigEndian.AppendUint16(header, uint16(len(payload)))
	default:
		header = append(header, 127)
		header = binary.BigEndian.AppendUint64(header, uint64(len(payload)))
	}
	if _, err := conn.Write(header); err != nil {
		return err
	}
	_, err := conn.Write(payload)
	return err
}

func TestDialAddressSuppliesDefaultPorts(t *testing.T) {
	cases := []struct {
		rawURL string
		secure bool
		want   string
	}{
		{"wss://control.example.com/socket/websocket", true, "control.example.com:443"},
		{"ws://control.example.com/socket/websocket", false, "control.example.com:80"},
		{"wss://control.example.com:8443/socket/websocket", true, "control.example.com:8443"},
		{"ws://127.0.0.1:4000/socket/websocket", false, "127.0.0.1:4000"},
		{"wss://[::1]/socket/websocket", true, "[::1]:443"},
	}
	for _, tc := range cases {
		parsed, err := url.Parse(tc.rawURL)
		if err != nil {
			t.Fatalf("parse %q: %v", tc.rawURL, err)
		}
		if got := dialAddress(parsed, tc.secure); got != tc.want {
			t.Errorf("dialAddress(%q) = %q, want %q", tc.rawURL, got, tc.want)
		}
	}
}

func TestWriteDeadlineTimesOutStalledPeer(t *testing.T) {
	conn, peer := newBlockedPipeConn(50 * time.Millisecond)
	defer peer.Close()
	defer conn.Close()

	start := time.Now()
	err := conn.WriteText(make([]byte, 32))
	if err == nil {
		t.Fatal("expected stalled write to time out")
	}
	var netErr net.Error
	if !errors.As(err, &netErr) || !netErr.Timeout() {
		t.Fatalf("expected timeout error, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("write blocked for %v", elapsed)
	}
}

func TestWriteAndCloseBoundedOnStalledTCPPeer(t *testing.T) {
	server := startStalledPeerServer(t)
	conn := dialTestConn(t, server.URL)
	conn.SetWriteTimeout(50 * time.Millisecond)

	start := time.Now()
	_ = conn.WriteText(make([]byte, 8<<20))
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("write blocked for %v", elapsed)
	}

	start = time.Now()
	_ = conn.Close()
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("close blocked for %v", elapsed)
	}
}

type signalingConn struct {
	net.Conn
	once    sync.Once
	entered chan struct{}
}

func (c *signalingConn) Write(payload []byte) (int, error) {
	c.once.Do(func() { close(c.entered) })
	return c.Conn.Write(payload)
}

func TestCloseUnblocksInFlightStalledWrite(t *testing.T) {
	clientPipe, peer := net.Pipe()
	defer peer.Close()
	transport := &signalingConn{Conn: clientPipe, entered: make(chan struct{})}
	conn := &Conn{conn: transport, reader: bufio.NewReader(clientPipe), writeTimeout: 10 * time.Second}

	writeDone := make(chan error, 1)
	go func() { writeDone <- conn.WriteText(make([]byte, 64)) }()
	select {
	case <-transport.entered:
	case <-time.After(time.Second):
		t.Fatal("write did not enter the transport")
	}

	start := time.Now()
	if err := conn.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("close blocked behind in-flight write for %v", elapsed)
	}

	select {
	case err := <-writeDone:
		if err == nil {
			t.Fatal("expected the blocked write to fail after close")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("blocked write did not unblock after close")
	}
}

func newBlockedPipeConn(writeTimeout time.Duration) (*Conn, net.Conn) {
	client, peer := net.Pipe()
	return &Conn{conn: client, reader: bufio.NewReader(client), writeTimeout: writeTimeout}, peer
}

func startStalledPeerServer(t *testing.T) *httptest.Server {
	t.Helper()
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := upgrade(w, r)
		if err != nil {
			return
		}
		defer conn.Close()
		if tcp, ok := conn.(*net.TCPConn); ok {
			_ = tcp.SetReadBuffer(4096)
		}
		<-release
	}))
	t.Cleanup(func() {
		close(release)
		server.Close()
	})
	return server
}

func dialTestConn(t *testing.T, serverURL string) *Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := Dial(ctx, "ws"+strings.TrimPrefix(serverURL, "http")+"/socket", nil, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	return conn
}
