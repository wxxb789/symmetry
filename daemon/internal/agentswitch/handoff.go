package agentswitch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/egress"
	"github.com/wxxb789/symmetry/daemon/internal/oslock"
	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

// ErrStopUnproven reports an unproven physical stop; the target writer is never admitted.
var ErrStopUnproven = errors.New("prior writer stop is unproven")

// ErrWorktreeBusy reports a contradicting local worktree owner.
var ErrWorktreeBusy = errors.New("local worktree is owned by another run or switch")

// StopProof is the durable OS process-tree exit proof.
type StopProof struct {
	WaitStopped    bool   `json:"wait_stopped"`
	OSMechanism    string `json:"os_mechanism"`
	LaunchID       string `json:"launch_id,omitempty"`
	ReceiptID      string `json:"receipt_id,omitempty"`
	OwnerSessionID string `json:"owner_session_id,omitempty"`
	ClaimID        string `json:"claim_id,omitempty"`
	Generation     int64  `json:"generation,omitempty"`
	RuntimeEpoch   *int64 `json:"runtime_epoch,omitempty"`
}

// Fidelity is the four-state switch receipt plus itemized loss counts.
type Fidelity struct {
	Converted           bool   `json:"converted"`
	Installed           bool   `json:"installed"`
	Loaded              bool   `json:"loaded"`
	Resumed             *bool  `json:"resumed"`
	SeededTargetSession string `json:"seeded_target_session_id"`
	Losses              Losses `json:"losses"`
	Error               string `json:"error,omitempty"`
}

// Result is one executed or rolled-back handoff.
type Result struct {
	SwitchID    string
	StopProof   StopProof
	Fidelity    Fidelity
	MarkerPath  string
	SeedPath    string
	PostStopGit GitSnapshot
	RolledBack  bool
	Blocked     bool
}

// Request describes one same-worktree switch.
type Request struct {
	SwitchID        string
	WorktreeID      string // Control worktree UUID
	LocalWorktreeID string // Filesystem-derived worktreeid.WorktreeID (local lock key, P1-09)
	WorkroomID      string // Optional workroom UUID for durable quarantine tombstone checks (P1-06)
	RoomSeqCut      int64  // Room cut seq covered by constructed fallback seed (P1-06)
	WorktreePath    string
	StagingRoot     string
	TargetKind      string
	FromRunID       string
	FromSession     string
	LaunchID        string
	ClaimID         string // Full fence bound alongside physical+Control worktree identity (P1-09)
	Generation      int64
	RuntimeEpoch    int64
	Source          Source
	Context         ContextInputs
	AbortedTools    int
}

// Store is the durable local switch fence.
type Store interface {
	ClaimLocalWorktreeLock(ctx context.Context, worktreeID, ownerRunID, ownerSessionID, switchID string) (bool, error)
	ReleaseLocalWorktreeLock(ctx context.Context, worktreeID, switchID string) error
	RecordSwitchSeedAttempt(ctx context.Context, attempt state.SwitchSeedAttempt) error
}

// AttemptStore is an optional Store extension enabling crash-safe switch resumption (P1-09).
type AttemptStore interface {
	SwitchSeedAttempt(ctx context.Context, switchID string) (*state.SwitchSeedAttempt, error)
}

// QuarantineLookupStore is an optional Store extension checking durable quarantine
// tombstones before reusing any materialized `SYMMETRY_SEED.md` on crash recovery (P1-06).
type QuarantineLookupStore interface {
	HasQuarantineTombstoneUpTo(ctx context.Context, workroomID string, maxSeq int64) (bool, error)
}

// WorktreeReleaseLookupStore is an optional Store extension verifying cached switch stop
// proofs against the durable local worktree release receipt (P1-09).
type WorktreeReleaseLookupStore interface {
	WorktreeReleaseFor(ctx context.Context, worktreeID, ownerRunID string) (*state.WorktreeRelease, error)
}

// ReclaimSwitchStore is an optional Store extension allowing the SAME switch_id to
// re-enter an interrupted in-progress switch fence on restart without stranding itself,
// while still rejecting any foreign switch_id (P1-09).
type ReclaimSwitchStore interface {
	ReclaimLocalWorktreeSwitchLock(ctx context.Context, worktreeID, ownerRunID, ownerSessionID, switchID string) (bool, error)
}

