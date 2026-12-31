package workroom

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/phx"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/phxtest"
)

func TestCommandAckCarriesTheRunFence(t *testing.T) {
	t.Parallel()
	client, socket := newClient(t, nil)
	startSession(t, client)

	err := client.AckCommandOutcome(context.Background(), Command{RunID: runID, CommandSeq: 4, ID: commandUUID(4)}, "applied")
	if err != nil {
		t.Fatal(err)
	}

	got := socket.Next(t, "run:command_ack").Payload
	want := marshal(map[string]any{
		"claim_id": claimID, "command_id": commandUUID(4), "command_seq": 4, "outcome": "applied", "run_id": runID,
	})
	var sorted map[string]any
	if err := json.Unmarshal(got, &sorted); err != nil {
		t.Fatal(err)
	}
	if string(marshal(sorted)) != string(want) {
		t.Fatalf("ack = %s, want %s", got, want)
	}
}

func TestCommandAckWithoutARunFenceIsNotSent(t *testing.T) {
	t.Parallel()
	for name, fence := range map[string]func(string) (string, bool){
		"no lookup":   nil,
		"unknown run": func(string) (string, bool) { return claimID, false },
		"empty claim": func(string) (string, bool) { return "", true },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client, socket := newClient(t, nil)
			client.RunFence = fence
			socket.OnWrite = func(frame phx.Frame) error {
				if frame.Event == "run:command_ack" {
					t.Error("unfenced ack reached the socket")
				}
				return nil
			}
			startSession(t, client)

			if err := client.AckCommandOutcome(context.Background(), Command{RunID: runID, CommandSeq: 1, ID: commandUUID(1)}, "applied"); err == nil {
				t.Fatal("unfenced ack succeeded")
			}
		})
	}
}

