package harnesssync

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
)

// ActionKind is one sync decision.
type ActionKind string

const (
	ActionInstall         ActionKind = "install"
	ActionUpdate          ActionKind = "update"
	ActionNoop            ActionKind = "noop"
	ActionMerged          ActionKind = "merged"
	ActionPendingApproval ActionKind = "pending_approval"
	ActionMergeRequired   ActionKind = "merge_required"
	ActionConflict        ActionKind = "conflict"
)

// PlanAction is one deterministic per-artifact decision.
type PlanAction struct {
	ArtifactID    string
	Kind          ArtifactKind
	Scope         string
	Action        ActionKind
	TargetPath    string
	ContentSHA256 string
	Reason        string
	Merge         *MergeProposal
}

// SyncPlan is the ordered plan for one bundle revision.
type SyncPlan struct {
	RevisionID     string
	Revision       int64
	ManifestSHA256 string
	GeneratedAt    time.Time
	Actions        []PlanAction
}

// AppliedAction records one applied or explicitly skipped decision.
type AppliedAction struct {
	ArtifactID    string
	Action        ActionKind
	TargetPath    string
	ContentSHA256 string
	Reason        string
}

// ApplyResult is the durable state after applying a plan.
type ApplyResult struct {
	Applied []AppliedAction
	Skipped []AppliedAction
	State   ManagedState
}

// Engine projects bundle revisions into one managed root. Every read and every
// mutation runs relative to that root, and every activation path re-checks the
// current exact approval of the sealed artifact it is about to project.
type Engine struct {
	ManagedRoot string
	BundleRoot  string
	Approvals   []ExecutableApprovalRecord
	Now         func() time.Time
	mu          sync.Mutex
	// swapHook is an unexported test-only injection point passed to
	// publishDirectoryUpdateOwned so production writeArtifactDirectory can be
	// tested at exact swap boundaries without duplicating swap plumbing.
	swapHook func(stage string) error
	// afterPlanDeriveHook is an unexported test-only injection point invoked
	// inside Apply immediately after plan derivation (and before staging or
	// publishing) so tests can simulate post-plan-derivation swaps.
	afterPlanDeriveHook func() error
}

// approvedOldDirectory captures the exact physical directory identity and
// provenance approved during Apply's plan derivation, plus an open *os.Root
// handle kept live through the captured-slot comparison so the OS cannot
// recycle the directory's inode/file-index during the swap.
type approvedOldDirectory struct {
	handle *os.Root
	fsID   string
	prov   ProvenanceEntry
}

func (a *approvedOldDirectory) close() {
	if a != nil && a.handle != nil {
		_ = a.handle.Close()
		a.handle = nil
	}
}

func closeApprovedDirs(dirs map[string]*approvedOldDirectory) {
	for _, d := range dirs {
		d.close()
	}
}

func (engine *Engine) now() time.Time {
	if engine.Now != nil {
		return engine.Now()
	}
	return time.Now().UTC()
}

func (engine *Engine) approved(artifact Artifact) bool {
	for _, record := range engine.Approvals {
		if record.ArtifactID == artifact.ID && record.ContentSHA256 == artifact.ContentSHA256 {
			return true
		}
	}
	return false
}

func (engine *Engine) managedRoot() (*os.Root, error) {
	return openRoot(engine.ManagedRoot, true)
}

// Plan computes a read-only projection plan. Unsafe paths fail the whole plan;
// unmanaged collisions, shape conflicts, and approval gates become explicit
// blocked actions.
func (engine *Engine) Plan(revision BundleRevision, state ManagedState) (SyncPlan, error) {
	sealed, err := sealedRevision(revision)
	if err != nil {
		return SyncPlan{}, err
	}
	root, err := engine.managedRoot()
	if err != nil {
		return SyncPlan{}, err
	}
	defer root.Close()
	plan, _, err := engine.planRevision(root, sealed, state, false)
	return plan, err
}