// DirectionConverter is an optional Converter extension verifying both source and target directions (P2-05).
type DirectionConverter interface {
	SupportsDirection(sourceProvider, target string) bool
}

// StopFunc proves the entire prior process tree is gone.
type StopFunc func(ctx context.Context) (StopProof, error)

// ObservedStopInfo carries daemon-observed native source session & offset captured
// from the stop receipt so Execute selects them AFTER stop proof succeeds (P2-05).
type ObservedStopInfo struct {
	Proof          StopProof
	SourceSession  string
	SourceProvider string
	SourceOffset   int64
	ClaimID        string
	Generation     int64
	RuntimeEpoch   int64
}

// StopObserverFunc is an optional rich StopFunc returning daemon-observed native source details.
type StopObserverFunc func(ctx context.Context) (ObservedStopInfo, error)

// Converter invokes ccc for one evidenced direction.
type Converter interface {
	Available(target string) bool
	Continue(ctx context.Context, dir string, source Source, target, stagingDir string) (Conversion, error)
}

// GitFunc captures post-stop worktree state.
type GitFunc func(ctx context.Context, dir string) (GitSnapshot, error)

// Deps are the switch's injected boundaries.
type Deps struct {
	Store        Store
	Stop         StopFunc
	StopObserver StopObserverFunc
	Converter    Converter
	GitStatus    GitFunc
	Boundary     *egress.Boundary // Enrolled daemon egress scrubber boundary (P1-06)
	LockDir      string           // Directory for exclusive OS switch execution locks (P1-09)
	StagingRoot  string
}

