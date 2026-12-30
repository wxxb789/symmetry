package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/agentswitch"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/inproc"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/worktreeid"
)

// evidenceGuard serializes evidence capture per worktree inside the resident
// daemon.
var evidenceGuard = inproc.NewGuard()

// reconcileEvidence serializes pending GitStatus + Diff projection capture
// under an exclusive per-worktree in-process guard, re-reads the exact pending receipt from SQLite,
// re-resolves `WorktreePath` via `worktreeid.Resolve` to prove its physical `WorktreeID`
// matches the receipt before capturing Git/Diff. An already captured projection
// replays exact bytes without inspecting a checkout potentially used by a successor.
func (e *Engine) reconcileEvidence(ctx context.Context, rel *state.WorktreeRelease) (agentswitch.GitSnapshot, error) {
	var empty agentswitch.GitSnapshot
	if rel == nil {
		return empty, nil
	}
	release, claimed := evidenceGuard.TryAcquire(rel.WorktreeID)
	if !claimed {
		return empty, fmt.Errorf("worktree evidence capture for %s is already in progress", rel.WorktreeID)
	}
	defer release()

	fresh, err := e.Store.WorktreeReleaseFor(ctx, rel.WorktreeID, rel.OwnerRunID)
	if err != nil {
		return empty, err
	}
	if fresh == nil {
		return empty, fmt.Errorf("%w: pending stop receipt vanished for worktree %s run %s", state.ErrWorktreeReleaseNotProven, rel.WorktreeID, rel.OwnerRunID)
	}
	if fresh.ClaimID != rel.ClaimID {
		return empty, fmt.Errorf("%w: stop receipt incarnation changed for worktree %s run %s", state.ErrWorktreeReleaseNotProven, rel.WorktreeID, rel.OwnerRunID)
	}
	wtPath := strings.TrimSpace(fresh.WorktreePath)
	if wtPath == "" {
		wtPath = strings.TrimSpace(rel.WorktreePath)
	}
	taskID := strings.TrimSpace(fresh.TaskID)
	if taskID == "" {
		taskID = strings.TrimSpace(rel.TaskID)
	}
	if wtPath == "" {
		if pending, pErr := e.Store.PendingEvidenceWorktreeReleases(ctx); pErr == nil {
			for _, p := range pending {
				if p.WorktreeID == fresh.WorktreeID && p.OwnerRunID == fresh.OwnerRunID && p.WorktreePath != "" {
					wtPath = p.WorktreePath
					if taskID == "" {
						taskID = p.TaskID
					}
					break
				}
			}
		}
	}
	if !fresh.EvidencePending {
		rel.EvidencePending = false
		if wtPath != "" {
			if id, idErr := worktreeid.Resolve(ctx, wtPath); idErr == nil && id.WorktreeID == fresh.WorktreeID {
				if snap, sErr := agentswitch.GitStatus(ctx, id.Toplevel); sErr == nil {
					return snap, nil
				}
			}
		}
		return empty, nil
	}
	if taskID != "" {
		cached, err := e.Store.WorktreeEvidenceBody(ctx, *fresh)
		if err != nil {
			return empty, err
		}
		if len(cached) > 0 {
			if err := e.Control.UpdateDiffProjection(ctx, e.Token, taskID, cached); err != nil {
				var rejection *control.APIError
				// Once Stop has been acknowledged, ownership_lost is definitive:
				// this immutable evidence may not overwrite a newer writer's diff.
				if fresh.AcknowledgedAt.IsZero() || !errors.As(err, &rejection) ||
					rejection.Status != http.StatusConflict || rejection.Code != "ownership_lost" {
					return empty, err
				}
			}
			return empty, e.Store.MarkWorktreeReleaseEvidenceReady(ctx, *fresh)
		}
	}
	if lock, found, err := e.Store.WorktreeLockFor(ctx, fresh.WorktreeID); err != nil {
		return empty, err
	} else if !found || lock.OwnerRunID != fresh.OwnerRunID || lock.ClaimID != fresh.ClaimID {
		if !fresh.AcknowledgedAt.IsZero() {
			// Stop is already acknowledged and no local lock remains to capture
			// from, so this optional Diff projection can never be produced.
			return empty, e.Store.MarkWorktreeReleaseEvidenceReady(ctx, *fresh)
		}
		return empty, fmt.Errorf("worktree evidence for run %s was not captured before release", fresh.OwnerRunID)
	}
	if wtPath == "" {
		return empty, fmt.Errorf("cannot recover pending worktree evidence for %s run %s: worktree_path unknown", fresh.WorktreeID, fresh.OwnerRunID)
	}
	// P1-01: Re-resolve WorktreePath and verify its physical WorktreeID matches the receipt
	// BEFORE running GitStatus or pushing Diff projection!
	resolved, resErr := worktreeid.Resolve(ctx, wtPath)
	if resErr != nil {
		return empty, fmt.Errorf("re-resolve worktree %q for pending evidence %s: %w", wtPath, fresh.WorktreeID, resErr)
	}
	if resolved.WorktreeID != fresh.WorktreeID {
		return empty, fmt.Errorf("physical worktree mismatch at %q: resolved %q != receipt %q", wtPath, resolved.WorktreeID, fresh.WorktreeID)
	}
	snap, err := agentswitch.GitStatus(ctx, resolved.Toplevel)
	if err != nil {
		return empty, fmt.Errorf("capture pending worktree evidence for %s run %s: %w", fresh.WorktreeID, fresh.OwnerRunID, err)
	}
	if taskID != "" {
		body, err := e.diffProjection(fresh.OwnerRunID, fresh.ClaimID, "", resolved.WorktreeID, snap)
		if err != nil {
			return snap, err
		}
		if err := e.Store.JournalWorktreeEvidence(ctx, *fresh, body); err != nil {
			return snap, err
		}
		if err := e.Control.UpdateDiffProjection(ctx, e.Token, taskID, body); err != nil {
			return snap, fmt.Errorf("push pending diff projection for task %s run %s: %w", taskID, fresh.OwnerRunID, err)
		}
	}
	if err := e.Store.MarkWorktreeReleaseEvidenceReady(ctx, *fresh); err != nil {
		return snap, err
	}
	rel.EvidencePending = false
	return snap, nil
}

