package outbox_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/outbox"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/controltest"
)

const actionKey = "action-key-1"

// settlingEffect journals an effect bound to runID and routes the terminal its
// settlement in terminalState would append.
func (f *fixture) settlingEffect(terminalState string, replies ...controltest.Reply) (entry outbox.Entry, terminalID string) {
	f.t.Helper()
	terminalID = outbox.EffectTerminalID(actionKey, runID, terminalState)
	f.add(terminal, terminalID, controltest.JSON(200, terminalReceipt(terminalID, terminalState, false)))
	return f.journal(f.add(effect, actionKey, replies...).Settling(runID, claimID))[0], terminalID
}

// binding returns the durable settlement binding of the effect.
func (f *fixture) binding() *state.ExternalEffectJournal {
	f.t.Helper()
	journal, err := f.store.GetExternalEffectJournal(context.Background(), "gdd_settlement:"+actionKey)
	if err != nil {
		f.t.Fatal(err)
	}
	return journal
}

func (f *fixture) assertTerminal(terminalID, terminalState string, exitCode int) {
	f.t.Helper()
	sent := f.sent(terminalID)
	if len(sent) != 1 {
		f.t.Fatalf("terminal deliveries = %d", len(sent))
	}
	var body struct {
		State   string `json:"state"`
		Outcome struct {
			ExitCode int `json:"exit_code"`
		} `json:"outcome"`
	}
	if err := json.Unmarshal(sent[0].Body, &body); err != nil || body.State != terminalState || body.Outcome.ExitCode != exitCode {
		f.t.Fatalf("terminal = %s", sent[0].Body)
	}
}

// Control's disposition decides the bound Run's terminal, which is journaled
// before the effect row retires and delivered by the same drain.
func TestEffectDispositionSettlesTheBoundRun(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		replies  []controltest.Reply
		state    string
		exitCode int
		want     outbox.Report
	}{
		{name: "accepted", state: "succeeded", want: outbox.Report{Acknowledged: 3}},
		{name: "schema rejected", state: "failed", exitCode: 1, want: outbox.Report{Acknowledged: 2},
			replies: []controltest.Reply{controltest.Error(400, "schema_invalid")}},
		{name: "wrong instance", state: "failed", exitCode: 1, want: outbox.Report{Acknowledged: 2},
			replies: []controltest.Reply{controltest.Error(403, "host_instance_mismatch")}},
		{name: "ownership lost", state: "failed", exitCode: 1, want: outbox.Report{Acknowledged: 2},
			replies: []controltest.Reply{controltest.Error(409, "ownership_lost")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			_, terminalID := f.settlingEffect(tc.state, tc.replies...)
			f.journal(f.add(effect, "action-later"))
			f.restart()

			report, err := f.drain(outbox.HaltOnFailure)
			if report != tc.want {
				t.Fatalf("Drain = %+v, %v", report, err)
			}
			if rejected := tc.state == "failed"; rejected != (err != nil) ||
				(rejected && !strings.Contains(err.Error(), "retired permanently rejected")) {
				t.Fatalf("error = %v", err)
			}
			f.assertTerminal(terminalID, tc.state, tc.exitCode)
			if got := f.binding(); got.Phase != state.EffectPhaseSettled || got.State != tc.state {
				t.Fatalf("binding = %+v", got)
			}
		})
	}
}

func TestEffectStaysUnsettledWithoutADisposition(t *testing.T) {
	t.Parallel()
	oversized := controltest.Reply{Status: 403, Body: bytes.Repeat([]byte(" "), 9<<20)}
	cases := map[string]controltest.Reply{
		"server error":                  unavailable(),
		"unauthorized":                  controltest.Error(401, "unauthorized"),
		"credential needs refresh":      controltest.Error(403, "credential_expired"),
		"unreadable forbidden response": oversized,
	}
	for name, refusal := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			_, terminalID := f.settlingEffect("succeeded", refusal)

			report, err := f.drain(outbox.HaltOnFailure)
			if err == nil || report != (outbox.Report{Pending: 1}) {
				t.Fatalf("Drain = %+v, %v", report, err)
			}
			if got := f.binding(); got.Phase != "pending_receipt" || len(f.sent(terminalID)) != 0 {
				t.Fatalf("settled without a disposition: %+v", got)
			}

			f.box.Token = "rotated-token"
			if report, err := f.drain(outbox.HaltOnFailure); err != nil || report.Pending != 0 {
				t.Fatalf("second drain = %+v, %v", report, err)
			}
			if got := f.sent(actionKey)[1].Header.Get("authorization"); got != "Bearer rotated-token" {
				t.Fatalf("authorization = %q", got)
			}
			f.assertTerminal(terminalID, "succeeded", 0)
		})
	}
}

