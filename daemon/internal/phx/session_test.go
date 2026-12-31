package phx_test

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/phx"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/phxtest"
)

const topic = "room:test"

func dial(t *testing.T, dialer phx.Dialer) *phx.Session {
	t.Helper()
	session, err := phx.Dial(context.Background(), phx.Options{BaseURL: "https://control.example", Dial: dialer})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func join(t *testing.T, session *phx.Session) *phx.Channel {
	t.Helper()
	channel, err := session.Join(context.Background(), topic, map[string]any{})
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	return channel
}

func TestDialOffersTheBearerTokenAsASubprotocol(t *testing.T) {
	t.Parallel()
	socket := phxtest.New(t, topic)
	var offered []string
	const token = "tok.en+/="
	session, err := phx.Dial(context.Background(), phx.Options{
		BaseURL: "https://control.example",
		Token:   token,
		Dial: func(ctx context.Context, url string, protocols []string, header http.Header) (phx.Socket, error) {
			offered = protocols
			return socket, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	want := []string{"phoenix", "base64url.bearer.phx." + base64.RawURLEncoding.EncodeToString([]byte(token))}
	if !slices.Equal(offered, want) {
		t.Fatalf("protocols = %q, want %q", offered, want)
	}
}

func TestJoinAndPushReturnTheMatchingReply(t *testing.T) {
	t.Parallel()
	socket := phxtest.New(t, topic)
	socket.SetJoinResponse(map[string]any{"seq": 3})
	channel := join(t, dial(t, socket.Dialer()))
	if got := string(channel.JoinReply()); got != `{"seq":3}` || channel.JoinRef() == "" {
		t.Fatalf("join reply = %s, join ref = %q", got, channel.JoinRef())
	}
	response, err := channel.Push(context.Background(), "run:command_ack", commandAck())
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"accepted":true,"command_id":"` + commandID + `"}`; string(response) != want {
		t.Fatalf("push reply = %s, want %s", response, want)
	}
}

const commandID = "0b8f8f6e-6c1d-4c55-9d0a-6a5a1f0f7c11"

func commandAck() map[string]any {
	return map[string]any{"command_id": commandID, "claim_id": commandID, "run_id": commandID, "command_seq": 1}
}

func TestASecondJoinOfATopicIsRefusedWithoutOrphaningTheFirst(t *testing.T) {
	t.Parallel()
	socket := phxtest.New(t, topic)
	joins := 0
	socket.OnWrite = func(frame phx.Frame) error {
		if frame.Event == "phx_join" {
			joins++
		}
		return nil
	}
	session := dial(t, socket.Dialer())
	channel := join(t, session)
	if _, err := session.Join(context.Background(), topic, map[string]any{}); err == nil {
		t.Fatal("second join succeeded")
	}
	socket.Push(t, "room:event", map[string]any{})
	if frame := <-channel.Frames(); frame.Event != "room:event" {
		t.Fatalf("frame = %+v", frame)
	}
	if joins != 1 {
		t.Fatalf("wrote %d phx_join frames, want 1", joins)
	}
}

func TestUnjoinedAndClosedChannelsWriteNothing(t *testing.T) {
	t.Parallel()
	socket := phxtest.New(t, topic)
	writes := 0
	socket.OnWrite = func(phx.Frame) error { writes++; return nil }
	session := dial(t, socket.Dialer())
	closed := join(t, session)
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}
	writes = 0
	for name, channel := range map[string]*phx.Channel{"unjoined": {}, "closed": closed} {
		if _, err := channel.Push(context.Background(), "event", nil); err == nil {
			t.Errorf("%s: Push succeeded", name)
		}
		if _, err := channel.Send("event", nil); err == nil {
			t.Errorf("%s: Send succeeded", name)
		}
	}
	if _, err := session.Join(context.Background(), "room:other", nil); !errors.Is(err, phx.ErrClosed) {
		t.Errorf("Join after Close = %v, want ErrClosed", err)
	}
	if writes != 0 {
		t.Errorf("wrote %d frames", writes)
	}
}

// scriptedSocket answers the first write with reply, or, when reply is empty,
// blocks every write until the socket is closed.
type scriptedSocket struct {
	reply  string
	inbox  chan []byte
	closed chan struct{}
	close  sync.Once
}

func newScriptedSocket(reply string) *scriptedSocket {
	return &scriptedSocket{reply: reply, inbox: make(chan []byte, 1), closed: make(chan struct{})}
}

func (s *scriptedSocket) dialer() phx.Dialer {
	return func(context.Context, string, []string, http.Header) (phx.Socket, error) { return s, nil }
}

func (s *scriptedSocket) WriteText([]byte) error {
	if s.reply == "" {
		<-s.closed
		return io.ErrClosedPipe
	}
	s.inbox <- []byte(s.reply)
	return nil
}

func (s *scriptedSocket) ReadMessage() (int, []byte, error) {
	select {
	case raw := <-s.inbox:
		return 1, raw, nil
	case <-s.closed:
		return 0, nil, io.EOF
	}
}

func (s *scriptedSocket) Close() error {
	s.close.Do(func() { close(s.closed) })
	return nil
}

func (s *scriptedSocket) SetReadDeadline(time.Time) error { return nil }

func TestARejectedJoinSurfacesTheReplyError(t *testing.T) {
	t.Parallel()
	socket := newScriptedSocket(`["1","1","room:test","phx_reply",{"status":"error","response":{"reason":"forbidden"}}]`)
	_, err := dial(t, socket.dialer()).Join(context.Background(), topic, nil)
	var rejected *phx.ReplyError
	if !errors.As(err, &rejected) || rejected.Status != "error" || string(rejected.Response) != `{"reason":"forbidden"}` {
		t.Fatalf("error = %v, want the join ReplyError", err)
	}
}

func TestCancellationInterruptsABlockedJoinWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		socket := newScriptedSocket("")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		session, err := phx.Dial(ctx, phx.Options{BaseURL: "https://control.example", Dial: socket.dialer()})
		if err != nil {
			t.Fatal(err)
		}
		joined := make(chan error, 1)
		go func() {
			_, err := session.Join(ctx, topic, nil)
			joined <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-joined; err == nil {
			t.Fatal("cancelled join succeeded")
		}
		<-socket.closed
	})
}