// PublishDiff captures and publishes the Diff projection of a checkout whose
// local writer claim belongs to runID, under the per-worktree evidence guard.
func (e *Engine) PublishDiff(ctx context.Context, taskID, runID, worktreeID string, checkout worktreeid.Identity) (agentswitch.GitSnapshot, error) {
	var empty agentswitch.GitSnapshot
	release, claimed := evidenceGuard.TryAcquire(checkout.WorktreeID)
	if !claimed {
		return empty, fmt.Errorf("worktree evidence capture for %s is already in progress", checkout.WorktreeID)
	}
	defer release()

	lock, found, err := e.Store.WorktreeLockFor(ctx, checkout.WorktreeID)
	if err != nil {
		return empty, err
	}
	if !found || lock.OwnerRunID != runID || lock.ClaimID == "" {
		return empty, errors.New("workroom diff requires a matching local SQLite claim for --run")
	}
	snap, err := agentswitch.GitStatus(ctx, checkout.Toplevel)
	if err != nil {
		return empty, err
	}
	body, err := e.diffProjection(runID, lock.ClaimID, worktreeID, checkout.WorktreeID, snap)
	if err != nil {
		return empty, err
	}
	return snap, e.Control.UpdateDiffProjection(ctx, e.Token, taskID, body)
}

func (e *Engine) diffProjection(runID, claimID, worktreeID, localWorktreeID string, snap agentswitch.GitSnapshot) ([]byte, error) {
	if strings.TrimSpace(runID) == "" {
		return nil, errors.New("diff projection requires non-empty writer run_id")
	}
	raw, err := json.Marshal(control.DiffProjectionRequest{
		ClaimID: strings.TrimSpace(claimID),

		RunID:           strings.TrimSpace(runID),
		WorktreeID:      strings.TrimSpace(worktreeID),
		LocalWorktreeID: strings.TrimSpace(localWorktreeID),
		Branch:          snap.Branch,
		Head:            snap.HEAD,
		Dirty:           snap.Dirty > 0,
		ChangedPaths:    snap.Dirty,
		DiffStat:        snap.DiffStat,
		PatchPreview:    snap.PatchPreview,
	})
	if err != nil {
		return nil, err
	}
	return e.Scrub(raw)
}