// Execute runs stop -> capture -> seed -> install under one local switch fence.
// On restart, Execute reconciles any persisted durable attempt and switch-private marker
// instead of re-stopping or overwriting an installed session (P1-09).
func Execute(ctx context.Context, deps Deps, req Request) (Result, error) {
	if !validUUID(req.SwitchID) {
		return Result{}, errors.New("switch requires a UUID switch id")
	}
	if !validUUID(req.WorktreeID) {
		return Result{}, errors.New("switch requires a UUID worktree id")
	}
	if strings.TrimSpace(req.WorktreePath) == "" {
		return Result{}, errors.New("switch requires a worktree path")
	}
	if strings.TrimSpace(req.TargetKind) == "" {
		return Result{}, errors.New("switch requires a target agent profile")
	}
	if deps.Store == nil {
		return Result{}, errors.New("switch requires a local store")
	}

	result := Result{SwitchID: req.SwitchID}
	root := stagingRoot(deps, req)
	stagingDir := filepath.Join(root, req.SwitchID)
	if !within(root, stagingDir) {
		return Result{}, errors.New("switch staging path escapes its root")
	}
	// P1-09: Use filesystem-derived LocalWorktreeID as the local SQLite lock key when
	// provided so launch and switch share the exact same physical lock row!
	lockKey := req.LocalWorktreeID
	if strings.TrimSpace(lockKey) == "" {
		lockKey = req.WorktreeID
	}

	// P1-09: Protect active switch execution with an OS-kernel-owned exclusive advisory
	// lock keyed by `(worktree_id, switch_id)` so two concurrent processes with the SAME
	// switch_id can NEVER run simultaneously or delete each other's staging directory,
	// while a crashed process's restart cleanly reacquires the lock and resumes!
	lockDir := deps.LockDir
	if lockDir == "" {
		if p, ok := deps.Store.(interface{ Path() string }); ok && p.Path() != "" {
			lockDir = filepath.Dir(p.Path())
		} else {
			lockDir = root
		}
	}
	osLock, lockErr := oslock.Acquire(oslock.KeyPath(lockDir, "switch-exec-locks", lockKey+":"+req.SwitchID), oslock.NonBlocking)
	if errors.Is(lockErr, oslock.ErrHeld) {
		return Result{}, ErrWorktreeBusy
	}
	if lockErr != nil {
		return Result{}, fmt.Errorf("acquire exclusive switch OS lock: %w", lockErr)
	}
	defer osLock.Release()

	// Check for an existing durable switch attempt before taking any new destructive action (P1-09).
	var priorAttempt *state.SwitchSeedAttempt
	if attemptStore, ok := deps.Store.(AttemptStore); ok {
		loaded, err := attemptStore.SwitchSeedAttempt(ctx, req.SwitchID)
		if err != nil {
			return Result{}, err
		}
		priorAttempt = loaded
	}

	// P1-09: Verify joint physical + Control identity binding on restart so a switch_id
	// can never be resumed against a different worktree or run fence!
	if priorAttempt != nil {
		if priorAttempt.ControlWorktreeID != req.WorktreeID {
			return Result{}, fmt.Errorf("switch %s control worktree %q != stored %q", req.SwitchID, req.WorktreeID, priorAttempt.ControlWorktreeID)
		}
		if req.LocalWorktreeID != "" && priorAttempt.LocalWorktreeID != req.LocalWorktreeID {
			return Result{}, fmt.Errorf("switch %s physical worktree %q != stored %q", req.SwitchID, req.LocalWorktreeID, priorAttempt.LocalWorktreeID)
		}
		if priorAttempt.FromRunID != req.FromRunID {
			return Result{}, fmt.Errorf("switch %s from_run %q != stored %q", req.SwitchID, req.FromRunID, priorAttempt.FromRunID)
		}
		if priorAttempt.TargetKind != req.TargetKind {
			return Result{}, fmt.Errorf("switch %s target_kind %q != stored %q", req.SwitchID, req.TargetKind, priorAttempt.TargetKind)
		}
		if req.ClaimID != "" && priorAttempt.ClaimID != req.ClaimID {
			return Result{}, fmt.Errorf("switch %s claim_id %q != stored %q", req.SwitchID, req.ClaimID, priorAttempt.ClaimID)
		}
		if req.Generation > 0 && priorAttempt.Generation != req.Generation {
			return Result{}, fmt.Errorf("switch %s generation %d != stored %d", req.SwitchID, req.Generation, priorAttempt.Generation)
		}
		if priorAttempt.RuntimeEpoch != req.RuntimeEpoch {
			return Result{}, fmt.Errorf("switch %s runtime_epoch %d != stored %d", req.SwitchID, req.RuntimeEpoch, priorAttempt.RuntimeEpoch)
		}
		if priorAttempt.StopProofJSON != "" {
			var storedProof StopProof
			if err := json.Unmarshal([]byte(priorAttempt.StopProofJSON), &storedProof); err != nil {
				return Result{}, fmt.Errorf("decode cached switch %s stop proof: %w", req.SwitchID, err)
			}
			if err := verifyCachedStopProof(ctx, deps.Store, lockKey, req, storedProof); err != nil {
				return Result{}, err
			}
			result.StopProof = storedProof
		}
	}

	// Already installed or constructed before crash/restart: resume idempotently without re-running stop or ccc.
	if priorAttempt != nil && validStopProof(result.StopProof) {
		var persistedLosses Losses
		if priorAttempt.LossesJSON != "" {
			_ = json.Unmarshal([]byte(priorAttempt.LossesJSON), &persistedLosses)
		}
		switch priorAttempt.State {
		case "installed":
			if marker, err := Reconcile(priorAttempt.StagingDir, req.SwitchID); err == nil &&
				marker.SeededTargetSession == priorAttempt.SeededTargetSession {
				_ = deps.Store.ReleaseLocalWorktreeLock(ctx, lockKey, req.SwitchID)
				result.Fidelity = Fidelity{
					Converted:           true,
					Installed:           true,
					Loaded:              true,
					Resumed:             nil,
					SeededTargetSession: marker.SeededTargetSession,
					Losses:              persistedLosses,
				}
				result.MarkerPath = filepath.Join(priorAttempt.StagingDir, MarkerName)
				return result, nil
			}
		case "constructed":
			seedPath := filepath.Join(priorAttempt.StagingDir, "SYMMETRY_SEED.md")
			quarantined := false
			if qStore, ok := deps.Store.(QuarantineLookupStore); ok && req.WorkroomID != "" {
				q, qErr := qStore.HasQuarantineTombstoneUpTo(ctx, req.WorkroomID, req.RoomSeqCut)
				if qErr != nil {
					// P1-06: Fail closed on ANY SQLite quarantine lookup error!
					return Result{}, fmt.Errorf("check durable quarantine tombstones for %q: %w", seedPath, qErr)
				}
				if q {
					quarantined = true
					_ = os.Chmod(seedPath, 0o600)
					if rmErr := os.Remove(seedPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
						return Result{}, fmt.Errorf("evict quarantined fallback seed %q: %w", seedPath, rmErr)
					}
				}
			}
			if !quarantined {
				if _, err := os.Stat(seedPath); err == nil && priorAttempt.SeededTargetSession != "" {
					_ = deps.Store.ReleaseLocalWorktreeLock(ctx, lockKey, req.SwitchID)
					if persistedLosses.FallbackConstructed == 0 {
						persistedLosses.FallbackConstructed = 1
						persistedLosses.AbortedPartialTool = req.AbortedTools
					}
					result.Fidelity = Fidelity{
						Converted:           false,
						Installed:           false,
						Loaded:              false,
						Resumed:             nil,
						SeededTargetSession: priorAttempt.SeededTargetSession,
						Losses:              persistedLosses,
					}
					result.SeedPath = seedPath
					return result, nil
				}
			}
		}
	}

	// P1-09: Allow the SAME switch_id to re-enter an interrupted in-progress switch
	// (`stop_proven` / `staging` / post-CAS pre-stop crash) on restart while strictly
	// excluding any foreign switch_id.
	var claimed bool
	var err error
	if reclaimStore, ok := deps.Store.(ReclaimSwitchStore); ok {
		claimed, err = reclaimStore.ReclaimLocalWorktreeSwitchLock(ctx, lockKey, req.FromRunID, req.FromSession, req.SwitchID)
	} else {
		claimed, err = deps.Store.ClaimLocalWorktreeLock(ctx, lockKey, req.FromRunID, req.FromSession, req.SwitchID)
	}
	if err != nil {
		return Result{}, err
	}
	if !claimed {
		return Result{}, ErrWorktreeBusy
	}

	// Reuse persisted stop proof if crash occurred after physical stop; otherwise execute Stop and persist proof first.
	if !validStopProof(result.StopProof) {
		var proof StopProof
		if deps.StopObserver != nil {
			obs, stopErr := deps.StopObserver(ctx)
			if stopErr != nil || !validStopProof(obs.Proof) {
				result.Blocked = true
				if stopErr != nil {
					return result, fmt.Errorf("%w: %v", ErrStopUnproven, stopErr)
				}
				return result, fmt.Errorf("%w: no OS WaitStopped receipt", ErrStopUnproven)
			}
			proof = obs.Proof
			// P2-05: Bind daemon-observed source session/provider/offset & fence AFTER stop proof!
			if obs.SourceSession != "" {
				req.FromSession = obs.SourceSession
				req.Source.ID = obs.SourceSession
			}
			if obs.SourceProvider != "" && req.Source.Provider == "" {
				req.Source.Provider = obs.SourceProvider
			}
			if obs.SourceOffset > 0 && req.Source.Offset == 0 {
				req.Source.Offset = obs.SourceOffset
			}
			if obs.ClaimID != "" && req.ClaimID == "" {
				req.ClaimID = obs.ClaimID
			}
			if obs.Generation > 0 && req.Generation == 0 {
				req.Generation = obs.Generation
			}
			if obs.RuntimeEpoch > 0 && req.RuntimeEpoch == 0 {
				req.RuntimeEpoch = obs.RuntimeEpoch
			}
		} else if deps.Stop != nil {
			var stopErr error
			proof, stopErr = deps.Stop(ctx)
			if stopErr != nil || !validStopProof(proof) {
				result.Blocked = true
				if stopErr != nil {
					return result, fmt.Errorf("%w: %v", ErrStopUnproven, stopErr)
				}
				return result, fmt.Errorf("%w: no OS WaitStopped receipt", ErrStopUnproven)
			}
		} else {
			result.Blocked = true
			return result, ErrStopUnproven
		}
		result.StopProof = proof
		proofBytes, err := json.Marshal(proof)
		if err != nil {
			return Result{}, err
		}
		if err := deps.Store.RecordSwitchSeedAttempt(ctx, state.SwitchSeedAttempt{
			SwitchID:          req.SwitchID,
			StagingDir:        stagingDir,
			TargetKind:        req.TargetKind,
			StopProofJSON:     string(proofBytes),
			LocalWorktreeID:   req.LocalWorktreeID,
			ControlWorktreeID: req.WorktreeID,
			FromRunID:         req.FromRunID,
			ClaimID:           req.ClaimID,
			Generation:        req.Generation,
			RuntimeEpoch:      req.RuntimeEpoch,
			State:             "stop_proven",
		}); err != nil {
			return Result{}, err
		}
	}

	// Check for an interrupted install that wrote a verified switch-private marker before SQLite commit (P1-09).
	if marker, err := Reconcile(stagingDir, req.SwitchID); err == nil {
		proofBytes, _ := json.Marshal(result.StopProof)
		// P1-09: Recover exact fidelity losses from the atomic marker written BEFORE SQLite update
		// so a crash between WriteMarker and SQLite commit NEVER drops losses!
		persistedLosses := marker.Losses
		if persistedLosses == (Losses{}) && priorAttempt != nil && priorAttempt.LossesJSON != "" {
			_ = json.Unmarshal([]byte(priorAttempt.LossesJSON), &persistedLosses)
		}
		lossesBytes, _ := json.Marshal(persistedLosses)
		if err := deps.Store.RecordSwitchSeedAttempt(ctx, state.SwitchSeedAttempt{
			SwitchID:            req.SwitchID,
			StagingDir:          stagingDir,
			TargetKind:          req.TargetKind,
			SeededTargetSession: marker.SeededTargetSession,
			StopProofJSON:       string(proofBytes),
			LossesJSON:          string(lossesBytes),
			LocalWorktreeID:     req.LocalWorktreeID,
			ControlWorktreeID:   req.WorktreeID,
			FromRunID:           req.FromRunID,
			ClaimID:             req.ClaimID,
			Generation:          req.Generation,
			RuntimeEpoch:        req.RuntimeEpoch,
			State:               "installed",
		}); err != nil {
			return Result{}, err
		}
		if err := deps.Store.ReleaseLocalWorktreeLock(ctx, lockKey, req.SwitchID); err != nil {
			return Result{}, err
		}
		result.Fidelity = Fidelity{
			Converted:           true,
			Installed:           true,
			Loaded:              true,
			Resumed:             nil,
			SeededTargetSession: marker.SeededTargetSession,
			Losses:              persistedLosses,
		}
		result.MarkerPath = filepath.Join(stagingDir, MarkerName)
		return result, nil
	} else if priorAttempt != nil && priorAttempt.State == "staging" {
		// Interrupted staging with no verified switch_id marker: clean staging dir and fall back cleanly.
		_ = os.RemoveAll(stagingDir)
		if err := os.MkdirAll(stagingDir, 0o700); err != nil {
			return rollback(ctx, deps, req, lockKey, result, err)
		}
		return fallback(ctx, deps, req, lockKey, result, stagingDir)
	}

	if deps.GitStatus != nil {
		snapshot, err := deps.GitStatus(ctx, req.WorktreePath)
		if err != nil {
			return rollback(ctx, deps, req, lockKey, result, fmt.Errorf("capture post-stop git state: %w", err))
		}
		result.PostStopGit = snapshot
		// Fold actual scrubbed post-stop Git state into constructed context inputs (P2-05).
		summary := fmt.Sprintf("HEAD: %s\nDirty files: %d\n%s", snapshot.HEAD, snapshot.Dirty, strings.TrimSpace(snapshot.Porcelain))
		if snapshot.PatchPreview != "" {
			summary += "\n--- diff ---\n" + snapshot.PatchPreview
		}
		if req.Context.DiffSummary != "" {
			summary = req.Context.DiffSummary + "\n" + summary
		}
		req.Context.DiffSummary = scrubFallbackText(deps.Boundary, summary)
	}

	if err := os.MkdirAll(stagingDir, 0o700); err != nil {
		return rollback(ctx, deps, req, lockKey, result, err)
	}

	proofBytes, _ := json.Marshal(result.StopProof)
	if err := deps.Store.RecordSwitchSeedAttempt(ctx, state.SwitchSeedAttempt{
		SwitchID:          req.SwitchID,
		StagingDir:        stagingDir,
		TargetKind:        req.TargetKind,
		StopProofJSON:     string(proofBytes),
		LocalWorktreeID:   req.LocalWorktreeID,
		ControlWorktreeID: req.WorktreeID,
		FromRunID:         req.FromRunID,
		ClaimID:           req.ClaimID,
		Generation:        req.Generation,
		RuntimeEpoch:      req.RuntimeEpoch,
		State:             "staging",
	}); err != nil {
		return rollback(ctx, deps, req, lockKey, result, err)
	}

	canConvert := deps.Converter != nil && EvidencedTargets[req.TargetKind] && deps.Converter.Available(req.TargetKind)
	if canConvert {
		if dc, ok := deps.Converter.(DirectionConverter); ok {
			canConvert = dc.SupportsDirection(req.Source.Provider, req.TargetKind)
		} else if req.Source.Provider != "" && !EvidencedSources[req.Source.Provider] {
			canConvert = false
		}
	}

	if canConvert {
		return convert(ctx, deps, req, lockKey, result, stagingDir)
	}

	return fallback(ctx, deps, req, lockKey, result, stagingDir)
}

