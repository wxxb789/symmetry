package outbox_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/outbox"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/controltest"
)

func TestDrainAfterRestartReplaysTheSameBytesOnce(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.journal(f.add(turnStart, "turn-1").As(runToken), f.add(terminal, "transition-1").As(runToken))
	rows := f.pending()
	f.restart()

	for i, want := range []outbox.Report{{Acknowledged: 2}, {}} {
		if report, err := f.drain(outbox.HaltOnFailure); err != nil || report != want {
			t.Fatalf("drain %d = %+v, %v", i, report, err)
		}
	}
	sent := f.ctl.Requests()
	if len(sent) != 2 {
		t.Fatalf("deliveries = %d", len(sent))
	}
	for i, request := range sent {
		if !bytes.Equal(request.Body, rows[i].Payload) || request.Header.Get("authorization") != "Bearer instance-token" {
			t.Fatalf("delivery %d: %s %s", i, request.Header.Get("authorization"), request.Body)
		}
	}
}

func TestDrainKeepsTheRowUntilControlConfirmsIt(t *testing.T) {
	t.Parallel()
	mismatched := terminalReceipt("another-transition", "succeeded", false)
	cases := map[string]controltest.Reply{
		"server error":             controltest.Error(503, "enrollment_rate_limited"),
		"lost ack":                 controltest.Drop(),
		"empty body":               {Status: 200},
		"another transition's ack": controltest.JSON(200, mismatched),
	}
	for name, failure := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.journal(f.add(terminal, "transition-1", failure,
				controltest.JSON(200, terminalReceipt("transition-1", "succeeded", true))))

			report, err := f.drain(outbox.HaltOnFailure)
			if err == nil || report != (outbox.Report{Pending: 1}) {
				t.Fatalf("first drain = %+v, %v", report, err)
			}
			if rows := f.pending(); len(rows) != 1 || rows[0].Attempts != 1 {
				t.Fatalf("rows = %+v", rows)
			}
			report, err = f.drain(outbox.HaltOnFailure)
			if err != nil || report != (outbox.Report{Acknowledged: 1, Replayed: 1}) {
				t.Fatalf("second drain = %+v, %v", report, err)
			}
			sent := f.sent("transition-1")
			if len(sent) != 2 || !bytes.Equal(sent[0].Body, sent[1].Body) {
				t.Fatalf("deliveries = %d", len(sent))
			}
		})
	}
}

// One walk in durable sequence order across pages: each kind is dispatched,
// rejected effects never block later rows, rows appended by a settlement are
// reached, and no row is read twice.
func TestDrainWalksEveryPageOnceInSequenceOrder(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	const effects = 105
	var want []string
	messages := []outbox.Message{
		f.add(effect, "action-settling", controltest.Error(409, "ownership_lost")).Settling(runID, claimID),
	}
	want = append(want, f.paths["action-settling"])
	for i := range effects {
		key := fmt.Sprintf("action-%04d", effects-i) // ids run against sequence order
		var replies []controltest.Reply
		if i%40 == 0 {
			replies = []controltest.Reply{controltest.Error(409, "ownership_lost")}
		}
		messages = append(messages, f.add(effect, key, replies...))
		want = append(want, f.paths[key])
	}
	for _, kind := range []string{turnStart, stopProof, completion, resumed} {
		messages = append(messages, f.add(kind, "tail-"+kind))
		want = append(want, f.paths["tail-"+kind])
	}
	f.journal(messages...)
	// The settlement of the first row appends this terminal behind the tail.
	settledID := outbox.EffectTerminalID("action-settling", runID, "failed")
	f.add(terminal, settledID, controltest.JSON(200, terminalReceipt(settledID, "failed", false)))
	want = append(want, f.paths[settledID])

	report, err := f.drain(outbox.SkipOnFailure)
	if err == nil || strings.Count(err.Error(), "retired permanently rejected") != 4 {
		t.Fatalf("error = %v", err)
	}
	if report != (outbox.Report{Acknowledged: effects - 3 + 5}) {
		t.Fatalf("report = %+v", report)
	}
	if got := f.requested(); !slices.Equal(got, want) {
		t.Fatalf("delivery order differs:\n got %v\nwant %v", got, want)
	}
}

func TestDrainRequiresStoreClientAndInstanceToken(t *testing.T) {
	t.Parallel()
	for name, unset := range map[string]func(*outbox.Outbox){
		"store":  func(o *outbox.Outbox) { o.Store = nil },
		"client": func(o *outbox.Outbox) { o.Client = nil },
		"token":  func(o *outbox.Outbox) { o.Token = "" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.journal(f.add(terminal, "transition-1"))
			unset(f.box)
			if _, err := f.drain(outbox.HaltOnFailure); err == nil || len(f.requested()) != 0 {
				t.Fatalf("Drain = %v, sent = %v", err, f.requested())
			}
		})
	}
}

func TestDrainSurfacesStorageErrors(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := f.box.Drain(ctx, outbox.HaltOnFailure)
	if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "read pending outbox") ||
		!strings.Contains(err.Error(), "count pending outbox") {
		t.Fatalf("Drain = %v", err)
	}
}