// Whichever step of the settlement fails, the effect stays pending and the
// retry journals the identical terminal once.
func TestInterruptedSettlementIsRetriedWithoutASecondTerminal(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"terminal cannot be journaled": `CREATE TRIGGER crash BEFORE INSERT ON outbox
			WHEN new.kind LIKE 'terminal_transition:%' BEGIN SELECT RAISE(ABORT, 'crash'); END`,
		"binding cannot be closed": `CREATE TRIGGER crash BEFORE UPDATE ON external_effect_journals
			BEGIN SELECT RAISE(ABORT, 'crash'); END`,
	}
	for name, fault := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			entry, terminalID := f.settlingEffect("succeeded")
			f.exec(fault)

			if delivery, err := f.box.Send(context.Background(), entry); err == nil || delivery.Retired {
				t.Fatalf("Send = %+v, %v", delivery, err)
			}
			if got := f.binding(); got.Phase != "pending_receipt" || f.pending()[0].ID != "gdd-effect:"+actionKey {
				t.Fatalf("binding = %+v, rows = %v", got, f.pending())
			}
			f.exec(`DROP TRIGGER crash`)
			if report, err := f.drain(outbox.HaltOnFailure); err != nil || report.Pending != 0 {
				t.Fatalf("Drain = %+v, %v", report, err)
			}
			f.assertTerminal(terminalID, "succeeded", 0)
		})
	}
}

func TestSettlementBindingIsDurableBeforeTheEffectRow(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.exec(`CREATE TRIGGER crash BEFORE INSERT ON outbox BEGIN
		SELECT RAISE(ABORT, 'no binding') WHERE NOT EXISTS (
			SELECT 1 FROM external_effect_journals WHERE phase = 'pending_receipt');
		SELECT RAISE(ABORT, 'row refused');
	END`)
	_, err := f.box.Journal(context.Background(), f.add(effect, actionKey).Settling(runID, claimID))
	if err == nil || !strings.Contains(err.Error(), "row refused") {
		t.Fatalf("Journal = %v", err)
	}
	if got := f.binding(); got.Phase != state.EffectPhaseSettled || got.State != "failed" {
		t.Fatalf("binding of an unjournaled effect = %+v", got)
	}
}

// Publication readback journals under the bare action key.
func TestPublicationJournalDoesNotClobberTheSettlementBinding(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	_, terminalID := f.settlingEffect("succeeded")
	if err := f.store.UpsertExternalEffectJournal(context.Background(), state.ExternalEffectJournal{
		ActionKey: actionKey, Kind: "gdd_publication", Phase: state.EffectPhaseSettled, State: "succeeded",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.drain(outbox.HaltOnFailure); err != nil {
		t.Fatal(err)
	}
	f.assertTerminal(terminalID, "succeeded", 0)
}

func TestUnboundEffectRetiresWithoutATerminal(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.journal(f.add(effect, actionKey))
	if report, err := f.drain(outbox.HaltOnFailure); err != nil || report != (outbox.Report{Acknowledged: 1}) {
		t.Fatalf("Drain = %+v, %v", report, err)
	}
	if got := f.requested(); len(got) != 1 || f.binding() != nil {
		t.Fatalf("requests = %v", got)
	}
}

func TestSwitchStopIsSettledOnlyAfterControlAcceptsIt(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{stopProof, completion} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			failure := errors.New("local release failed")
			var settled [][]byte
			f.box.SettleSwitchStop = func(_ context.Context, _ string, body []byte) error {
				settled = append(settled, body)
				if len(settled) == 1 {
					return failure
				}
				return nil
			}
			f.journal(f.add(kind, "switch-a", unavailable()))

			if _, err := f.drain(outbox.HaltOnFailure); err == nil || len(settled) != 0 {
				t.Fatalf("settled before acceptance: %d, %v", len(settled), err)
			}
			if _, err := f.drain(outbox.HaltOnFailure); !errors.Is(err, failure) || len(f.pending()) != 1 {
				t.Fatalf("failed settlement: %v, pending = %d", err, len(f.pending()))
			}
			if report, err := f.drain(outbox.HaltOnFailure); err != nil || report.Pending != 0 {
				t.Fatalf("retry = %+v, %v", report, err)
			}
			sent := f.sent("switch-a")
			if len(sent) != 3 || len(settled) != 2 || !bytes.Equal(settled[1], sent[2].Body) {
				t.Fatalf("deliveries = %d, settlements = %d", len(sent), len(settled))
			}
		})
	}
}