func (engine *Engine) planRevision(root *os.Root, revision BundleRevision, state ManagedState, retainApproved bool) (SyncPlan, map[string]*approvedOldDirectory, error) {
	plan := SyncPlan{
		RevisionID:     revision.ID,
		Revision:       revision.Revision,
		ManifestSHA256: revision.ManifestSHA256,
		GeneratedAt:    engine.now(),
		Actions:        make([]PlanAction, 0, len(revision.Artifacts)),
	}
	var approvedDirs map[string]*approvedOldDirectory
	if retainApproved {
		approvedDirs = make(map[string]*approvedOldDirectory)
	}
	resolvedTargets := make(map[string]string, len(revision.Artifacts))
	for _, artifact := range sortedArtifacts(revision.Artifacts) {
		if err := ensureNoSymlinkParent(root, artifact.TargetPath); err != nil {
			closeApprovedDirs(approvedDirs)
			return SyncPlan{}, nil, err
		}
		action, approvedOld, err := engine.planArtifact(root, revision, artifact, state, retainApproved)
		if err != nil {
			closeApprovedDirs(approvedDirs)
			return SyncPlan{}, nil, err
		}
		foldedTarget := strings.ToLower(action.TargetPath)
		if prev, dup := resolvedTargets[foldedTarget]; dup {
			approvedOld.close()
			closeApprovedDirs(approvedDirs)
			return SyncPlan{}, nil, fmt.Errorf("%w: artifacts %q and %q resolve to the same path %s", ErrUnsafePath, prev, artifact.ID, action.TargetPath)
		}
		resolvedTargets[foldedTarget] = artifact.ID
		if approvedOld != nil {
			approvedDirs[artifact.ID] = approvedOld
		}
		plan.Actions = append(plan.Actions, action)
	}
	return plan, approvedDirs, nil
}

func (engine *Engine) planArtifact(root *os.Root, revision BundleRevision, artifact Artifact, state ManagedState, retainApproved bool) (PlanAction, *approvedOldDirectory, error) {
	action := PlanAction{
		ArtifactID:    artifact.ID,
		Kind:          artifact.Kind,
		Scope:         artifact.Scope,
		ContentSHA256: artifact.ContentSHA256,
	}
	targetAbsolute, isDirectory, err := artifactTarget(engine.ManagedRoot, artifact)
	if err != nil {
		return PlanAction{}, nil, err
	}
	action.TargetPath = targetAbsolute
	if artifact.Executable() && !engine.approved(artifact) {
		action.Action = ActionPendingApproval
		action.Reason = "executable harness artifact requires an exact (artifact_id, content_sha256) approval"
		return action, nil, nil
	}
	if artifact.MixedConfig {
		planned, err := engine.planMixedConfig(root, revision, artifact, action)
		return planned, nil, err
	}
	return engine.planOwnedArtifact(root, artifact, isDirectory, action, state, provenanceFor(revision, artifact, engine.now()), retainApproved)
}

func (engine *Engine) planMixedConfig(root *os.Root, revision BundleRevision, artifact Artifact, action PlanAction) (PlanAction, error) {
	if err := ensureNoSymlinkParent(root, artifact.TargetPath); err != nil {
		return PlanAction{}, err
	}
	info, err := root.Lstat(artifact.TargetPath)
	exists := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return PlanAction{}, err
	}
	var current []byte
	if exists {
		if info.Mode()&fs.ModeSymlink != 0 {
			return PlanAction{}, fmt.Errorf("%w: target %s is a symlink", ErrUnsafePath, artifact.TargetPath)
		}
		if !info.Mode().IsRegular() {
			action.Action = ActionConflict
			action.Reason = "mixed config target is not a regular file"
			return action, nil
		}
		if current, err = root.ReadFile(artifact.TargetPath); err != nil {
			return PlanAction{}, err
		}
	}
	proposal, err := buildMergeProposal(revision, artifact, current, engine.now())
	if errors.Is(err, ErrShapeConflict) {
		action.Action = ActionConflict
		action.Reason = "managed key would replace an unmanaged user value"
		return action, nil
	}
	if err != nil {
		return PlanAction{}, err
	}
	// Classify the effective merged JSON configuration, not only the desired
	// fragment, so a mixed config that activates an MCP server, hook, or local
	// command through the merged result cannot bypass executable approval.
	if (artifact.Executable() || effectiveConfigCanExecute(proposal.merged)) && !engine.approved(artifact) {
		action.Action = ActionPendingApproval
		action.Reason = "executable mixed config requires an exact (artifact_id, content_sha256) approval"
		return action, nil
	}
	action.Merge = &proposal
	if bytes.Equal(current, proposal.merged) {
		action.Action = ActionNoop
		return action, nil
	}
	action.Action = ActionMergeRequired
	action.Reason = "mixed user+team config requires explicit user-applied merge"
	return action, nil
}

