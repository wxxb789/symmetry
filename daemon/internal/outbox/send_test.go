package outbox_test

import (
	"bytes"
	"context"
	"slices"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/outbox"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/controltest"
)

// A lost ACK: turn receipts get one immediate exact replay under the instance
// credential; every other kind stays pending for Drain.
func TestSendReplaysOnlyAmbiguousTurnReceipts(t *testing.T) {
	t.Parallel()
	for _, kind := range allKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			inline := slices.Contains([]string{turnStart, publish, hold}, kind)
			entry := f.journal(f.add(kind, "receipt-one", controltest.Drop()).As(runToken))[0]

			delivery, err := f.box.Send(context.Background(), entry)
			if inline != (err == nil) || delivery.Retired != inline || inline == (len(f.pending()) == 1) {
				t.Fatalf("Send = %+v, %v, pending = %d", delivery, err, len(f.pending()))
			}
			want := []string{"Bearer run-token"}
			if inline {
				want = append(want, "Bearer instance-token")
			}
			sent := f.sent("receipt-one")
			if len(sent) != len(want) {
				t.Fatalf("deliveries = %d, want %d", len(sent), len(want))
			}
			for i, request := range sent {
				if got := request.Header.Get("authorization"); got != want[i] || !bytes.Equal(request.Body, sent[0].Body) {
					t.Fatalf("delivery %d: %s %s", i, got, request.Body)
				}
			}
		})
	}
}

func TestTheRowIsDurableBeforeItsFirstSend(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{terminal, turnStart, publish, hold} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			// Control answers 503 once, so whatever arrived is still on disk.
			entry := f.journal(f.add(kind, "receipt-one", controltest.Error(503, "enrollment_rate_limited"),
				controltest.Error(503, "enrollment_rate_limited")))[0]
			if len(f.requested()) != 0 {
				t.Fatalf("Journal sent %v", f.requested())
			}
			rows := f.pending()
			_, _ = f.box.Send(context.Background(), entry)
			sent := f.sent("receipt-one")
			if len(rows) != 1 || len(sent) == 0 || !bytes.Equal(sent[0].Body, rows[0].Payload) {
				t.Fatalf("rows = %v, deliveries = %d", rows, len(sent))
			}
		})
	}
}

// Another transition already ended the Run: the row is resolved, not failed.
func TestTerminalAlreadySettledRetiresTheRow(t *testing.T) {
	t.Parallel()
	settled := controltest.Error(409, "terminal_already_settled")

	t.Run("on send", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		entry := f.journal(f.add(terminal, "transition-1", settled))[0]
		delivery, err := f.box.Send(context.Background(), entry)
		if err != nil || !delivery.Retired || delivery.Rejected || len(f.pending()) != 0 {
			t.Fatalf("Send = %+v, %v", delivery, err)
		}
	})

	t.Run("on drain", func(t *testing.T) {
		t.Parallel()
		f := newFixture(t)
		var out bytes.Buffer
		f.box.Out = &out
		f.journal(f.add(terminal, "transition-1", settled), f.add(terminal, "transition-2"))

		report, err := f.drain(outbox.HaltOnFailure)
		if err != nil || report != (outbox.Report{Acknowledged: 2}) {
			t.Fatalf("Drain = %+v, %v", report, err)
		}
		want := "settled run_terminal:" + runID + ":transition-1 (" + runID + " transition-1) as settled\n" +
			"replayed run_terminal:" + runID + ":transition-2 (" + runID + " transition-2) as accepted\n"
		if out.String() != want {
			t.Fatalf("out = %q", out.String())
		}
	})
}
