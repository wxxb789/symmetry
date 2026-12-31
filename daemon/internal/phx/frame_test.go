package phx_test

import (
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/phx"
)

func TestFrameRoundTripsTheFiveTuple(t *testing.T) {
	t.Parallel()
	for name, joinRef := range map[string]string{"joined": "7", "no join ref": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			raw, err := phx.Encode(joinRef, "8", "workroom:r", "phx_reply", map[string]any{"status": "ok", "response": map[string]any{"seq": 1}})
			if err != nil {
				t.Fatal(err)
			}
			frame, err := phx.Decode(raw)
			if err != nil {
				t.Fatal(err)
			}
			if frame.JoinRef != joinRef || frame.Ref != "8" || frame.Topic != "workroom:r" || !frame.IsReply() {
				t.Fatalf("frame = %+v", frame)
			}
			reply, err := frame.Reply()
			if err != nil || reply.Status != "ok" || string(reply.Response) != `{"seq":1}` {
				t.Fatalf("reply = %+v, err = %v", reply, err)
			}
		})
	}
}

func TestDecodeRejectsMalformedFrames(t *testing.T) {
	t.Parallel()
	for name, raw := range map[string]string{
		"object":         `{"not":"a tuple"}`,
		"too short":      `[null,null]`,
		"four elements":  `["1","2","topic","event"]`,
		"six elements":   `["1","2","topic","event",{},{}]`,
		"numeric ref":    `["1",2,"topic","event",{}]`,
		"duplicate key":  `[null,null,"topic","event",{"a":1,"a":2}]`,
		"trailing bytes": `[null,null,"topic","event",{}] trailing`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if frame, err := phx.Decode([]byte(raw)); err == nil {
				t.Fatalf("Decode(%s) = %+v, want an error", raw, frame)
			}
		})
	}
}

func TestSocketURL(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ base, runID, want string }{
		{"https://control.example/base/", "run-1", "wss://control.example/base/socket/websocket?run_id=run-1&vsn=2.0.0"},
		{"wss://control.example", "", "wss://control.example/socket/websocket?vsn=2.0.0"},
		{"http://LocalHost:4000", "", "ws://LocalHost:4000/socket/websocket?vsn=2.0.0"},
		{"http://127.0.0.1:4000", "", "ws://127.0.0.1:4000/socket/websocket?vsn=2.0.0"},
		{"http://[::1]:4000", "", "ws://[::1]:4000/socket/websocket?vsn=2.0.0"},
		// Rejected: plaintext off loopback and foreign schemes.
		{"http://control.example", "", ""},
		{"ws://control.example", "", ""},
		{"ftp://localhost", "", ""},
	} {
		got, err := phx.SocketURL(test.base, test.runID)
		if got != test.want || (err != nil) != (test.want == "") {
			t.Errorf("SocketURL(%q, %q) = %q, %v; want %q", test.base, test.runID, got, err, test.want)
		}
	}
}
