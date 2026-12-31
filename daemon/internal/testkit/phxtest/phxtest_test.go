package phxtest_test

import (
	"io"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/phx"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/phxtest"
)

func TestSocketOrdersRepliesBeforeLaterPushesAndCloseEndsReads(t *testing.T) {
	t.Parallel()
	const topic = "room:test"
	socket := phxtest.New(t, topic)
	join, err := phx.Encode("1", "1", topic, "phx_join", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if err := socket.WriteText(join); err != nil {
		t.Fatal(err)
	}
	socket.Push(t, "pushed", map[string]any{})

	if frame := socket.Next(t, "phx_join"); frame.JoinRef != "1" {
		t.Fatalf("join frame = %+v", frame)
	}
	for _, want := range []string{"phx_reply", "pushed"} {
		_, raw, err := socket.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		frame, err := phx.Decode(raw)
		if err != nil {
			t.Fatal(err)
		}
		if frame.Event != want || frame.JoinRef != "1" {
			t.Fatalf("got %q on join ref %q, want %q", frame.Event, frame.JoinRef, want)
		}
	}

	read := make(chan error, 1)
	go func() {
		_, _, err := socket.ReadMessage()
		read <- err
	}()
	if err := socket.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-read; err != io.EOF {
		t.Fatalf("read after close = %v, want EOF", err)
	}
}