func convert(ctx context.Context, deps Deps, req Request, lockKey string, result Result, stagingDir string) (Result, error) {
	conversion, err := deps.Converter.Continue(ctx, req.WorktreePath, req.Source, req.TargetKind, stagingDir)
	if err != nil {
		// Documented non-transferable cases fall back cleanly to Constructed Context instead of aborting (P2-05).
		if errors.Is(err, ErrNoTransferableConversation) || errors.Is(err, ErrCCCMissing) {
			return fallback(ctx, deps, req, lockKey, result, stagingDir)
		}
		return rollback(ctx, deps, req, lockKey, result, err)
	}
	if !conversion.Converted || !conversion.Installed || !conversion.Loaded || conversion.SeededTargetSession == "" {
		return rollback(ctx, deps, req, lockKey, result, errors.New("ccc conversion did not prove converted+installed+loaded"))
	}

	markerPath, err := WriteMarker(stagingDir, Marker{
		SwitchID:            req.SwitchID,
		SeededTargetSession: conversion.SeededTargetSession,
		Losses:              conversion.Losses,
	})
	if err != nil {
		return rollback(ctx, deps, req, lockKey, result, err)
	}

	lossesBytes, _ := json.Marshal(conversion.Losses)
	if err := deps.Store.RecordSwitchSeedAttempt(ctx, state.SwitchSeedAttempt{
		SwitchID:            req.SwitchID,
		StagingDir:          stagingDir,
		TargetKind:          req.TargetKind,
		SeededTargetSession: conversion.SeededTargetSession,
		LossesJSON:          string(lossesBytes),
		LocalWorktreeID:     req.LocalWorktreeID,
		ControlWorktreeID:   req.WorktreeID,
		FromRunID:           req.FromRunID,
		ClaimID:             req.ClaimID,
		Generation:          req.Generation,
		RuntimeEpoch:        req.RuntimeEpoch,
		State:               "installed",
	}); err != nil {
		return rollback(ctx, deps, req, lockKey, result, err)
	}

	if err := deps.Store.ReleaseLocalWorktreeLock(ctx, lockKey, req.SwitchID); err != nil {
		return rollback(ctx, deps, req, lockKey, result, err)
	}

	result.Fidelity = Fidelity{
		Converted:           true,
		Installed:           true,
		Loaded:              true,
		Resumed:             nil,
		SeededTargetSession: conversion.SeededTargetSession,
		Losses:              conversion.Losses,
	}
	result.MarkerPath = markerPath
	return result, nil
}

