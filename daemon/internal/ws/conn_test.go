package ws

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// clientFrame is one frame as the server sees it on the wire.
type clientFrame struct {
	opcode     byte
	lengthCode byte
	masked     bool
	payload    []byte
}

func readClientFrame(reader io.Reader) (clientFrame, error) {
	var head [2]byte
	if _, err := io.ReadFull(reader, head[:]); err != nil {
		return clientFrame{}, err
	}
	frame := clientFrame{opcode: head[0] & 0x0F, masked: head[1]&0x80 != 0, lengthCode: head[1] & 0x7F}
	length := uint64(frame.lengthCode)
	var extended [8]byte
	switch frame.lengthCode {
	case 126:
		if _, err := io.ReadFull(reader, extended[:2]); err != nil {
			return frame, err
		}
		length = uint64(binary.BigEndian.Uint16(extended[:2]))
	case 127:
		if _, err := io.ReadFull(reader, extended[:]); err != nil {
			return frame, err
		}
		length = binary.BigEndian.Uint64(extended[:])
	}
	var mask [4]byte
	if frame.masked {
		if _, err := io.ReadFull(reader, mask[:]); err != nil {
			return frame, err
		}
	}
	frame.payload = make([]byte, length)
	if _, err := io.ReadFull(reader, frame.payload); err != nil {
		return frame, err
	}
	for index := range frame.payload {
		frame.payload[index] ^= mask[index%4]
	}
	return frame, nil
}

// serverFrame encodes one unmasked, final frame.
func serverFrame(opcode byte, payload []byte) []byte {
	frame := []byte{0x80 | opcode}
	switch length := len(payload); {
	case length <= 125:
		frame = append(frame, byte(length))
	case length <= 65535:
		frame = binary.BigEndian.AppendUint16(append(frame, 126), uint16(length))
	default:
		frame = binary.BigEndian.AppendUint64(append(frame, 127), uint64(length))
	}
	return append(frame, payload...)
}

// pipeConn returns a client Conn and the server end of its transport.
func pipeConn(t *testing.T) (*Conn, net.Conn) {
	t.Helper()
	client, server := net.Pipe()
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})
	return &Conn{conn: client, reader: bufio.NewReader(client), writeTimeout: defaultWriteTimeout}, server
}

func TestDialUpgradesAndExchangesMaskedTextFrames(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		digest := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		conn, buffered, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
			"Sec-WebSocket-Accept: "+base64.StdEncoding.EncodeToString(digest[:])+"\r\n\r\n")
		frame, err := readClientFrame(buffered)
		if err != nil || !frame.masked || frame.opcode != opText {
			return
		}
		reply := r.Header.Get("Sec-WebSocket-Protocol") + "|" + r.Header.Get("X-Test") + "|" + string(frame.payload)
		_, _ = conn.Write(serverFrame(opText, []byte(reply)))
	}))
	defer server.Close()

	conn, err := Dial(context.Background(), "ws"+strings.TrimPrefix(server.URL, "http"),
		[]string{"phoenix", "auth"}, http.Header{"X-Test": {"yes"}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// The only bound on a stalled peer in production.
	if conn.writeTimeout != defaultWriteTimeout {
		t.Fatalf("write timeout = %s, want %s", conn.writeTimeout, defaultWriteTimeout)
	}
	if err := conn.WriteText([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	opcode, payload, err := conn.ReadMessage()
	if err != nil || opcode != opText || string(payload) != "phoenix, auth|yes|hello" {
		t.Fatalf("read = %d %q %v", opcode, payload, err)
	}
}

func TestPayloadLengthEncodings(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		length int
		code   byte
	}{
		"7-bit":  {125, 125},
		"16-bit": {126, 126},
		"64-bit": {65536, 127},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			conn, server := pipeConn(t)
			payload := bytes.Repeat([]byte("abc"), test.length)[:test.length]
			written := make(chan error, 1)
			go func() { written <- conn.WriteText(payload) }()
			frame, err := readClientFrame(server)
			if err != nil {
				t.Fatal(err)
			}
			if err := <-written; err != nil {
				t.Fatal(err)
			}
			if !frame.masked || frame.lengthCode != test.code || !bytes.Equal(frame.payload, payload) {
				t.Fatalf("sent masked=%v code=%d length=%d", frame.masked, frame.lengthCode, len(frame.payload))
			}
			go func() { _, _ = server.Write(serverFrame(opText, payload)) }()
			if _, received, err := conn.ReadMessage(); err != nil || !bytes.Equal(received, payload) {
				t.Fatalf("received %d bytes, err %v", len(received), err)
			}
		})
	}
}

func TestReadMessageAnswersPingsAndReturnsTheNextMessage(t *testing.T) {
	t.Parallel()
	conn, server := pipeConn(t)
	pong := make(chan clientFrame, 1)
	go func() {
		_, _ = server.Write(serverFrame(opPing, []byte("beat")))
		frame, _ := readClientFrame(server)
		pong <- frame
		_, _ = server.Write(serverFrame(opText, []byte("data")))
	}()
	_, payload, err := conn.ReadMessage()
	if err != nil || string(payload) != "data" {
		t.Fatalf("read = %q, %v", payload, err)
	}
	if frame := <-pong; frame.opcode != opPong || string(frame.payload) != "beat" {
		t.Fatalf("pong = %+v", frame)
	}
}

func TestDialAddressSuppliesTheSchemeDefaultPort(t *testing.T) {
	t.Parallel()
	for raw, want := range map[string]string{
		"wss://control.example/socket": "control.example:443",
		"ws://control.example/socket":  "control.example:80",
		"wss://control.example:8443":   "control.example:8443",
		"ws://[::1]":                   "[::1]:80",
		"wss://[::1]:4000":             "[::1]:4000",
	} {
		parsed, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := dialAddress(parsed, parsed.Scheme == "wss"); got != want {
			t.Errorf("dialAddress(%q) = %q, want %q", raw, got, want)
		}
	}
}
