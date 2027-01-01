package workroom

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/phx"
)

// A command whose redaction state cannot be verified is refused for good,
// before any side effect.
func TestCommandFailingVerificationIsRejectedUnexecuted(t *testing.T) {
	t.Parallel()
	refuse := func(context.Context, Command) error { return errors.New("pull_events failed") }
	for name, test := range map[string]struct {
		command map[string]any
		n       int64
		acks    []string
		settled []string
	}{
		"abort": {abortCommand(9001), 9001, []string{"rejected"}, nil},
		// A steer settles over HTTP and its delivery ack carries no outcome.
		"steer": {steerCommand(9002, 1, "go left"), 9002, []string{""}, []string{SteerOutcomeNotApplied}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			probe := newProbe(t)
			probe.SetCommandVerifier(refuse)
			if err := probe.apply(test.command); err != nil {
				t.Fatal(err)
			}
			if probe.executed != 0 || probe.receipt(t, test.n) != "rejected" ||
				!slices.Equal(probe.outcomes, test.acks) || !slices.Equal(probe.settled, test.settled) {
				t.Fatalf("executed=%d receipt=%q acks=%q settled=%q",
					probe.executed, probe.receipt(t, test.n), probe.outcomes, probe.settled)
			}
		})
	}
}

func TestPullEventsNowNeedsAConnectionAndAppliesTheDelta(t *testing.T) {
	t.Parallel()
	relay, _ := newRelay(t)
	client, socket := newClient(t, relay)
	if _, err := client.PullEventsNow(context.Background()); err == nil {
		t.Fatal("pull succeeded without a socket")
	}
	client.Dial = scriptReplies(socket, func(frame phx.Frame) map[string]any {
		if frame.Event != "pull_events" {
			return nil
		}
		return map[string]any{"status": "ok", "response": deltaJoin(1, 1, nil, tombstoneEvent(1))}
	})
	startSession(t, client)

	version, err := client.PullEventsNow(context.Background())
	if err != nil || version != 1 || relay.Cursor() != 1 {
		t.Fatalf("pull = %d, %v; cursor = %d", version, err, relay.Cursor())
	}
}
