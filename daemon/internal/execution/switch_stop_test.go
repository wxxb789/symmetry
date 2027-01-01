package execution_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/contractfake"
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
	statetest.StopWriter(t, f.store, state.WorktreeRelease{
		WorktreeID: successor.WorktreeID, OwnerRunID: successor.RunID, ClaimID: successor.ClaimID,
		OSMechanism: "windows_job_object", Pid: 7,
	})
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

// The serve tick can drain a switch receipt while `workroom switch` is still
// sending it. Both deliveries carry the journaled bytes and settle once.
func TestSwitchReceiptsSurviveAnOverlappingDrain(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	ctx := context.Background()
	stop, _ := f.switchStop()
	release := f.release()
	fidelity := map[string]any{"converted": false, "installed": false, "loaded": false, "resumed": nil, "seeded_target_session_id": nil,
		"losses": map[string]any{"encrypted_thinking_stripped": 0, "role_flattened": 0, "aborted_partial_tool": 0,
			"truncated_tool_output": 0, "fallback_constructed_context": 0}}
	completionBody, err := json.Marshal(map[string]any{
		"schema_version": "symmetry.v2.switch_completion", "switch_id": switchID, "outcome": "completed", "fidelity": fidelity,
		"stop_proof": map[string]any{"run_id": release.OwnerRunID, "claim_id": release.ClaimID, "os_mechanism": release.OSMechanism, "wait_stopped": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	completions, err := f.box.Journal(ctx, outbox.SwitchCompletion(switchID, completionBody))
	if err != nil {
		t.Fatal(err)
	}
	entries := []outbox.Entry{stop, completions[0]}

	var mu sync.Mutex
	sent := map[string][]string{}
	// Each route answers only once both senders are inside it.
	gate := func(method, path, schema, kind string, reply controltest.Reply) {
		var arrived int
		both := make(chan struct{})
		f.ctl.Handle(method, path, schema, func(request contractfake.Request) (int, []byte) {
			mu.Lock()
			sent[kind] = append(sent[kind], string(request.Body))
			if arrived++; arrived == 2 {
				close(both)
			}
			mu.Unlock()
			select {
			case <-both:
			case <-time.After(10 * time.Second):
				return 500, nil
			}
			return reply.Status, reply.Body
		})
	}
	gate("PUT", "/api/v2/receipts/stop-proof/"+switchID, "receipts", "stop", controltest.JSON(200, map[string]any{"kind": "stop_proof", "id": switchID, "replayed": false, "outcome": "accepted"}))
	gate("PUT", "/api/v2/receipts/switch-completion/"+switchID, "switch-completion", "completion",
		controltest.JSON(200, map[string]any{"switch_id": switchID, "replayed": false, "state": "completed", "fidelity": fidelity}))

	var wg sync.WaitGroup
	errs := make(chan error, 3)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for _, entry := range entries {
			_, err := f.box.Send(ctx, entry)
			errs <- err
		}
	}()
	_, drainErr := f.box.Drain(ctx, outbox.SkipOnFailure)
	wg.Wait()
	errs <- drainErr
	for range 3 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	for kind, bodies := range sent {
		if len(bodies) != 2 || bodies[0] != bodies[1] {
			t.Errorf("%s bodies = %q", kind, bodies)
		}
	}
	if pending, err := f.store.PendingOutboxCount(ctx); err != nil || pending != 0 {
		t.Fatalf("pending = %d, %v", pending, err)
	}
	if f.lock() != nil || f.release().AcknowledgedAt.IsZero() {
		t.Fatalf("lock = %+v, release = %+v", f.lock(), f.release())
	}
}
