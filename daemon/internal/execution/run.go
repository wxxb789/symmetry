package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/agentswitch"
	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/outbox"
	"github.com/wxxb789/symmetry/daemon/internal/proc"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/supervise"
	"github.com/wxxb789/symmetry/daemon/internal/worktreeid"
)

// Run is one admitted Run owned by this process. It holds the admission guard
// and renews the lease until its terminal is decided. It is not safe for
// concurrent use.
type Run struct {
	*control.AdmittedRun

	engine   *Engine
	renewal  *leaseRenewal
	unguard  func()
	worktree *worktreeid.Identity
	started  bool
	// barrierUp records that no child ever existed although the launch barrier
	// could not be lowered again.
	barrierUp bool
	settled   bool
	closed    bool
}

// Writer reports whether the Run holds the Writer Lock of its worktree.
func (r *Run) Writer() bool { return r.AccessMode == "writer" }

// Started reports whether Supervise created the Run's process tree. A writer that never
// started is settled through NoLaunchStop by Settle or Close, whatever the
// caller asks for.
func (r *Run) Started() bool { return r.started }

// unlaunchedWriter holds a Writer Lock that no Stop Proof can ever free.
func (r *Run) unlaunchedWriter() bool { return r.Writer() && !r.started }

// Worktree resolves the registered checkout the writer Run occupies.
func (r *Run) Worktree(ctx context.Context) (worktreeid.Identity, error) {
	if r.worktree != nil {
		return *r.worktree, nil
	}
	identity, err := r.engine.WriterWorktree(ctx, r.LocalWorktreeID)
	if err != nil {
		return worktreeid.Identity{}, err
	}
	r.worktree = &identity
	return identity, nil
}

// Process is the one process tree a caller wants run for a Run.
type Process struct {
	Plan supervise.Plan
	// AfterExit runs once the supervisor returns and, for a writer, before the
	// Stop Proof is journaled: the last local work done under the Writer Lock.
	// Its error fails the launch but never suppresses the stop.
	AfterExit func(supervise.Outcome, error) error
	// LeaseEndsAtExit stops lease renewal with the process tree, for a caller
	// whose remaining work needs no live lease.
	LeaseEndsAtExit bool
}

// Exit is what one supervised process established.
type Exit struct {
	supervise.Outcome
	// Evidence is the post-stop worktree state of a writer. EvidenceErr never
	// blocks release; unpublished evidence stays journaled for replay.
	Evidence    agentswitch.GitSnapshot
	EvidenceErr error
}

// Supervise runs the Run's one process tree; a second one is refused. For a writer it raises the launch
// barrier first; after the exit it either lowers the barrier (no child existed)
// or journals the Stop Proof and then captures evidence.
func (r *Run) Supervise(ctx context.Context, process Process) (Exit, error) {
	if r.started {
		return Exit{}, errors.New("run already has its one supervised process tree")
	}
	var identity worktreeid.Identity
	if r.Writer() {
		var err error
		if identity, err = r.Worktree(ctx); err != nil {
			return Exit{}, err
		}
		if err := r.engine.Store.SetWriterLaunch(ctx, identity.WorktreeID, r.RunID, r.ClaimID, true); err != nil {
			return Exit{}, fmt.Errorf("fence writer launch: %w", err)
		}
	}
	// Assume a child until the supervisor says otherwise, so an abnormal unwind
	// can never settle a launching Run as never started.
	r.started = true
	superviseRun := supervise.Run
	if r.engine.superviseRun != nil {
		superviseRun = r.engine.superviseRun
	}
	outcome, runErr := superviseRun(ctx, process.Plan)
	exit := Exit{Outcome: outcome}
	r.started = runErr == nil || outcome.Pid != 0
	if process.LeaseEndsAtExit {
		_ = r.renewal.Stop() // Close reports the loop's error.
	}
	err := runErr
	if process.AfterExit != nil {
		if hookErr := process.AfterExit(outcome, runErr); hookErr != nil {
			err = errors.Join(err, hookErr)
		}
	}
	if !r.started {
		if r.Writer() {
			cleanupCtx, cancel := supervise.Detached(ctx)
			defer cancel()
			if barrierErr := r.engine.Store.SetWriterLaunch(cleanupCtx, identity.WorktreeID, r.RunID, r.ClaimID, false); barrierErr != nil {
				r.barrierUp = true
				err = errors.Join(err, barrierErr)
			}
		}
		return exit, err
	}
	if !outcome.Proof.Proven {
		return exit, errors.Join(err, fmt.Errorf("prove supervised run stopped: no OS stop proof: %w", state.ErrWorktreeReleaseNotProven))
	}
	if r.Writer() {
		cleanupCtx, cancel := supervise.Detached(ctx)
		defer cancel()
		release, stopErr := r.recordStop(cleanupCtx, outcome.Proof, identity)
		if stopErr != nil {
			return exit, errors.Join(err, stopErr)
		}
		// Capture has its own bound: it runs many Git processes, and what the
		// Stop Proof journal spent must not shorten it.
		captureCtx, cancelCapture := context.WithTimeout(context.WithoutCancel(ctx), evidenceBudget)
		defer cancelCapture()
		exit.Evidence, exit.EvidenceErr = r.engine.reconcileEvidence(captureCtx, &release)
	}
	return exit, err
}

