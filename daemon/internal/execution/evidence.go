package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"

	"github.com/wxxb789/symmetry/daemon/internal/agentswitch"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/worktreeid"
)

// evidenceGuard serializes evidence capture per worktree inside the resident
// daemon.
var evidenceGuard = &keyedGuard{held: map[string]chan struct{}{}}

// keyedGuard is a set of exclusive keys whose losers can wait for the holder.
type keyedGuard struct {
	mu   sync.Mutex
	held map[string]chan struct{}
}

// tryAcquire claims key. The loser gets the channel the holder closes on release.
func (g *keyedGuard) tryAcquire(key string) (release func(), busy <-chan struct{}) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if holder, held := g.held[key]; held {
		return nil, holder
	}
	done := make(chan struct{})
	g.held[key] = done
	return func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		delete(g.held, key)
		close(done)
	}, nil
}

// acquire waits for key until ctx ends, calling waiting before each wait.
func (g *keyedGuard) acquire(ctx context.Context, key string, waiting func()) (func(), error) {
	for {
		release, busy := g.tryAcquire(key)
		if busy == nil {
			return release, nil
		}
		if waiting != nil {
			waiting()
		}
		select {
		case <-busy:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// reconcileEvidence serializes pending GitStatus + Diff projection capture
// under an exclusive per-worktree in-process guard, waiting within ctx for a
// concurrent capture, re-reads the exact pending receipt from SQLite,
// re-resolves `WorktreePath` via `worktreeid.Resolve` to prove its physical `WorktreeID`
// matches the receipt before capturing Git/Diff. An already captured projection
// replays exact bytes without inspecting a checkout potentially used by a successor.
func (e *Engine) reconcileEvidence(ctx context.Context, rel *state.WorktreeRelease) (agentswitch.GitSnapshot, error) {
	var empty agentswitch.GitSnapshot
	if rel == nil {
		return empty, nil
	}
	release, err := evidenceGuard.acquire(ctx, rel.WorktreeID, e.captureWaiting)
	if err != nil {
		return empty, fmt.Errorf("wait for worktree evidence capture of %s: %w", rel.WorktreeID, err)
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
		return verifiedSnapshot(ctx, wtPath, fresh.WorktreeID), nil
	}
	if taskID != "" {
		cached, err := e.Store.WorktreeEvidenceBody(ctx, *fresh)
		if err != nil {
			return empty, err
		}
		if len(cached) > 0 {
			// The caller that lost the capture race still needs its after-run
			// snapshot; only the claim holder may still read the checkout.
			var snap agentswitch.GitSnapshot
			if lock, found, err := e.Store.WorktreeLockFor(ctx, fresh.WorktreeID); err != nil {
				return empty, err
			} else if found && lock.OwnerRunID == fresh.OwnerRunID && lock.ClaimID == fresh.ClaimID {
				snap = verifiedSnapshot(ctx, wtPath, fresh.WorktreeID)
			}
			if err := e.Control.UpdateDiffProjection(ctx, e.Token, taskID, cached); err != nil {
				// Once Stop has been acknowledged, a definitive refusal of this
				// immutable body is final: resending cannot change the answer.
				// ownership_lost, for one, means a newer writer owns the diff.
				if fresh.AcknowledgedAt.IsZero() ||
					!(control.IsPermanentRejection(err) || control.IsRequestValidationFailure(err)) {
					return snap, err
				}
				slog.Warn("Diff evidence refused for good; retiring it", "run_id", fresh.OwnerRunID,
					"task_id", taskID, "worktree_id", fresh.WorktreeID, "error", err)
			}
			return snap, e.Store.MarkWorktreeReleaseEvidenceReady(ctx, *fresh)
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

// verifiedSnapshot reads the Git state at path if it still is that physical
// worktree, and is empty otherwise.
func verifiedSnapshot(ctx context.Context, path, worktreeID string) agentswitch.GitSnapshot {
	var empty agentswitch.GitSnapshot
	if path == "" {
		return empty
	}
	id, err := worktreeid.Resolve(ctx, path)
	if err != nil || id.WorktreeID != worktreeID {
		return empty
	}
	snap, err := agentswitch.GitStatus(ctx, id.Toplevel)
	if err != nil {
		return empty
	}
	return snap
}

// PublishDiff captures and publishes the Diff projection of a checkout whose
// local writer claim belongs to runID, under the per-worktree evidence guard.
func (e *Engine) PublishDiff(ctx context.Context, taskID, runID, worktreeID string, checkout worktreeid.Identity) (agentswitch.GitSnapshot, error) {
	var empty agentswitch.GitSnapshot
	release, busy := evidenceGuard.tryAcquire(checkout.WorktreeID)
	if busy != nil {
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
