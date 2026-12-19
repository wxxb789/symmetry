package workroom

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/ws"
)

const loopbackGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

func TestClientTurnEndedOverLoopbackWebSocket(t *testing.T) {
	const (
		roomID = "0193ad10-0000-7000-8000-000000000001"
		runID  = "0193ad11-0000-7000-8000-000000000011"
	)
	sink := &fakeSink{}
	relay := NewRelay(roomID, &fakeCursorStore{}, sink)

	allowEnd := make(chan struct{})
	endedSent := make(chan struct{})
	release := make(chan struct{})
	serverErr := make(chan error, 1)
	var allowOnce, releaseOnce sync.Once

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, reader, err := upgradeLoopback(w, r)
		if err != nil {
			serverErr <- err
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))

		payload, err := readLoopbackFrame(reader)
		if err != nil {
			serverErr <- err
			return
		}
		var join []json.RawMessage
		if err := json.Unmarshal(payload, &join); err != nil || len(join) < 4 {
			serverErr <- fmt.Errorf("decode join frame: %v", err)
			return
		}
		var ref string
		if err := json.Unmarshal(join[1], &ref); err != nil {
			serverErr <- err
			return
		}
		reply, err := json.Marshal([]any{ref, ref, "workroom:" + roomID, "phx_reply", map[string]any{
			"status": "ok",
			"response": map[string]any{
				"schema_version":    "symmetry.v2.workroom_join",
				"mode":              "snapshot",
				"workroom_id":       roomID,
				"room_seq":          0,
				"state_version":     0,
				"redaction_version": 0,
				"active_turns":      []any{},
				"snapshot": map[string]any{
					"driver":            nil,
					"worktree_claim":    nil,
					"contract_revision": nil,
					"plan":              []any{},
					"gdd_stage":         nil,
					"active_runs":       []any{},
					"pending_approvals": []any{},
					"diff":              nil,
					"artifacts":         []any{},
					"recent_events":     []any{},
					"finalized_turns":   []any{},
					"latest_switch":     nil,
				},
			},
		}})
		if err != nil {
			serverErr <- err
			return
		}
		if err := writeLoopbackFrame(conn, 0x1, reply); err != nil {
			serverErr <- err
			return
		}
		started := []byte(`["` + ref + `",null,"workroom:` + roomID + `","run:turn_started",{"run_id":"` + runID + `","turn_id":"turn-1","room_seq":1,"state_version":1,"redaction_version":0}]`)
		if err := writeLoopbackFrame(conn, 0x1, started); err != nil {
			serverErr <- err
			return
		}

		<-allowEnd
		ended := []byte(`["` + ref + `",null,"workroom:` + roomID + `","run:turn_ended",{"run_id":"` + runID + `","turn_id":"turn-1","outcome":"no_reply"}]`)
		if err := writeLoopbackFrame(conn, 0x1, ended); err != nil {
			serverErr <- err
			return
		}
		close(endedSent)
		<-release
	}))
	defer func() {
		allowOnce.Do(func() { close(allowEnd) })
		releaseOnce.Do(func() { close(release) })
		server.Close()
	}()

	client := NewClient(server.URL, "token", roomID, relay, func(ctx context.Context, rawURL string, protocols []string, headers http.Header) (Socket, error) {
		return ws.Dial(ctx, rawURL, protocols, headers)
	})
	client.Heartbeat = time.Hour
	client.ReadTimeout = 5 * time.Second

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- client.session(ctx) }()

	waitFor(t, 5*time.Second, func() bool {
		select {
		case err := <-serverErr:
			t.Fatalf("loopback server: %v", err)
		default:
		}
		return len(relay.ActiveTurns()) == 1
	})
	allowOnce.Do(func() { close(allowEnd) })
	select {
	case <-endedSent:
	case <-time.After(2 * time.Second):
		t.Fatal("loopback server did not send run:turn_ended")
	}

	start := time.Now()
	waitFor(t, 2*time.Second, func() bool { return len(relay.ActiveTurns()) == 0 })
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("turn end took %v, heartbeat interval is one hour", elapsed)
	}

	sink.mu.Lock()
	endedTurns := append([]string(nil), sink.ended...)
	sink.mu.Unlock()
	if len(endedTurns) != 1 || endedTurns[0] != runID+":turn-1" {
		t.Fatalf("sink ended turns = %v", endedTurns)
	}

	releaseOnce.Do(func() { close(release) })
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("session did not exit after loopback socket close")
	}
}

func upgradeLoopback(w http.ResponseWriter, r *http.Request) (net.Conn, *bufio.Reader, error) {
	key := r.Header.Get("Sec-WebSocket-Key")
	if key == "" {
		return nil, nil, fmt.Errorf("missing Sec-WebSocket-Key")
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		return nil, nil, fmt.Errorf("http hijacking unavailable")
	}
	conn, buffer, err := hijacker.Hijack()
	if err != nil {
		return nil, nil, err
	}
	digest := sha1.Sum([]byte(key + loopbackGUID))
	accept := base64.StdEncoding.EncodeToString(digest[:])
	if _, err := io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\n"+
		"Upgrade: websocket\r\n"+
		"Connection: Upgrade\r\n"+
		"Sec-WebSocket-Accept: "+accept+"\r\n\r\n"); err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return conn, buffer.Reader, nil
}

func readLoopbackFrame(reader *bufio.Reader) ([]byte, error) {
	head := make([]byte, 2)
	if _, err := io.ReadFull(reader, head); err != nil {
		return nil, err
	}
	if head[0]&0x0F != 0x1 {
		return nil, fmt.Errorf("unexpected opcode %d", head[0]&0x0F)
	}
	length := int64(head[1] & 0x7F)
	switch length {
	case 126:
		extended := make([]byte, 2)
		if _, err := io.ReadFull(reader, extended); err != nil {
			return nil, err
		}
		length = int64(binary.BigEndian.Uint16(extended))
	case 127:
		extended := make([]byte, 8)
		if _, err := io.ReadFull(reader, extended); err != nil {
			return nil, err
		}
		length = int64(binary.BigEndian.Uint64(extended))
	}
	var mask []byte
	if head[1]&0x80 != 0 {
		mask = make([]byte, 4)
		if _, err := io.ReadFull(reader, mask); err != nil {
			return nil, err
		}
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(reader, payload); err != nil {
		return nil, err
	}
	for index := range payload {
		if len(mask) == 4 {
			payload[index] ^= mask[index%4]
		}
	}
	return payload, nil
}

func writeLoopbackFrame(conn net.Conn, opcode byte, payload []byte) error {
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
	_, err := conn.Write(append(header, payload...))
	return err
}
