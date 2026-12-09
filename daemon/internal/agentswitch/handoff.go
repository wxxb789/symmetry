package agentswitch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/state"
)

// ErrStopUnproven reports an unproven physical stop; the target writer is never admitted.
var ErrStopUnproven = errors.New("prior writer stop is unproven")

// ErrWorktreeBusy reports a contradicting local worktree owner.
var ErrWorktreeBusy = errors.New("local worktree is owned by another run or switch")

// StopProof is the durable OS process-tree exit proof.
type StopProof struct {
	WaitStopped bool   `json:"wait_stopped"`
	OSMechanism string `json:"os_mechanism"`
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
	SwitchID     string
	WorktreeID   string
	WorktreePath string
	StagingRoot  string
	TargetKind   string
	FromRunID    string
	Source       Source
	Context      ContextInputs
}

// Store is the durable local switch fence.
type Store interface {
	ClaimLocalWorktreeLock(ctx context.Context, worktreeID, ownerRunID, ownerSessionID, switchID string) (bool, error)
	ReleaseLocalWorktreeLock(ctx context.Context, worktreeID, switchID string) error
	RecordSwitchSeedAttempt(ctx context.Context, attempt state.SwitchSeedAttempt) error
}

// StopFunc proves the entire prior process tree is gone.
type StopFunc func(ctx context.Context) (StopProof, error)

// Converter invokes ccc for one evidenced direction.
type Converter interface {
	Available(target string) bool
	Continue(ctx context.Context, dir string, source Source, target, stagingDir string) (Conversion, error)
}

// GitFunc captures post-stop worktree state.
type GitFunc func(ctx context.Context, dir string) (GitSnapshot, error)

// Deps are the switch's injected boundaries.
type Deps struct {
	Store       Store
	Stop        StopFunc
	Converter   Converter
	GitStatus   GitFunc
	StagingRoot string
}

// Execute runs stop -> capture -> seed -> install under one local switch fence.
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

	claimed, err := deps.Store.ClaimLocalWorktreeLock(ctx, req.WorktreeID, req.FromRunID, "", req.SwitchID)
	if err != nil {
		return Result{}, err
	}
	if !claimed {
		return Result{}, ErrWorktreeBusy
	}

	result := Result{SwitchID: req.SwitchID}

	if deps.Stop == nil {
		result.Blocked = true
		return result, ErrStopUnproven
	}
	proof, err := deps.Stop(ctx)
	if err != nil || !validStopProof(proof) {
		result.Blocked = true
		if err != nil {
			return result, fmt.Errorf("%w: %v", ErrStopUnproven, err)
		}
		return result, fmt.Errorf("%w: no OS WaitStopped receipt", ErrStopUnproven)
	}
	result.StopProof = proof

	if deps.GitStatus != nil {
		snapshot, err := deps.GitStatus(ctx, req.WorktreePath)
		if err != nil {
			return rollback(ctx, deps, req, result, fmt.Errorf("capture post-stop git state: %w", err))
		}
		result.PostStopGit = snapshot
	}

	root := stagingRoot(deps, req)
	stagingDir := filepath.Join(root, req.SwitchID)
	if !within(root, stagingDir) {
		return rollback(ctx, deps, req, result, errors.New("switch staging path escapes its root"))
	}
	if err := os.MkdirAll(stagingDir, 0o700); err != nil {
		return rollback(ctx, deps, req, result, err)
	}

	if err := deps.Store.RecordSwitchSeedAttempt(ctx, state.SwitchSeedAttempt{
		SwitchID:   req.SwitchID,
		StagingDir: stagingDir,
		TargetKind: req.TargetKind,
		State:      "staging",
	}); err != nil {
		return rollback(ctx, deps, req, result, err)
	}

	if deps.Converter != nil && EvidencedTargets[req.TargetKind] && deps.Converter.Available(req.TargetKind) {
		return convert(ctx, deps, req, result, stagingDir)
	}

	return fallback(ctx, deps, req, result, stagingDir)
}

func convert(ctx context.Context, deps Deps, req Request, result Result, stagingDir string) (Result, error) {
	conversion, err := deps.Converter.Continue(ctx, req.WorktreePath, req.Source, req.TargetKind, stagingDir)
	if err != nil {
		return rollback(ctx, deps, req, result, err)
	}
	if !conversion.Converted || !conversion.Installed || !conversion.Loaded || conversion.SeededTargetSession == "" {
		return rollback(ctx, deps, req, result, errors.New("ccc conversion did not prove converted+installed+loaded"))
	}

	markerPath, err := WriteMarker(stagingDir, Marker{
		SwitchID:            req.SwitchID,
		SeededTargetSession: conversion.SeededTargetSession,
	})
	if err != nil {
		return rollback(ctx, deps, req, result, err)
	}

	if err := deps.Store.RecordSwitchSeedAttempt(ctx, state.SwitchSeedAttempt{
		SwitchID:            req.SwitchID,
		StagingDir:          stagingDir,
		TargetKind:          req.TargetKind,
		SeededTargetSession: conversion.SeededTargetSession,
		State:               "installed",
	}); err != nil {
		return rollback(ctx, deps, req, result, err)
	}

	if err := deps.Store.ReleaseLocalWorktreeLock(ctx, req.WorktreeID, req.SwitchID); err != nil {
		return rollback(ctx, deps, req, result, err)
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

func fallback(ctx context.Context, deps Deps, req Request, result Result, stagingDir string) (Result, error) {
	bundle, err := WriteSeed(stagingDir, req.SwitchID, req.Context)
	if err != nil {
		return rollback(ctx, deps, req, result, err)
	}

	if err := deps.Store.RecordSwitchSeedAttempt(ctx, state.SwitchSeedAttempt{
		SwitchID:   req.SwitchID,
		StagingDir: stagingDir,
		TargetKind: req.TargetKind,
		State:      "constructed",
	}); err != nil {
		return rollback(ctx, deps, req, result, err)
	}

	if err := deps.Store.ReleaseLocalWorktreeLock(ctx, req.WorktreeID, req.SwitchID); err != nil {
		return rollback(ctx, deps, req, result, err)
	}

	result.Fidelity = Fidelity{
		Converted:           false,
		Installed:           false,
		Loaded:              false,
		Resumed:             nil,
		SeededTargetSession: "constructed:" + bundle.Digest[:16],
		Losses: Losses{
			FallbackConstructed: 1,
			AbortedPartialTool:  1,
		},
	}
	result.SeedPath = bundle.Path
	return result, nil
}

func rollback(ctx context.Context, deps Deps, req Request, result Result, cause error) (Result, error) {
	stagingDir := filepath.Join(stagingRoot(deps, req), req.SwitchID)
	_ = os.RemoveAll(stagingDir)
	_ = deps.Store.RecordSwitchSeedAttempt(ctx, state.SwitchSeedAttempt{
		SwitchID:   req.SwitchID,
		StagingDir: stagingDir,
		TargetKind: req.TargetKind,
		State:      "rolled_back",
	})
	_ = deps.Store.ReleaseLocalWorktreeLock(ctx, req.WorktreeID, req.SwitchID)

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
