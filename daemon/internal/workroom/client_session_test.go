package workroom

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/phx"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/phxtest"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

func TestClientJoinsFromItsCursorAndAppliesSnapshotThenLiveEvents(t *testing.T) {
	t.Parallel()
	store, sink := statetest.Open(t), newSink()
	relay := NewRelay(roomID, store, sink)
	relay.Restore(5, 2)
	client, socket := newClient(t, relay)
	socket.SetJoinResponse(snapshotJoin(8, 2, nil))
	var dialed *url.URL
	var protocols []string
	dial := client.Dial
	client.Dial = func(ctx context.Context, raw string, offered []string, headers http.Header) (phx.Socket, error) {
		dialed, _ = url.Parse(raw)
		protocols = offered
		return dial(ctx, raw, offered, headers)
	}

	startSession(t, client)
	join := socket.Next(t, "phx_join")
	socket.Push(t, "room:event", messageEvent(9))
	// Frames are applied in order, so the marker proves event 9 is persisted.
	socket.Push(t, "run:turn_started", json.RawMessage(startedFrame(runID, "marker")))
	sink.await(t, "started marker")

	if dialed.Scheme != "wss" || dialed.Path != "/socket/websocket" || dialed.Query().Get("vsn") != "2.0.0" {
		t.Fatalf("dialed %s", dialed)
	}
	if want := []string{"phoenix", phx.AuthSubprotocol("instance-token")}; !slices.Equal(protocols, want) {
		t.Fatalf("protocols = %q, want %q", protocols, want)
	}
	want := marshal(map[string]any{"after_seq": 5, "protocol_version": gen.ProtocolVersion, "redaction_version": 2})
	if join.Topic != topic || string(join.Payload) != string(want) {
		t.Fatalf("join %s %s, want %s", join.Topic, join.Payload, want)
	}
	if got := sink.take(); !slices.Equal(got, []string{"reset 8 v2 []", "event 9 message", "started marker"}) {
		t.Fatalf("sink = %q", got)
	}
	saved, _, err := store.WorkroomCursor(context.Background(), roomID)
	if err != nil || saved.AfterSeq != 9 {
		t.Fatalf("persisted cursor = %+v, err = %v", saved, err)
	}
}

func TestSchemaInvalidLiveEventEndsTheSession(t *testing.T) {
	t.Parallel()
	relay, _ := newRelay(t)
	client, socket := newClient(t, relay)
	done := make(chan error, 1)
	go func() { done <- client.session(context.Background()) }()
	socket.Next(t, "phx_join")

	broken := tombstoneEvent(1)
	delete(broken, "redacted_event_id")
	socket.Push(t, "room:event", broken)

	select {
	case err := <-done:
		if err == nil || errors.Is(err, io.EOF) || errors.Is(err, ErrGap) {
			t.Fatalf("session error = %v, want a validation error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("session survived an invalid event")
	}
}

func TestStalePullCorrelationRefsArePruned(t *testing.T) {
	t.Parallel()
	client := NewClient(baseURL, "token", roomID, nil, nil)
	now := time.Now()
	client.pullRef["stale"] = pullRefEntry{at: now.Add(-2*client.Heartbeat - time.Second)}
	client.pullRef["fresh"] = pullRefEntry{at: now.Add(-client.Heartbeat)}

	client.prunePullRefLocked(now)

	if _, ok := client.pullRef["fresh"]; !ok || len(client.pullRef) != 1 {
		t.Fatalf("refs = %v", client.pullRef)
	}
}

func TestCancelClosesTheSocketAndStopsHeartbeats(t *testing.T) {
	t.Parallel()
	for name, start := range map[string]func(*phxtest.Socket) func(context.Context) error{
		"workroom": func(socket *phxtest.Socket) func(context.Context) error {
			client := NewClient(baseURL, "token", roomID, nil, socket.Dialer())
			client.Heartbeat, client.ReadTimeout = time.Second, time.Hour
			return client.Run
		},
		"fleet": func(socket *phxtest.Socket) func(context.Context) error {
			client := NewFleetClient(baseURL, "token", "team", socket.Dialer())
			client.Heartbeat, client.ReadTimeout = time.Second, time.Hour
			return client.Run
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				socket := phxtest.New(t, topic)
				if name == "fleet" {
					socket = phxtest.New(t, "fleet:team")
				}
				heartbeats := 0
				socket.OnWrite = func(frame phx.Frame) error {
					if frame.Event == "heartbeat" {
						heartbeats++
					}
					return nil
				}
				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan error, 1)
				run := start(socket)
				go func() { done <- run(ctx) }()
				time.Sleep(3500 * time.Millisecond) // virtual time: three heartbeats
				synctest.Wait()

				began := time.Now()
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) || time.Since(began) != 0 {
					t.Fatalf("Run = %v after %s", err, time.Since(began))
				}
				if _, _, err := socket.ReadMessage(); !errors.Is(err, io.EOF) {
					t.Fatalf("socket still open: %v", err)
				}
				sent := heartbeats
				time.Sleep(time.Minute)
				synctest.Wait()
				if sent != 3 || heartbeats != sent {
					t.Fatalf("heartbeats before cancel = %d, after = %d", sent, heartbeats)
				}
			})
		})
	}
}

func TestHeartbeatWriteFailureEndsTheSession(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		client, socket := newClient(t, nil)
		broken := errors.New("broken pipe")
		socket.OnWrite = func(frame phx.Frame) error {
			if frame.Event == "heartbeat" {
				return broken
			}
			return nil
		}

		if err := client.session(t.Context()); !errors.Is(err, broken) {
			t.Fatalf("session = %v", err)
		}
		if _, _, err := socket.ReadMessage(); !errors.Is(err, io.EOF) {
			t.Fatalf("socket still open: %v", err)
		}
	})
}