func (engine *Engine) planOwnedArtifact(root *os.Root, artifact Artifact, isDirectory bool, action PlanAction, state ManagedState, expected ProvenanceEntry, retainApproved bool) (PlanAction, *approvedOldDirectory, error) {
	if err := ensureNoSymlinkParent(root, artifact.TargetPath); err != nil {
		return PlanAction{}, nil, err
	}
	info, err := root.Lstat(artifact.TargetPath)
	if errors.Is(err, fs.ErrNotExist) {
		if isDirectory {
			// Read-only Plan never mutates disk; if an interrupted daemon-owned
			// swap left a verified backup in .symmetry-txn, report Update so
			// Apply's serialized recovery reconciles it cleanly.
			if pending, pErr := hasPendingOwnedDirectorySwap(root, artifact.TargetPath, artifact.ID); pErr != nil {
				return PlanAction{}, nil, pErr
			} else if pending {
				action.Action = ActionUpdate
				return action, nil, nil
			}
		}
		action.Action = ActionInstall
		return action, nil, nil
	}
	if err != nil {
		return PlanAction{}, nil, err
	}
	if specialEntry(info) {
		return PlanAction{}, nil, fmt.Errorf("%w: target %s is not a regular file or directory", ErrUnsafePath, artifact.TargetPath)
	}
	if isDirectory {
		return engine.planOwnedDirectory(root, artifact, info, action, expected, retainApproved)
	}
	if info.IsDir() {
		action.Action = ActionConflict
		action.Reason = "unmanaged directory occupies a managed file path"
		return action, nil, nil
	}
	entry, ok := state.Entries[artifact.TargetPath]
	if !ok || entry.ArtifactID != artifact.ID {
		action.Action = ActionConflict
		action.Reason = "unmanaged path collision"
		return action, nil, nil
	}
	content, err := root.ReadFile(artifact.TargetPath)
	if err != nil {
		return PlanAction{}, nil, err
	}
	if sha256Hex(content) == sha256Hex(artifact.Files[0].Content) && modeEquivalent(artifact.Files[0].Mode, info.Mode()) {
		action.Action = ActionNoop
		return action, nil, nil
	}
	action.Action = ActionUpdate
	return action, nil, nil
}

func (engine *Engine) planOwnedDirectory(root *os.Root, artifact Artifact, info fs.FileInfo, action PlanAction, expected ProvenanceEntry, retainApproved bool) (PlanAction, *approvedOldDirectory, error) {
	if !info.IsDir() {
		action.Action = ActionConflict
		action.Reason = "unmanaged file occupies a managed directory path"
		return action, nil, nil
	}
	parentRoot, baseName, err := openNonReparseParent(root, artifact.TargetPath, false)
	if err != nil {
		return PlanAction{}, nil, err
	}
	defer parentRoot.Close()
	dirRoot, err := openVerifiedChildDirRoot(parentRoot, baseName, 0o700, false)
	if err != nil {
		return PlanAction{}, nil, err
	}
	keepDirRoot := false
	defer func() {
		if !keepDirRoot {
			_ = dirRoot.Close()
		}
	}()
	receipt, ok, err := readProvenanceReceipt(dirRoot, ".")
	if err != nil {
		return PlanAction{}, nil, err
	}
	if !ok || receipt.ArtifactID != artifact.ID {
		action.Action = ActionConflict
		action.Reason = "unmanaged path collision"
		return action, nil, nil
	}
	diskDigest, err := directoryContentDigest(dirRoot, ".")
	if err != nil {
		return PlanAction{}, nil, err
	}
	// A no-op still has to name the delivering revision, so a receipt left by
	// an earlier revision is republished rather than treated as current.
	if diskDigest == expectedDirectoryDigest(artifact.Files) && receiptMatches(receipt, expected) {
		action.Action = ActionNoop
		return action, nil, nil
	}
	action.Action = ActionUpdate
	if !retainApproved {
		return action, nil, nil
	}
	fsID, err := verifiedDirFSIdentity(dirRoot)
	if err != nil {
		return PlanAction{}, nil, err
	}
	keepDirRoot = true
	return action, &approvedOldDirectory{
		handle: dirRoot,
		fsID:   fsID,
		prov:   receipt,
	}, nil
}

