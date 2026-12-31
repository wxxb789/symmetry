package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"

	"github.com/google/uuid"
	"github.com/wxxb789/symmetry/daemon/internal/agentswitch"
	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/oslock"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/supervise"
	"github.com/wxxb789/symmetry/daemon/internal/worktreeid"
)

// Admit journals a fresh claim, reserves the physical worktree, admits one Run
// on Control and starts its lease renewal. The caller must Close the Run.
func (e *Engine) Admit(ctx context.Context, workroomID string, req control.AdmitRequest) (*Run, error) {
	selection := workroomID + ":" + req.RequestID + ":" + req.TargetAgentProfile + ":" + req.LocalWorktreeID
	guard, err := e.admissionGuard(selection)
	if errors.Is(err, oslock.ErrHeld) {
		return nil, agentswitch.ErrWorktreeBusy
	}
	if err != nil {
		return nil, err
	}
	unguard := func() { _ = guard.Release() }
	admitted, err := e.reserveAndAdmit(ctx, workroomID, selection, req)
	if err != nil {
		unguard()
		return nil, err
	}
	return &Run{AdmittedRun: admitted, engine: e, renewal: e.startLeaseRenewal(ctx, admitted), unguard: unguard}, nil
}

// The OS guard prevents another daemon command or recovery tick from rotating a
// live owner's token. SQLite, not this process-scoped guard, owns occupancy.
func (e *Engine) admissionGuard(selection string) (*oslock.Lock, error) {
	return oslock.Acquire(admissionGuardPath(e.Store.Path(), selection), oslock.NonBlocking)
}

func admissionGuardPath(statePath, selection string) string {
	return oslock.KeyPath(filepath.Dir(statePath), "writer-admission", selection)
}

func (e *Engine) reserveAndAdmit(ctx context.Context, workroomID, selection string, req control.AdmitRequest) (*control.AdmittedRun, error) {
	claimID, err := uuid.NewV7()
	if err != nil {
		return nil, fmt.Errorf("mint admission claim: %w", err)
	}
	req.ClaimID = claimID.String()
	raw, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	body, err := e.Scrub(raw)
	if err != nil {
		return nil, err
	}
	var scrubbed control.AdmitRequest
	if err := json.Unmarshal(body, &scrubbed); err != nil || scrubbed != req {
		return nil, errors.New("scrubbed admission changed its identity or request selection")
	}
	journal, err := e.Store.ReserveAdmission(ctx, state.AdmissionJournal{
		ClaimID: req.ClaimID, WorkroomID: workroomID, WorktreeID: req.LocalWorktreeID, Selection: selection, Body: body,
	})
	if errors.Is(err, state.ErrWorktreeClaimed) {
		return nil, fmt.Errorf("%w: %v", agentswitch.ErrWorktreeBusy, err)
	}
	if err != nil {
		return nil, err
	}
	admitted, err := e.deliverAdmission(ctx, journal)
	if err != nil {
		return nil, err
	}
	if admitted.RunToken == "" {
		// An expired admission replay names only the Run identity for recovery,
		// never authority to launch a new process. Settle it as unstarted and
		// refuse this live attempt instead of handing it to the caller.
		settleErr := e.settleNeverLaunched(ctx, admitted, false)
		return nil, errors.Join(fmt.Errorf("admitted run %s expired before launch", admitted.RunID), settleErr)
	}
	return admitted, nil
}