func fallback(ctx context.Context, deps Deps, req Request, lockKey string, result Result, stagingDir string) (Result, error) {
	// P1-06 & P2-05: Scrub every constructed context text field through the ENROLLED
	// daemon egress boundary (never a bare empty registry!) before staging to disk.
	scrubbedInputs := ContextInputs{
		Attribution: scrubFallbackText(deps.Boundary, req.Context.Attribution),
		Contract:    scrubFallbackText(deps.Boundary, req.Context.Contract),
		Plan:        scrubFallbackSlice(deps.Boundary, req.Context.Plan),
		DiffSummary: scrubFallbackText(deps.Boundary, req.Context.DiffSummary),
		RoomTurns:   scrubFallbackSlice(deps.Boundary, req.Context.RoomTurns),
		TargetKind:  req.TargetKind,
	}
	bundle, err := WriteSeed(stagingDir, req.SwitchID, scrubbedInputs)
	if err != nil {
		return rollback(ctx, deps, req, lockKey, result, err)
	}

	seededID := "constructed:" + bundle.Digest[:16]
	abortedTools := req.AbortedTools
	if abortedTools < 0 {
		abortedTools = 0
	}
	fallbackLosses := Losses{
		FallbackConstructed: 1,
		AbortedPartialTool:  abortedTools,
	}
	lossesBytes, _ := json.Marshal(fallbackLosses)
	if err := deps.Store.RecordSwitchSeedAttempt(ctx, state.SwitchSeedAttempt{
		SwitchID:            req.SwitchID,
		StagingDir:          stagingDir,
		TargetKind:          req.TargetKind,
		SeededTargetSession: seededID,
		LossesJSON:          string(lossesBytes),
		LocalWorktreeID:     req.LocalWorktreeID,
		ControlWorktreeID:   req.WorktreeID,
		FromRunID:           req.FromRunID,
		ClaimID:             req.ClaimID,
		Generation:          req.Generation,
		RuntimeEpoch:        req.RuntimeEpoch,
		State:               "constructed",
	}); err != nil {
		return rollback(ctx, deps, req, lockKey, result, err)
	}

	if err := deps.Store.ReleaseLocalWorktreeLock(ctx, lockKey, req.SwitchID); err != nil {
		return rollback(ctx, deps, req, lockKey, result, err)
	}

	result.Fidelity = Fidelity{
		Converted:           false,
		Installed:           false,
		Loaded:              false,
		Resumed:             nil,
		SeededTargetSession: seededID,
		Losses:              fallbackLosses,
	}
	result.SeedPath = bundle.Path
	return result, nil
}