// receiptMatches compares the identity a receipt must carry to name the
// revision that delivered the current projection. Only the receive timestamp is
// allowed to differ.
func receiptMatches(receipt, expected ProvenanceEntry) bool {
	return receipt.ArtifactID == expected.ArtifactID &&
		receipt.Kind == expected.Kind &&
		receipt.Scope == expected.Scope &&
		receipt.BundleRevisionID == expected.BundleRevisionID &&
		receipt.BundleRevision == expected.BundleRevision &&
		receipt.ManifestSHA256 == expected.ManifestSHA256 &&
		receipt.ContentSHA256 == expected.ContentSHA256 &&
		receipt.TargetPath == expected.TargetPath
}

// Apply re-derives the plan from the sealed revision and the current on-disk
// state, refuses any supplied plan that does not match it, and writes only
// owned artifacts. Mixed-config bodies are never written here.
func (engine *Engine) Apply(revision BundleRevision, plan SyncPlan, state ManagedState) (ApplyResult, error) {
	engine.mu.Lock()
	defer engine.mu.Unlock()
	sealed, err := sealedRevision(revision)
	if err != nil {
		return ApplyResult{}, err
	}
	if plan.ManifestSHA256 != sealed.ManifestSHA256 {
		return ApplyResult{}, fmt.Errorf("%w: plan manifest %q does not match revision %q", ErrBundleIntegrity, plan.ManifestSHA256, sealed.ManifestSHA256)
	}
	if plan.RevisionID != sealed.ID || plan.Revision != sealed.Revision {
		return ApplyResult{}, fmt.Errorf("%w: plan revision (%q, v%d) does not match (%q, v%d)", ErrStalePlan, plan.RevisionID, plan.Revision, sealed.ID, sealed.Revision)
	}
	root, err := engine.managedRoot()
	if err != nil {
		return ApplyResult{}, err
	}
	defer root.Close()
	for _, artifact := range sortedArtifacts(sealed.Artifacts) {
		if artifact.Kind == ArtifactSkill || len(artifact.Files) > 1 {
			if err := reconcileDirectorySwap(root, artifact.TargetPath, artifact.ID); err != nil {
				return ApplyResult{}, err
			}
		}
	}
	state, err = engine.reconcileInterruptedFileInstallsLocked(root, state)
	if err != nil {
		return ApplyResult{}, err
	}
	derived, approvedDirs, err := engine.planRevision(root, sealed, state, true)
	if err != nil {
		return ApplyResult{}, err
	}
	defer closeApprovedDirs(approvedDirs)
	if err := comparePlans(plan, derived); err != nil {
		return ApplyResult{}, err
	}
	if engine.afterPlanDeriveHook != nil {
		if err := engine.afterPlanDeriveHook(); err != nil {
			return ApplyResult{}, err
		}
	}
	byID := make(map[string]Artifact, len(sealed.Artifacts))
	for _, artifact := range sealed.Artifacts {
		byID[artifact.ID] = artifact
	}
	result := ApplyResult{State: state.Clone()}
	for _, action := range derived.Actions {
		artifact := byID[action.ArtifactID]
		applied := AppliedAction{
			ArtifactID:    action.ArtifactID,
			Action:        action.Action,
			TargetPath:    action.TargetPath,
			ContentSHA256: action.ContentSHA256,
			Reason:        action.Reason,
		}
		switch action.Action {
		case ActionPendingApproval, ActionMergeRequired, ActionConflict:
			result.Skipped = append(result.Skipped, applied)
			continue
		case ActionNoop:
			result.State.setEntry(provenanceFor(sealed, artifact, engine.now()))
			if action.Merge != nil {
				result.State.setManagedValues(action.Merge.TargetPath, action.Merge.ManagedValues)
				result.State.setCredentialReferences(action.Merge.TargetPath, action.Merge.CredentialReferences)
			}
			result.Applied = append(result.Applied, applied)
			continue
		case ActionInstall, ActionUpdate:
			if artifact.MixedConfig {
				return ApplyResult{}, fmt.Errorf("harnesssync: artifact %q is a mixed config; use ApplyMerge", artifact.ID)
			}
			entry := provenanceFor(sealed, artifact, engine.now())
			approvedOld := approvedDirs[artifact.ID]
			if err := engine.writeArtifact(root, artifact, entry, action.Action == ActionInstall, state, approvedOld); err != nil {
				return ApplyResult{}, err
			}
			if approvedOld != nil {
				approvedOld.close()
				delete(approvedDirs, artifact.ID)
			}
			result.State.setEntry(entry)
			result.Applied = append(result.Applied, applied)
			continue
		default:
			return ApplyResult{}, fmt.Errorf("harnesssync: unsupported plan action %q", action.Action)
		}
	}
	return result, nil
}