// recordStop journals the OS evidence first. Diff capture and delivery are a
// separate concern and cannot suppress Stop. Every writer stop, interactive or
// GDD, owes Diff evidence (EvidencePending): architecture-refactor-v2 section 2
// Pillar C item 4 puts evidence capture in the chain of every Run, and Goal
// 0049b requires the projection from any writer Run.
func (r *Run) recordStop(ctx context.Context, proof proc.StopProof, identity worktreeid.Identity) (state.WorktreeRelease, error) {
	release := state.WorktreeRelease{
		WorktreeID: identity.WorktreeID, OwnerRunID: r.RunID, ClaimID: r.ClaimID,
		OSMechanism: proof.OSMechanism, Pid: proof.Pid, TaskID: r.TaskID,
		EvidencePending: true, WorktreePath: identity.Toplevel,
	}
	// The proof exists only in this process. The write is idempotent, so retry
	// it while the detached context lasts.
	var err error
	for attempt := 1; ; attempt++ {
		if err = r.engine.Store.RecordWriterStop(ctx, release); err == nil {
			return release, nil
		}
		if attempt == stopJournalAttempts || ctx.Err() != nil {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Duration(attempt) * stopJournalBackoff):
		}
	}
	slog.Error("Stop Proof lost: the Writer Lock stays held", "run_id", r.RunID, "claim_id", r.ClaimID,
		"worktree_id", identity.WorktreeID, "os_mechanism", proof.OSMechanism, "pid", proof.Pid, "error", err)
	return release, fmt.Errorf("journal writer stop: %w", err)
}

const stopJournalAttempts = 4

// evidenceBudget bounds the post-stop capture of a live writer.
const evidenceBudget = 30 * time.Second

// stopJournalBackoff grows linearly between attempts to journal one Stop Proof.
var stopJournalBackoff = 100 * time.Millisecond

// Release frees the Writer Lock against the journaled Stop Proof; without one
// it fails and the lock stays held. It does nothing for a readonly Run, or for a
// writer that never started, whose lock only NoLaunchStop frees.
func (r *Run) Release(ctx context.Context) error {
	if !r.Writer() || !r.started {
		return nil
	}
	cleanupCtx, cancel := supervise.Detached(ctx)
	defer cancel()
	err := r.engine.releaseWriter(cleanupCtx, r.LocalWorktreeID, r.RunID, r.ClaimID)
	// A switch owns the source Run's End once its stop fence exists: report the
	// refusal without submitting a competing terminal.
	var rejection *control.APIError
	if errors.As(err, &rejection) && rejection.Status == http.StatusConflict && rejection.Code == string(gen.ErrorSwitchInProgress) {
		r.HandOffTerminal()
	}
	return err
}

// Terminal is one fenced Run terminal transition.
type Terminal struct {
	State        string
	TransitionID string
	// ExitCode selects the kind of terminal. Set, it is a GDD stage terminal:
	// the code is the outcome and the row takes the outbox's GDD identity, which
	// effect settlement deduplicates against. Nil is a Run terminal sent with the
	// run token.
	ExitCode *int
}