func TestCommandAckFailsUnlessControlAcceptsThatCommand(t *testing.T) {
	t.Parallel()
	for name, response := range map[string]map[string]any{
		"schema violation": {"accepted": true, "command_id": commandUUID(1), "extra": 1},
		"not accepted":     {"accepted": false, "command_id": commandUUID(1)},
		"other command":    {"accepted": true, "command_id": commandUUID(2)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client, socket := newClient(t, nil)
			client.Dial = scriptReplies(socket, func(frame phx.Frame) map[string]any {
				if frame.Event != "run:command_ack" {
					return nil
				}
				return map[string]any{"status": "ok", "response": response}
			})
			startSession(t, client)

			err := client.AckCommandOutcome(context.Background(), Command{RunID: runID, CommandSeq: 1, ID: commandUUID(1)}, "applied")
			if err == nil || !strings.Contains(err.Error(), "run:command_ack") {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

// memoryReceipts keeps the burst tests about the client's queueing instead of
// paying for hundreds of SQLite transactions.
type memoryReceipts struct {
	Store
	mu     sync.Mutex
	states map[string]string
}

func (m *memoryReceipts) SaveWorkroomCursor(context.Context, string, int64, int64) error { return nil }
func (m *memoryReceipts) ListQuarantinedEventIDs(context.Context, string) ([]string, error) {
	return nil, nil
}

func (m *memoryReceipts) CommandReceiptDetail(_ context.Context, _ string, _ int64, id string) (string, string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	state, found := m.states[id]
	return state, "", found, nil
}

func (m *memoryReceipts) AdmitCommandReceipt(_ context.Context, _ string, _ int64, id string) (bool, string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if state, found := m.states[id]; found {
		return false, state, nil
	}
	m.states[id] = "admitted"
	return true, "admitted", nil
}

func (m *memoryReceipts) RecordCommandReceiptWithTurn(_ context.Context, _ string, _ int64, id, state, _ string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.states[id] = state
	return true, nil
}

// commandSession is a joined client whose relay reports each executed command
// id on a channel after waiting for gate.
func commandSession(t *testing.T, gate <-chan struct{}) (*Client, *phxtest.Socket, chan string) {
	t.Helper()
	relay := NewRelay(roomID, &memoryReceipts{states: map[string]string{}}, newSink())
	client, socket := newClient(t, relay)
	executed := make(chan string, 2*maxCommandQueueSize)
	relay.SetCommandResultHandler(func(_ context.Context, command Command) (string, error) {
		<-gate
		executed <- command.ID
		return "", nil
	})
	return client, socket, executed
}

func receive(t *testing.T, executed <-chan string, count int) []string {
	t.Helper()
	deadline := time.After(30 * time.Second)
	ids := make([]string, 0, count)
	for len(ids) < count {
		select {
		case id := <-executed:
			ids = append(ids, id)
		case <-deadline:
			t.Fatalf("executed %d of %d commands", len(ids), count)
		}
	}
	return ids
}

// Every ack reply arrives behind the whole burst, so the handler can only
// finish if the read loop keeps draining while it waits.
func TestCommandAwaitingItsAckNeverBlocksTheReadLoop(t *testing.T) {
	t.Parallel()
	const burst = 200
	gate := make(chan struct{})
	client, socket, executed := commandSession(t, gate)
	acked := make(chan error, burst)
	client.Relay.SetOutcomeCommandAcknowledger(func(ctx context.Context, command Command, outcome string) error {
		err := client.AckCommandOutcome(ctx, command, outcome)
		acked <- err
		return err
	})
	startSession(t, client)

	for n := int64(1); n <= burst; n++ {
		socket.Push(t, "run:command", abortCommand(100+n))
	}
	close(gate)

	receive(t, executed, burst)
	for range burst {
		select {
		case err := <-acked:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("ack reply was never read")
		}
	}
}

func TestOverflowedCommandsAreRecoveredByOnePullWithoutReExecution(t *testing.T) {
	t.Parallel()
	// One command is executing and the queue is full, so the last is dropped.
	const total = maxCommandQueueSize + 2
	gate := make(chan struct{})
	client, socket, executed := commandSession(t, gate)
	sink := client.Relay.sink.(*sinkLog)
	running := make(chan struct{}, 1)
	client.Relay.SetCommandResultHandler(func(_ context.Context, command Command) (string, error) {
		select {
		case running <- struct{}{}:
		default:
		}
		<-gate
		executed <- command.ID
		return "", nil
	})
	pulls := 0
	client.Dial = scriptReplies(socket, func(frame phx.Frame) map[string]any {
		if frame.Event != "pull_commands" {
			return nil
		}
		pulls++
		// Control still lists a finished command whose ack it has not seen.
		commands := []any{abortCommand(1001), abortCommand(1000 + total)}
		return map[string]any{"status": "ok", "response": map[string]any{"commands": commands}}
	})
	startSession(t, client)

	// The first command must be off the queue before the rest arrive.
	socket.Push(t, "run:command", abortCommand(1001))
	select {
	case <-running:
	case <-time.After(5 * time.Second):
		t.Fatal("first command never started")
	}
	for n := int64(2); n <= total; n++ {
		socket.Push(t, "run:command", abortCommand(1000+n))
	}
	// A turn start behind the burst marks that the read loop consumed it all.
	socket.Push(t, "run:turn_started", json.RawMessage(startedFrame(runID, "marker")))
	sink.await(t, "started marker")
	close(gate)

	got := receive(t, executed, total)
	slices.Sort(got)
	if unique := slices.Compact(got); len(unique) != total {
		t.Fatalf("executed %d distinct commands, want %d", len(unique), total)
	}
	select {
	case id := <-executed:
		t.Fatalf("command %s executed twice", id)
	default:
	}
	if pulls != 1 {
		t.Fatalf("pulls = %d", pulls)
	}
}

func TestLiveRedactionPurgesQueuedCommands(t *testing.T) {
	t.Parallel()
	for name, event := range map[string]map[string]any{
		"redaction_applied":     redactionEvent(9, 7, 1),
		"quarantined_tombstone": tombstoneEvent(7),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client := NewClient(baseURL, "token", roomID, nil, nil)
			client.cmdQ = newCommandQueue()
			push(t, client.cmdQ, steerCommand(1, 7, "redacted"))
			push(t, client.cmdQ, steerCommand(2, 8, "kept"))

			frame := phx.Frame{Topic: topic, Event: "room:event", Payload: marshal(event)}
			if err := client.handleFrame(context.Background(), frame); err != nil {
				t.Fatal(err)
			}

			if got, want := drain(t, client.cmdQ), []string{commandUUID(2)}; !slices.Equal(got, want) {
				t.Fatalf("queued = %q, want %q", got, want)
			}
		})
	}
}