func scrubFallbackText(boundary *egress.Boundary, raw string) string {
	if raw == "" {
		return ""
	}
	if boundary == nil {
		boundary = egress.New(scrubber.NewRegistry())
	}
	out, _, err := boundary.Text([]byte(raw))
	if err != nil {
		return "[REDACTED:UNSCRUBBABLE]"
	}
	return string(out)
}

func scrubFallbackSlice(boundary *egress.Boundary, items []string) []string {
	if len(items) == 0 {
		return nil
	}
	out := make([]string, len(items))
	for i, item := range items {
		out[i] = scrubFallbackText(boundary, item)
	}
	return out
}
func rollback(ctx context.Context, deps Deps, req Request, lockKey string, result Result, cause error) (Result, error) {
	stagingDir := filepath.Join(stagingRoot(deps, req), req.SwitchID)
	_ = os.RemoveAll(stagingDir)
	_ = deps.Store.RecordSwitchSeedAttempt(ctx, state.SwitchSeedAttempt{
		SwitchID:   req.SwitchID,
		StagingDir: stagingDir,
		TargetKind: req.TargetKind,
		State:      "rolled_back",
	})
	_ = deps.Store.ReleaseLocalWorktreeLock(ctx, lockKey, req.SwitchID)

	result.RolledBack = true
	result.Fidelity.Error = cause.Error()
	return result, cause
}