// HandOffTerminal records that another durable owner (an outbox effect binding
// or a switch) settles this Run, and ends lease renewal. A writer that never
// started cannot be handed off: Close still settles it through NoLaunchStop.
func (r *Run) HandOffTerminal() {
	if r.unlaunchedWriter() {
		return
	}
	r.decide()
}

// decide fixes the Run's one terminal decision.
func (r *Run) decide() {
	r.settled = true
	_ = r.renewal.Stop() // Close reports the loop's error.
}

// Settle journals and sends the Run's terminal. Only the first decision counts:
// later calls, and calls after HandOffTerminal, do nothing. An unaccepted row
// stays pending for replay with the same transition ID and bytes. A writer that
// never started ignores terminal and settles through NoLaunchStop.
func (r *Run) Settle(ctx context.Context, terminal Terminal) error {
	if r.settled {
		return nil
	}
	r.decide()
	if r.unlaunchedWriter() {
		return r.settleUnlaunched(ctx)
	}
	var message outbox.Message
	var err error
	if terminal.ExitCode != nil {
		message, err = outbox.GddTerminal(r.RunID, r.ClaimID, terminal.TransitionID, terminal.State, *terminal.ExitCode)
	} else {
		message, err = terminalMessage(r.AdmittedRun, terminal.TransitionID, terminal.State)
	}
	if err != nil {
		return err
	}
	cleanupCtx, cancel := supervise.Detached(ctx)
	defer cancel()
	entry, err := r.engine.journalTerminal(cleanupCtx, message)
	if err != nil {
		return err
	}
	return r.engine.sendTerminal(cleanupCtx, r.RunID, entry)
}

// Close ends this process's ownership of the Run and joins a lease renewal
// failure into err. A Run without a decided terminal is settled here: through
// NoLaunchStop if it never started, otherwise with unfinished. Calling Close
// again returns err unchanged.
func (r *Run) Close(ctx context.Context, err error, unfinished Terminal) error {
	if r.closed {
		return err
	}
	r.closed = true
	defer r.unguard()
	if renewalErr := r.renewal.Stop(); renewalErr != nil {
		err = errors.Join(err, fmt.Errorf("lease renewal: %w", renewalErr))
	}
	if r.settled {
		return err
	}
	if !r.started {
		r.settled = true
		return errors.Join(err, r.settleUnlaunched(ctx))
	}
	if settleErr := r.Settle(ctx, unfinished); settleErr != nil {
		err = errors.Join(err, fmt.Errorf("settle unfinished run: %w", settleErr))
	}
	return err
}

func (r *Run) settleUnlaunched(ctx context.Context) error {
	cleanupCtx, cancel := supervise.Detached(ctx)
	defer cancel()
	return r.engine.settleNeverLaunched(cleanupCtx, r.AdmittedRun, r.barrierUp)
}

func terminalMessage(admitted *control.AdmittedRun, transitionID, terminalState string) (outbox.Message, error) {
	body, err := json.Marshal(gen.TerminalTransition{
		SchemaVersion: "symmetry.v2.terminal_transition",
		ClaimId:       admitted.ClaimID,
		TransitionId:  transitionID,
		State:         terminalState,
	})
	if err != nil {
		return outbox.Message{}, fmt.Errorf("encode terminal transition: %w", err)
	}
	return outbox.Terminal(admitted.RunID, transitionID, body).As(admitted.RunToken), nil
}

func (e *Engine) journalTerminal(ctx context.Context, message outbox.Message) (outbox.Entry, error) {
	entries, err := e.Receipts.Journal(ctx, message)
	if err != nil {
		return outbox.Entry{}, fmt.Errorf("journal terminal transition: %w", err)
	}
	return entries[0], nil
}

func (e *Engine) sendTerminal(ctx context.Context, runID string, entry outbox.Entry) error {
	if _, err := e.Receipts.Send(ctx, entry); err != nil {
		return fmt.Errorf("settle run %s (journaled for replay): %w", runID, err)
	}
	return nil
}
