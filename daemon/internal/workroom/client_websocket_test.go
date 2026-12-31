package workroom

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/phx"
	"github.com/wxxb789/symmetry/daemon/internal/ws"
)

// upgrade accepts one websocket and returns the hijacked connection.
func upgrade(w http.ResponseWriter, r *http.Request) (net.Conn, *bufio.Reader, error) {
	digest := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	conn, buffered, err := w.(http.Hijacker).Hijack()
	if err != nil {
		return nil, nil, err
	}
	_, err = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
		"Sec-WebSocket-Protocol: phoenix\r\nSec-WebSocket-Accept: "+base64.StdEncoding.EncodeToString(digest[:])+"\r\n\r\n")
	return conn, buffered.Reader, err
}

// readClientText reads one masked, unfragmented client frame.
func readClientText(reader *bufio.Reader) ([]byte, error) {
	header := make([]byte, 2)
	if _, err := io.ReadFull(reader, header); err != nil {
		return nil, err
	}
	length := int(header[1] & 0x7f)
	if length == 126 {
		extended := make([]byte, 2)
		if _, err := io.ReadFull(reader, extended); err != nil {
			return nil, err
		}
		length = int(binary.BigEndian.Uint16(extended))
	}
	body := make([]byte, 4+length)
	if _, err := io.ReadFull(reader, body); err != nil {
		return nil, err
	}
	for i := range body[4:] {
		body[4+i] ^= body[i%4]
	}
	return body[4:], nil
}

func writeServerText(conn net.Conn, payload []byte) error {
	header := []byte{0x81, byte(len(payload))}
	if len(payload) > 125 {
		header = binary.BigEndian.AppendUint16([]byte{0x81, 126}, uint16(len(payload)))
	}
	_, err := conn.Write(append(header, payload...))
	return err
}

func TestTurnFramesReachTheSinkAsSoonAsTheyArrive(t *testing.T) {
	t.Parallel()
	send := make(chan []byte)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, reader, err := upgrade(w, r)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		raw, err := readClientText(reader)
		if err != nil {
			t.Error(err)
			return
		}
		join, err := phx.Decode(raw)
		if err != nil {
			t.Error(err)
			return
		}
		reply, _ := phx.Encode(join.JoinRef, join.Ref, topic, "phx_reply", map[string]any{"status": "ok", "response": snapshotJoin(0, 0, nil)})
		if err := writeServerText(conn, reply); err != nil {
			t.Error(err)
		}
		for payload := range send {
			if err := writeServerText(conn, payload); err != nil {
				t.Error(err)
			}
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(send) })

	relay, sink := newRelay(t)
	client := NewClient(server.URL, "token", roomID, relay, func(ctx context.Context, raw string, protocols []string, headers http.Header) (phx.Socket, error) {
		return ws.Dial(ctx, raw, protocols, headers)
	})
	// No heartbeat can run, so only the pushed frames can update the sink.
	client.Heartbeat = time.Hour
	startSession(t, client)

	for _, step := range []struct {
		event   string
		payload []byte
		want    string
	}{
		{"run:turn_started", startedFrame(runID, "turn-1"), "started turn-1"},
		{"run:turn_ended", endedFrame(runID, "turn-1"), "ended turn-1"},
	} {
		frame, err := phx.Encode("1", "", topic, step.event, json.RawMessage(step.payload))
		if err != nil {
			t.Fatal(err)
		}
		send <- frame
		sink.await(t, step.want)
	}
}
