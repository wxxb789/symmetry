package execution

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"sync"

	"github.com/wxxb789/symmetry/daemon/internal/oslock"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

// LaunchStore is the part of Store that finding stranded writers needs.
type LaunchStore interface {
	Path() string
	LaunchingAdmissions(ctx context.Context) ([]state.AdmissionJournal, error)
}

// StrandedWriter is a writer launch with no live owner and no Stop Fact. No
// process identity is journaled, so a later process cannot prove its tree gone:
// the Writer Lock stays held until an operator forfeits the instance.
type StrandedWriter struct {
	WorktreeID, RunID, ClaimID, StateDir string
}

// String is the operator report of status, recover and the log.
func (w StrandedWriter) String() string {
	return fmt.Sprintf("stranded writer: worktree %s run %s claim %s has no Stop Proof, so its Writer Lock stays held. "+
		"Confirm that no process of the run is still writing, then reset the instance as "+
		"docs/runbooks/symmetryd-onboarding.md section 6.1 says: stop symmetryd, forfeit this instance in Control, "+
		"delete the state directory %s and run symmetryd enroll --re-enroll --instance-id <instance-id>.",
		w.WorktreeID, w.RunID, w.ClaimID, w.StateDir)
}

// StrandedWriters lists the launching admissions whose admission guard no live
// owner holds. It changes nothing.
func StrandedWriters(ctx context.Context, store LaunchStore) ([]StrandedWriter, error) {
	launching, err := store.LaunchingAdmissions(ctx)
	if err != nil || len(launching) == 0 {
		return nil, err
	}
	dir := filepath.Dir(store.Path())
	var stranded []StrandedWriter
	var failures []error
	for _, candidate := range launching {
		guard, err := oslock.Acquire(admissionGuardPath(store.Path(), candidate.Selection), oslock.NonBlocking)
		if errors.Is(err, oslock.ErrHeld) {
			continue
		}
		if err != nil {
			failures = append(failures, err)
			continue
		}
		// The owner may have journaled its stop between the list and the guard.
		current, err := store.LaunchingAdmissions(ctx)
		_ = guard.Release()
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if slices.ContainsFunc(current, func(a state.AdmissionJournal) bool { return a.ClaimID == candidate.ClaimID }) {
			stranded = append(stranded, StrandedWriter{
				WorktreeID: candidate.WorktreeID, RunID: candidate.RunID, ClaimID: candidate.ClaimID, StateDir: dir,
			})
		}
	}
	return stranded, errors.Join(failures...)
}

// strandedLogged holds the claims already logged by this process, so the
// heartbeat warns once per stranded writer instead of on every tick.
var strandedLogged sync.Map

// reportStrandedWriters logs each stranded writer once per process and, when
// out is set (status, recover), writes every one of them there.
func (e *Engine) reportStrandedWriters(ctx context.Context, out io.Writer) error {
	stranded, err := StrandedWriters(ctx, e.Store)
	for _, writer := range stranded {
		if _, seen := strandedLogged.LoadOrStore(writer.ClaimID, struct{}{}); !seen {
			slog.Warn(writer.String())
		}
		if out != nil {
			if _, writeErr := fmt.Fprintln(out, writer); writeErr != nil {
				return errors.Join(err, writeErr)
			}
		}
	}
	return err
}

func (e *Engine) launchingAdmission(ctx context.Context, claimID string) (state.AdmissionJournal, bool, error) {
	launching, err := e.Store.LaunchingAdmissions(ctx)
	if err != nil {
		return state.AdmissionJournal{}, false, err
	}
	i := slices.IndexFunc(launching, func(a state.AdmissionJournal) bool { return a.ClaimID == claimID })
	if i < 0 {
		return state.AdmissionJournal{}, false, nil
	}
	return launching[i], true, nil
}
