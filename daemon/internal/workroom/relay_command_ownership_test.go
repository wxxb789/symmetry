package workroom

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/phx"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/phxtest"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

// A bystander relay leaves another process's abort alone. The owner executes it
// once; when its ack is lost with the socket, reconnect plus pull redelivers the
// command and the stored receipt is acked again.
func TestOnlyTheOwningRelayAppliesAnAbortAndReAcksAfterReconnect(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		store := statetest.Open(t)
		command := abortCommand(81)
		executed := 0
		run := func(owns bool, dial phx.Dialer) {
			relay := NewRelay(roomID, store, newSink())
			client := NewClient(baseURL, "token", roomID, relay, dial)
			client.RunFence = func(string) (string, bool) { return claimID, true }
			client.Heartbeat, client.MinBackoff = time.Second, time.Second
			relay.SetCommandOwnershipChecker(func(string) bool { return owns })
			relay.SetOutcomeCommandAcknowledger(client.AckCommandOutcome)
			relay.SetCommandResultHandler(func(context.Context, Command) (string, error) {
				executed++
				return "", nil
			})
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- client.Run(ctx) }()
			t.Cleanup(func() {
				cancel()
				<-done
			})
		}
		socket := func() *phxtest.Socket {
			s := phxtest.New(t, topic)
			s.SetJoinResponse(snapshotJoin(0, 0, nil))
			return s
		}

		bystander := socket()
		bystander.OnWrite = func(frame phx.Frame) error {
			if frame.Event == "run:command_ack" {
				t.Error("bystander acked a command it does not own")
			}
			return nil
		}
		run(false, bystander.Dialer())
		synctest.Wait()
		bystander.Push(t, "run:command", command)
		synctest.Wait()
		_, _, admitted, err := store.CommandReceiptDetail(t.Context(), runID, 81, commandUUID(81))
		if err != nil || admitted || executed != 0 {
			t.Fatalf("bystander: admitted=%v executed=%d err=%v", admitted, executed, err)
		}

		first, second := socket(), socket()
		first.OnWrite = func(frame phx.Frame) error {
			if frame.Event != "run:command_ack" {
				return nil
			}
			_ = first.Close()
			return errors.New("connection reset")
		}
		redeliver := scriptReplies(second, func(frame phx.Frame) map[string]any {
			switch frame.Event {
			case "pull_commands":
				return map[string]any{"status": "ok", "response": map[string]any{"commands": []any{command}}}
			case "pull_events":
				return map[string]any{"status": "ok", "response": deltaJoin(0, 0, nil)}
			}
			return nil
		})
		dials := []phx.Dialer{first.Dialer(), redeliver}
		run(true, func(ctx context.Context, raw string, protocols []string, headers http.Header) (phx.Socket, error) {
			next := dials[0]
			dials = dials[1:]
			return next(ctx, raw, protocols, headers)
		})
		synctest.Wait()
		first.Push(t, "run:command", command)

		var ack struct {
			CommandID string `json:"command_id"`
			Outcome   string `json:"outcome"`
		}
		if err := json.Unmarshal(second.Next(t, "run:command_ack").Payload, &ack); err != nil {
			t.Fatal(err)
		}
		if ack.CommandID != commandUUID(81) || ack.Outcome != "applied" || executed != 1 {
			t.Fatalf("re-ack = %+v, executed = %d", ack, executed)
		}
	})
}
