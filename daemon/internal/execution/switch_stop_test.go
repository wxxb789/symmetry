package execution_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/outbox"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/controltest"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

const switchID = "0193ad10-0000-7000-8000-0000000000e1"

// switchStop journals the stop proof of a switch whose source writer stopped.
func (f *fixture) switchStop() (outbox.Entry, []byte) {
	f.t.Helper()
	ctx := context.Background()
	release := f.stoppedWriter(nil)
	if err := f.store.RecordSwitchSeedAttempt(ctx, state.SwitchSeedAttempt{
		SwitchID: switchID, StagingDir: f.t.TempDir(), TargetKind: "codex", State: "staged",
		LocalWorktreeID: release.WorktreeID, FromRunID: release.OwnerRunID, ClaimID: release.ClaimID,
	}); err != nil {
		f.t.Fatal(err)
	}
	body := []byte(fmt.Sprintf(`{"schema_version":"symmetry.v2.switch_receipt","switch_id":%q,`+
		`"stop_proof":{"run_id":%q,"claim_id":%q,"os_mechanism":%q,"wait_stopped":true},`+
		`"fidelity":{"converted":false,"installed":false,"loaded":false,"losses":[]}}`,
		switchID, release.OwnerRunID, release.ClaimID, release.OSMechanism))
	entries, err := f.box.Journal(ctx, outbox.StopProof(switchID, body))
	if err != nil {
		f.t.Fatal(err)
	}
	return entries[0], body
}

func (f *fixture) acceptStopProof(replies ...controltest.Reply) {
	accepted := controltest.JSON(200, map[string]any{"kind": "stop_proof", "id": switchID, "replayed": false, "outcome": "accepted"})
	f.ctl.Handle("PUT", "/api/v2/receipts/stop-proof/"+switchID, "receipts", controltest.Script(append(replies, accepted)...))
}

func TestSwitchStopReleasesLocallyOnlyOnceControlAcceptsIt(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	f.acceptStopProof(controltest.Error(409, gen.ErrorStopProofMismatch))
	entry, _ := f.switchStop()

	if _, err := f.box.Send(ctx, entry); err == nil {
		t.Fatal("rejected stop proof reported as delivered")
	}
	if f.lock() == nil || !f.release().AcknowledgedAt.IsZero() {
		t.Fatalf("rejected proof released locally: %+v", f.lock())
	}

	f.restart()
	report, err := f.box.Drain(ctx, outbox.HaltOnFailure)
	if err != nil || report.Pending != 0 {
		t.Fatalf("drain = %+v, %v", report, err)
	}
	if f.lock() != nil || f.release().AcknowledgedAt.IsZero() {
		t.Fatalf("accepted proof kept the lock: %+v", f.lock())
	}
	// A successor can take the worktree and release it again.
	successor := statetest.AdmitWriter(t, f.store, state.AdmissionJournal{WorktreeID: f.worktree.WorktreeID}, "successor-run")
	if err := f.store.SetWriterLaunch(ctx, successor.WorktreeID, successor.RunID, successor.ClaimID, true); err != nil {
		t.Fatal(err)
	}
	if err := f.store.RecordWriterStop(ctx, state.WorktreeRelease{
		WorktreeID: successor.WorktreeID, OwnerRunID: successor.RunID, ClaimID: successor.ClaimID,
		OSMechanism: "windows_job_object", Pid: 7,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSwitchStopSettlementFailsClosedOnEnrollmentScope(t *testing.T) {
	t.Parallel()
	for name, scope := range map[string]string{"missing": "", "mismatched": "another-scope"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.acceptStopProof()
			f.switchStop()
			f.engine.EnrollmentScope = scope

			// Control accepts the proof; the local settlement refuses it.
			report, err := f.box.Drain(context.Background(), outbox.HaltOnFailure)
			if err == nil || report.Pending != 1 || (scope != "" && !errors.Is(err, state.ErrEnrollmentScopeMismatch)) {
				t.Fatalf("drain = %+v, %v", report, err)
			}
			if f.lock() == nil || !f.release().AcknowledgedAt.IsZero() {
				t.Fatal("local release or lock changed")
			}
		})
	}
}