func (e *Engine) deliverAdmission(ctx context.Context, a state.AdmissionJournal) (*control.AdmittedRun, error) {
	admitted, err := e.Control.AdmitWorkroomRequestBody(ctx, e.Token, a.WorkroomID, a.Body)
	if err != nil {
		if a.RunID == "" && isDefinitiveAdmissionRefusal(err, a.Fresh) {
			cleanupCtx, cancel := supervise.Detached(ctx)
			defer cancel()
			return nil, errors.Join(err, e.Store.RefuseAdmission(cleanupCtx, a))
		}
		return nil, fmt.Errorf("admit claim %s (journaled): %w", a.ClaimID, err)
	}
	var req control.AdmitRequest
	if err := json.Unmarshal(a.Body, &req); err != nil {
		return nil, fmt.Errorf("decode journaled admission: %w", err)
	}
	writer := admitted.AccessMode == "writer"
	if admitted.WorkroomID != a.WorkroomID || admitted.ClaimID != a.ClaimID ||
		(a.RunID != "" && (admitted.RunID != a.RunID || !writer)) ||
		(req.RequestID != "" && admitted.ExecutionRequestID != req.RequestID) ||
		(req.TargetAgentProfile != "" && admitted.TargetAgentProfile != req.TargetAgentProfile) ||
		(writer && (a.WorktreeID == "" || admitted.LocalWorktreeID != a.WorktreeID)) {
		return nil, errors.New("Control admission receipt does not match its journaled claim and reservation")
	}
	// Never write the replay-rotated credential to disk.
	stored := *admitted
	stored.RunToken = ""
	raw, err := json.Marshal(stored)
	if err != nil {
		return nil, err
	}
	receipt, err := e.Scrub(raw)
	if err != nil {
		return nil, err
	}
	if err := e.Store.BindAdmission(ctx, a, admitted.RunID, writer, receipt); err != nil {
		return nil, fmt.Errorf("bind admitted run %s (journaled): %w", admitted.RunID, err)
	}
	return admitted, nil
}

func isDefinitiveAdmissionRefusal(err error, firstSend bool) bool {
	if firstSend && control.IsRequestValidationFailure(err) {
		return true
	}
	var refusal *control.APIError
	if !errors.As(err, &refusal) || refusal.BodyReadErr != nil || refusal.AmbiguousResponse || refusal.Refreshable() ||
		refusal.Status < http.StatusBadRequest || refusal.Status >= http.StatusInternalServerError {
		return false
	}
	// On replay an active or ended Run may have committed under this key.
	// A first send can only identify an existing competing Run, not its own
	// lost ACK. Unknown responses cannot prove non-commit either.
	code := gen.ErrorCode(refusal.Code)
	if requiredStatus := occupancyErrorStatus(code); requiredStatus != 0 && refusal.Status != requiredStatus {
		return false
	}
	switch refusal.Code {
	case "run_already_active", "run_not_active":
		return firstSend
	case "no_runnable_request":
		return firstSend && refusal.Status == http.StatusNotFound
	case "idempotency_conflict":
		return firstSend && refusal.Status == http.StatusConflict
	default:
		return gen.ErrorRetry[code] == gen.RetryNever
	}
}

// Occupancy business errors are classified by both the catalog code and the
// HTTP status emitted by Control, never by broad 409 tolerance.
func occupancyErrorStatus(code gen.ErrorCode) int {
	switch code {
	case gen.ErrorStopProofMismatch, gen.ErrorSwitchInProgress, gen.ErrorIdempotencyConflict,
		gen.ErrorBindingMismatch, gen.ErrorRunAlreadyActive, gen.ErrorRunNotActive, gen.ErrorWorktreeClaimed,
		gen.ErrorHostInstanceMismatch, gen.ErrorRunNotWriter:
		return http.StatusConflict
	case gen.ErrorWorktreeClaimNotFound, gen.ErrorNoRunnableRequest, gen.ErrorWorktreeNotRegistered:
		return http.StatusNotFound
	case gen.ErrorWorktreeClaimNotOwned:
		return http.StatusForbidden
	case gen.ErrorUnprovenStop, gen.ErrorBindingRequired:
		return http.StatusUnprocessableEntity
	default:
		return 0
	}
}

// WriterWorktree resolves a registered checkout and proves it is still the same
// physical worktree.
func (e *Engine) WriterWorktree(ctx context.Context, worktreeID string) (worktreeid.Identity, error) {
	path, err := e.Store.RegisteredWorktreePath(ctx, worktreeID)
	if err != nil {
		return worktreeid.Identity{}, err
	}
	identity, err := worktreeid.Resolve(ctx, path)
	if err != nil {
		return worktreeid.Identity{}, err
	}
	if identity.WorktreeID != worktreeID {
		return worktreeid.Identity{}, fmt.Errorf("registered checkout for %s resolves as physical worktree %s", worktreeID, identity.WorktreeID)
	}
	return identity, nil
}