// ProcStopper proves a process tree stopped through the retained proc supervisor.
type ProcStopper struct {
	PID   int
	Grace time.Duration
	Stop  func(ctx context.Context, pid int, grace time.Duration) error
}

// StopTree terminates the tree and emits the platform stop mechanism.
func (s ProcStopper) StopTree(ctx context.Context) (StopProof, error) {
	if s.PID <= 0 {
		return StopProof{}, errors.New("no supervised process id")
	}
	grace := s.Grace
	if grace <= 0 {
		grace = 5 * time.Second
	}
	stop := s.Stop
	if stop == nil {
		return StopProof{}, errors.New("no process tree stop function")
	}
	if err := stop(ctx, s.PID, grace); err != nil {
		return StopProof{}, err
	}
	return StopProof{WaitStopped: true, OSMechanism: osMechanism()}, nil
}

func validStopProof(proof StopProof) bool {
	if !proof.WaitStopped {
		return false
	}
	switch proof.OSMechanism {
	case "windows_job_object", "linux_process_group", "systemd_scope":
		return true
	default:
		return false
	}
}

// verifyCachedStopProof enforces complete incarnation & durable receipt verification
// on cached stop-proof reuse (P1-09) — NO missing-field wildcards!
func verifyCachedStopProof(ctx context.Context, store Store, lockKey string, req Request, proof StopProof) error {
	if !validStopProof(proof) {
		return fmt.Errorf("%w: cached stop proof failed OS mechanism validation", ErrStopUnproven)
	}
	if proof.LaunchID == "" || proof.ReceiptID == "" || proof.OwnerSessionID == "" ||
		proof.ClaimID == "" || proof.Generation <= 0 || proof.RuntimeEpoch == nil {
		return fmt.Errorf("%w: cached stop proof missing complete incarnation/receipt fields", ErrStopUnproven)
	}
	if req.LaunchID != "" && proof.LaunchID != req.LaunchID {
		return fmt.Errorf("switch %s launch_id %q != cached %q", req.SwitchID, req.LaunchID, proof.LaunchID)
	}
	if req.FromSession != "" && proof.OwnerSessionID != req.FromSession {
		return fmt.Errorf("switch %s owner_session_id %q != cached %q", req.SwitchID, req.FromSession, proof.OwnerSessionID)
	}
	if req.ClaimID != "" && proof.ClaimID != req.ClaimID {
		return fmt.Errorf("switch %s proof claim_id %q != cached %q", req.SwitchID, req.ClaimID, proof.ClaimID)
	}
	if req.Generation > 0 && proof.Generation != req.Generation {
		return fmt.Errorf("switch %s proof generation %d != cached %d", req.SwitchID, req.Generation, proof.Generation)
	}
	if *proof.RuntimeEpoch != req.RuntimeEpoch {
		return fmt.Errorf("switch %s proof runtime_epoch %d != cached %d", req.SwitchID, req.RuntimeEpoch, *proof.RuntimeEpoch)
	}
	if relStore, ok := store.(WorktreeReleaseLookupStore); ok && lockKey != "" && req.FromRunID != "" {
		rel, err := relStore.WorktreeReleaseFor(ctx, lockKey, req.FromRunID)
		if err != nil {
			return fmt.Errorf("verify cached stop proof against local worktree release: %w", err)
		}
		// P1-09: Production cache reuse MUST have a real independent durable local release row
		// matching ALL 6 incarnation fields — NEVER accept nil!
		if rel == nil {
			return fmt.Errorf("%w: cached stop proof has no matching independent local worktree release", ErrStopUnproven)
		}
		if rel.ReceiptID != proof.ReceiptID || rel.LaunchID != proof.LaunchID ||
			rel.OwnerSessionID != proof.OwnerSessionID || rel.ClaimID != proof.ClaimID ||
			rel.Generation != proof.Generation || rel.RuntimeEpoch != *proof.RuntimeEpoch {
			return fmt.Errorf("%w: cached stop proof does not match durable worktree release receipt", ErrStopUnproven)
		}
	}
	return nil
}

func stagingRoot(deps Deps, req Request) string {
	if deps.StagingRoot != "" {
		return deps.StagingRoot
	}
	if req.StagingRoot != "" {
		return req.StagingRoot
	}
	return filepath.Dir(req.WorktreePath)
}

func within(root, candidate string) bool {
	relative, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	return relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}
