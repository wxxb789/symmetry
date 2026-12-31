package execution_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/wxxb789/symmetry/daemon/internal/agentswitch"
	"github.com/wxxb789/symmetry/daemon/internal/contractfake"
	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/controltest"
)

// reformat stands in for the egress scrubber with a visible byte-level change.
func reformat(indent string) func([]byte) ([]byte, error) {
	return func(raw []byte) ([]byte, error) {
		var out bytes.Buffer
		err := json.Indent(&out, raw, "", indent)
		return out.Bytes(), err
	}
}

func TestAdmitReservesTheWorktreeBeforeSending(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.engine.Scrub = reformat(" ")
	var sent []byte
	f.on(admitCall, func(request contractfake.Request) {
		sent = request.Body
		var body control.AdmitRequest
		if err := json.Unmarshal(request.Body, &body); err != nil {
			t.Error(err)
		}
		if id, err := uuid.Parse(body.ClaimID); err != nil || id.Version() != 7 {
			t.Errorf("claim id %q is not a UUIDv7", body.ClaimID)
		}
		pending := f.pendingAdmissions()
		if len(pending) != 1 || pending[0].ClaimID != body.ClaimID || !bytes.Equal(pending[0].Body, request.Body) {
			t.Errorf("journal before send = %+v, want the sent body", pending)
		}
		if lock := f.lock(); lock == nil || lock.ClaimID != body.ClaimID {
			t.Errorf("lock before send = %+v", lock)
		}
	})
	f.admit()
	if !bytes.Contains(sent, []byte("\n ")) {
		t.Fatalf("Control received unscrubbed bytes %s", sent)
	}
}

func TestAdmitRefusesAnOccupiedSelectionWithoutCallingControl(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*control.AdmitRequest){
		"same selection held by a live command": func(*control.AdmitRequest) {},
		"another request on the same worktree":  func(r *control.AdmitRequest) { r.RequestID = uuid.NewString() },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.admit()
			request := f.request()
			change(&request)

			_, err := f.engine.Admit(context.Background(), workroomID, request)
			if !errors.Is(err, agentswitch.ErrWorktreeBusy) {
				t.Fatalf("second admission error = %v", err)
			}
			// Recovery must neither rotate the live owner's token nor settle it.
			if _, err := f.engine.ReplayReleases(context.Background(), nil, 0); err != nil {
				t.Fatal(err)
			}
			if got := f.calls(); !slices.Equal(got, []string{admitCall}) || len(f.pendingAdmissions()) != 1 {
				t.Fatalf("calls = %v, journals = %d", got, len(f.pendingAdmissions()))
			}
		})
	}
}

func TestAdmitReplaysTheJournaledBytesAfterALostAck(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.engine.Scrub = reformat(" ")
	f.script(admitCall, controltest.Drop())
	if _, err := f.engine.Admit(context.Background(), workroomID, f.request()); err == nil {
		t.Fatal("a lost ACK must fail the admission")
	}

	f.restart()
	f.engine.Scrub = reformat("    ") // a replay must not rescrub the journal
	f.runToken = "run-token-rotated"
	run := f.admit()

	sent := f.requests(admitCall)
	if len(sent) != 2 || !bytes.Equal(sent[0].Body, sent[1].Body) {
		t.Fatalf("admission requests differ: %d", len(sent))
	}
	if run.RunID != runID || run.RunToken != "run-token-rotated" {
		t.Fatalf("run = %+v", run.AdmittedRun)
	}
	if lock := f.lock(); lock == nil || lock.OwnerRunID != runID {
		t.Fatalf("lock not bound to the run: %+v", lock)
	}
	_, read := f.store.Pools()
	var receipt []byte
	if err := read.QueryRow(`SELECT receipt FROM writer_admissions`).Scan(&receipt); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(receipt, []byte("run-token-rotated")) {
		t.Fatal("the run token was persisted")
	}
}

func TestAdmitDefinitiveFirstSendRefusalFreesOnlyItsReservation(t *testing.T) {
	t.Parallel()
	tooLong := string(bytes.Repeat([]byte("p"), 200))
	cases := []struct {
		name    string
		prepare func(*fixture, *control.AdmitRequest)
		kept    bool
	}{
		{name: "catalog refusal", prepare: func(f *fixture, _ *control.AdmitRequest) {
			f.script(admitCall, controltest.Error(409, gen.ErrorBindingMismatch))
		}},
		{name: "local schema refusal", prepare: func(_ *fixture, r *control.AdmitRequest) { r.TargetAgentProfile = tooLong }},
		{name: "server failure", kept: true, prepare: func(f *fixture, _ *control.AdmitRequest) {
			f.script(admitCall, controltest.Error(503, gen.ErrorEnrollmentRateLimited))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			request := f.request()
			tc.prepare(f, &request)

			if _, err := f.engine.Admit(context.Background(), workroomID, request); err == nil {
				t.Fatal("refused admission succeeded")
			}
			if kept := len(f.pendingAdmissions()) == 1; kept != tc.kept || (f.lock() != nil) != tc.kept {
				t.Fatalf("journal kept = %v, lock = %+v, want kept %v", kept, f.lock(), tc.kept)
			}
		})
	}
}

func TestAdmitRefusesAScrubberThatChangesTheSelection(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.engine.Scrub = func(raw []byte) ([]byte, error) {
		return bytes.ReplaceAll(raw, []byte("codex"), []byte("[REDACTED]")), nil
	}
	if _, err := f.engine.Admit(context.Background(), workroomID, f.request()); err == nil {
		t.Fatal("altered admission accepted")
	}
	if len(f.calls()) != 0 || f.lock() != nil {
		t.Fatalf("calls = %v, lock = %+v", f.calls(), f.lock())
	}
}

func TestExpiredAdmissionReplayIsSettledAsNeverLaunched(t *testing.T) {
	t.Parallel()
	cases := map[string]func(*testing.T, *fixture){
		"live command": func(t *testing.T, f *fixture) {
			f.runToken = ""
			if run, err := f.engine.Admit(context.Background(), workroomID, f.request()); err == nil || run != nil {
				t.Fatalf("expired admission returned run %v, error %v", run, err)
			}
		},
		"recovery": func(t *testing.T, f *fixture) {
			f.script(admitCall, controltest.Drop())
			_, _ = f.engine.Admit(context.Background(), workroomID, f.request())
			f.restart()
			f.runToken = ""
			if settled, err := f.engine.ReplayReleases(context.Background(), nil, 0); err != nil || settled != 1 {
				t.Fatalf("recovery settled %d, error %v", settled, err)
			}
		},
	}
	for name, expire := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			expire(t, f)

			calls := f.calls()
			if got := calls[len(calls)-2:]; !slices.Equal(got, []string{terminalCall, noLaunchCall}) {
				t.Fatalf("calls = %v", calls)
			}
			if f.lock() != nil || len(f.pendingAdmissions()) != 0 {
				t.Fatalf("lock = %+v, journals = %d", f.lock(), len(f.pendingAdmissions()))
			}
		})
	}
}