// ReconcileInterruptedSwaps runs serialized recovery for any interrupted
// daemon-owned directory swaps belonging to revision's directory artifacts.
func (engine *Engine) ReconcileInterruptedSwaps(revision BundleRevision) error {
	engine.mu.Lock()
	defer engine.mu.Unlock()
	sealed, err := sealedRevision(revision)
	if err != nil {
		return err
	}
	root, err := engine.managedRoot()
	if err != nil {
		return err
	}
	defer root.Close()
	for _, artifact := range sortedArtifacts(sealed.Artifacts) {
		if artifact.Kind == ArtifactSkill || len(artifact.Files) > 1 {
			if err := reconcileDirectorySwap(root, artifact.TargetPath, artifact.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

func (engine *Engine) writeArtifact(root *os.Root, artifact Artifact, entry ProvenanceEntry, install bool, state ManagedState, approvedOld *approvedOldDirectory) error {
	if err := ensureNoSymlinkParent(root, artifact.TargetPath); err != nil {
		return err
	}
	if artifact.Kind == ArtifactSkill || len(artifact.Files) > 1 {
		return writeArtifactDirectory(root, artifact, entry, install, approvedOld, engine.swapHook)
	}
	info, err := root.Lstat(artifact.TargetPath)
	if err == nil {
		if install {
			return ErrUnmanagedCollision
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%w: target %s is a symlink", ErrUnsafePath, artifact.TargetPath)
		}
		if info.IsDir() {
			return ErrUnmanagedCollision
		}
		prev, ok := state.Entries[artifact.TargetPath]
		if !ok || prev.ArtifactID != artifact.ID {
			return ErrUnmanagedCollision
		}
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	// Single files have no in-tree provenance receipt, so announce the exact
	// projection durably before publishing it. If the daemon dies before
	// ManagedState is persisted, reconciliation adopts the file instead of
	// classifying the daemon's own output as an unmanaged collision forever.
	txnRoot, err := openPrivateTxnRoot(root)
	if err != nil {
		return err
	}
	defer txnRoot.Close()
	intentName := txnFileIntentName(artifact.TargetPath)
	if err := recordFileWriteIntent(txnRoot, entry, artifact.Files[0]); err != nil {
		return err
	}
	if err := writeFileAtomically(root, artifact.TargetPath, artifact.Files[0].Content, artifact.Files[0].Mode, install); err != nil {
		// Nothing was published; the intent must never later claim an
		// unrelated file.
		_ = txnRoot.Remove(intentName)
		return err
	}
	return nil
}

func comparePlans(supplied, derived SyncPlan) error {
	if supplied.ManifestSHA256 != derived.ManifestSHA256 ||
		supplied.RevisionID != derived.RevisionID ||
		supplied.Revision != derived.Revision ||
		len(supplied.Actions) != len(derived.Actions) {
		return ErrStalePlan
	}
	for index, action := range supplied.Actions {
		current := derived.Actions[index]
		if action.ArtifactID != current.ArtifactID ||
			action.Action != current.Action ||
			action.ContentSHA256 != current.ContentSHA256 ||
			action.Kind != current.Kind ||
			action.TargetPath != current.TargetPath {
			return fmt.Errorf("%w: artifact %q", ErrStalePlan, action.ArtifactID)
		}
	}
	return nil
}

func sealedRevision(revision BundleRevision) (BundleRevision, error) {
	sealed := cloneRevision(revision)
	if err := SealBundle(&sealed); err != nil {
		return BundleRevision{}, err
	}
	return sealed, nil
}

func provenanceFor(revision BundleRevision, artifact Artifact, receivedAt time.Time) ProvenanceEntry {
	return ProvenanceEntry{
		ArtifactID:       artifact.ID,
		Kind:             artifact.Kind,
		Scope:            artifact.Scope,
		BundleRevisionID: revision.ID,
		BundleRevision:   revision.Revision,
		ManifestSHA256:   revision.ManifestSHA256,
		ContentSHA256:    artifact.ContentSHA256,
		TargetPath:       artifact.TargetPath,
		ReceivedAt:       receivedAt,
	}
}

func writeArtifactDirectory(root *os.Root, artifact Artifact, entry ProvenanceEntry, install bool, approvedOld *approvedOldDirectory, swapHook func(stage string) error) error {
	if err := reconcileDirectorySwap(root, artifact.TargetPath, artifact.ID); err != nil {
		return err
	}
	parentRoot, baseName, err := openNonReparseParent(root, artifact.TargetPath, true)
	if err != nil {
		return err
	}
	defer parentRoot.Close()
	if install {
		if _, err := parentRoot.Lstat(baseName); err == nil {
			return ErrUnmanagedCollision
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		temporary, err := newTempDir(parentRoot, ".", ".symmetry-stage-")
		if err != nil {
			return err
		}
		cleanup := true
		defer func() {
			if cleanup {
				_ = parentRoot.RemoveAll(temporary)
			}
		}()
		if err := writeArtifactFiles(parentRoot, temporary, artifact.Files); err != nil {
			return err
		}
		receipt, err := json.MarshalIndent(entry, "", "  ")
		if err != nil {
			return err
		}
		if err := writeFileInRoot(parentRoot, path.Join(temporary, provenanceFileName), append(receipt, '\n'), 0o644); err != nil {
			return err
		}
		if err := renameNoReplaceDir(parentRoot, temporary, baseName); err != nil {
			return err
		}
		cleanup = false
		return nil
	}

	txnRoot, err := openPrivateTxnRoot(root)
	if err != nil {
		return err
	}
	defer txnRoot.Close()
	txnID := randomSuffix()
	stagedRel := txnStagedName(artifact.TargetPath, txnID)
	if err := txnRoot.Mkdir(stagedRel, 0o700); err != nil {
		return err
	}
	// Direct deferred RemoveAll owns stagedRel ONLY while it is unreceipted.
	// Once publishDirectoryUpdateOwned publishes the swap receipt, cleanup
	// ownership transfers exclusively to the receipt/replay cleanup-slot path.
	cleanupUnreceipted := true
	defer func() {
		if cleanupUnreceipted {
			_ = txnRoot.RemoveAll(stagedRel)
		}
	}()
	if err := writeArtifactFiles(txnRoot, stagedRel, artifact.Files); err != nil {
		return err
	}
	entry.SwapToken = txnID + "-" + randomSuffix()
	receipt, err := json.MarshalIndent(entry, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFileInRoot(txnRoot, path.Join(stagedRel, provenanceFileName), append(receipt, '\n'), 0o644); err != nil {
		return err
	}
	receiptPublished, err := publishDirectoryUpdateOwned(root, txnRoot, parentRoot, artifact.TargetPath, baseName, artifact.ID, txnID, approvedOld, swapHook)
	if receiptPublished {
		cleanupUnreceipted = false
	}
	if err != nil {
		return err
	}
	cleanupUnreceipted = false
	return nil
}

func writeArtifactFiles(root *os.Root, base string, files []ArtifactFile) error {
	if err := root.MkdirAll(base, 0o700); err != nil {
		return err
	}
	for _, file := range files {
		destination := path.Join(base, file.Path)
		if parent := path.Dir(destination); parent != base {
			if err := root.MkdirAll(parent, 0o700); err != nil {
				return err
			}
		}
		if err := writeFileInRoot(root, destination, file.Content, file.Mode); err != nil {
			return err
		}
	}
	return nil
}

func writeFileInRoot(root *os.Root, destination string, content []byte, mode fs.FileMode) error {
	file, err := root.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := file.Write(content); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return root.Chmod(destination, mode)
}

func writeFileAtomically(root *os.Root, relative string, content []byte, mode fs.FileMode, createExclusive bool) error {
	parentRoot, baseName, err := openNonReparseParent(root, relative, true)
	if err != nil {
		return err
	}
	defer parentRoot.Close()
	if createExclusive {
		return createExclusiveFileAtomically(parentRoot, baseName, content, mode)
	}
	temporary := ".symmetry-" + randomSuffix() + ".tmp"
	if err := writeFileInRoot(parentRoot, temporary, content, mode); err != nil {
		return err
	}
	if reparse, rErr := isPlatformReparsePoint(parentRoot, baseName); rErr == nil && reparse {
		_ = parentRoot.Remove(temporary)
		return fmt.Errorf("%w: target %s is a reparse point", ErrUnsafePath, relative)
	}
	// Windows refuses to rename over a read-only file, which would leave a
	// mode-only drift unrepairable.
	if info, iErr := parentRoot.Lstat(baseName); iErr == nil && info.Mode().Perm()&0o200 == 0 {
		if err := parentRoot.Chmod(baseName, info.Mode().Perm()|0o200); err != nil {
			_ = parentRoot.Remove(temporary)
			return err
		}
	}
	if err := parentRoot.Rename(temporary, baseName); err != nil {
		_ = parentRoot.Remove(temporary)
		return err
	}
	return nil
}

func readProvenanceReceipt(root *os.Root, directory string) (ProvenanceEntry, bool, error) {
	relative := path.Join(directory, provenanceFileName)
	info, err := root.Lstat(relative)
	if errors.Is(err, fs.ErrNotExist) {
		return ProvenanceEntry{}, false, nil
	}
	if err != nil {
		return ProvenanceEntry{}, false, err
	}
	if specialEntry(info) {
		return ProvenanceEntry{}, false, fmt.Errorf("%w: provenance receipt is not a regular file", ErrUnsafePath)
	}
	content, err := root.ReadFile(relative)
	if err != nil {
		return ProvenanceEntry{}, false, err
	}
	var entry ProvenanceEntry
	if err := json.Unmarshal(content, &entry); err != nil {
		return ProvenanceEntry{}, false, nil
	}
	if entry.ArtifactID == "" {
		return ProvenanceEntry{}, false, nil
	}
	return entry, true, nil
}

func directoryContentDigest(root *os.Root, directory string) (string, error) {
	type entry struct {
		name string
		mode fs.FileMode
	}
	var entries []entry
	err := walkTree(root, directory, func(name string, info fs.FileInfo) error {
		if specialEntry(info) {
			return fmt.Errorf("%w: managed directory contains special file or link %s", ErrUnsafePath, name)
		}
		if info.IsDir() || name == provenanceFileName {
			return nil
		}
		entries = append(entries, entry{name: name, mode: info.Mode()})
		return nil
	})
	if err != nil {
		return "", err
	}
	slices.SortFunc(entries, func(a, b entry) int { return strings.Compare(a.name, b.name) })
	digest := newContentDigest()
	for _, item := range entries {
		content, err := root.ReadFile(path.Join(directory, item.name))
		if err != nil {
			return "", err
		}
		digest.add(item.name, item.mode, content)
	}
	return digest.finish(), nil
}

func expectedDirectoryDigest(files []ArtifactFile) string {
	sorted := slices.Clone(files)
	slices.SortFunc(sorted, func(a, b ArtifactFile) int { return strings.Compare(a.Path, b.Path) })
	digest := newContentDigest()
	for _, file := range sorted {
		digest.add(file.Path, file.Mode, file.Content)
	}
	return digest.finish()
}
