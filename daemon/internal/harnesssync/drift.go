package harnesssync

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
)

// DriftReport explains why an instance's projected harness differs from the
// selected bundle revision.
type DriftReport struct {
	BundleRevisionID string
	Revision         int64
	ManifestSHA256   string
	Missing          []string
	Modified         []string
	Untracked        []string
	PendingApproval  []string
	MergeRequired    []string
	Provenance       []ProvenanceEntry
}

// Clean reports whether the projection matches the bundle with no blocking
// gates or stale artifacts.
func (report DriftReport) Clean() bool {
	return len(report.Missing) == 0 &&
		len(report.Modified) == 0 &&
		len(report.Untracked) == 0 &&
		len(report.PendingApproval) == 0 &&
		len(report.MergeRequired) == 0
}

// Drift compares persisted provenance and the on-disk projection against one
// revision. It is read-only.
func (engine *Engine) Drift(revision BundleRevision, state ManagedState) (DriftReport, error) {
	sealed, err := sealedRevision(revision)
	if err != nil {
		return DriftReport{}, err
	}
	root, err := engine.managedRoot()
	if err != nil {
		return DriftReport{}, err
	}
	defer root.Close()
	report := DriftReport{
		BundleRevisionID: sealed.ID,
		Revision:         sealed.Revision,
		ManifestSHA256:   sealed.ManifestSHA256,
		Missing:          []string{},
		Modified:         []string{},
		Untracked:        []string{},
		PendingApproval:  []string{},
		MergeRequired:    []string{},
		Provenance:       []ProvenanceEntry{},
	}
	desiredTargets := make(map[string]struct{}, len(sealed.Artifacts))
	for _, artifact := range sortedArtifacts(sealed.Artifacts) {
		desiredTargets[artifact.TargetPath] = struct{}{}
		entry, installed := state.ProvenanceFor(artifact.ID, artifact.TargetPath)
		if installed {
			report.Provenance = append(report.Provenance, entry)
		}
		if artifact.Executable() && !engine.approved(artifact) {
			report.PendingApproval = append(report.PendingApproval, artifact.ID)
			continue
		}
		if !installed {
			report.Missing = append(report.Missing, artifact.ID)
			continue
		}
		expectedEntry := provenanceFor(sealed, artifact, engine.now())
		if !receiptMatches(entry, expectedEntry) {
			report.Modified = append(report.Modified, artifact.ID)
			continue
		}
		if err := engine.driftArtifact(root, sealed, artifact, &report); err != nil {
			return DriftReport{}, err
		}
	}
	for target := range state.Entries {
		if _, desired := desiredTargets[target]; !desired {
			report.Untracked = append(report.Untracked, target)
		}
	}
	slices.Sort(report.Untracked)
	return report, nil
}

func (engine *Engine) driftArtifact(root *os.Root, revision BundleRevision, artifact Artifact, report *DriftReport) error {
	if err := ensureNoSymlinkParent(root, artifact.TargetPath); err != nil {
		return err
	}
	if artifact.MixedConfig {
		current, exists, err := readManagedFile(root, artifact.TargetPath)
		if err != nil {
			return err
		}
		if !exists {
			report.Missing = append(report.Missing, artifact.ID)
			return nil
		}
		proposal, err := buildMergeProposal(revision, artifact, current, engine.now())
		if errors.Is(err, ErrShapeConflict) {
			report.MergeRequired = append(report.MergeRequired, artifact.ID)
			return nil
		}
		if err != nil {
			return err
		}
		if !bytes.Equal(current, proposal.merged) {
			report.MergeRequired = append(report.MergeRequired, artifact.ID)
		}
		return nil
	}
	info, err := root.Lstat(artifact.TargetPath)
	if errors.Is(err, fs.ErrNotExist) {
		report.Missing = append(report.Missing, artifact.ID)
		return nil
	}
	if err != nil {
		return err
	}
	if artifact.Kind == ArtifactSkill || len(artifact.Files) > 1 {
		if !info.IsDir() {
			report.Modified = append(report.Modified, artifact.ID)
			return nil
		}
		receipt, ok, err := readProvenanceReceipt(root, artifact.TargetPath)
		if err != nil {
			return err
		}
		expected := provenanceFor(revision, artifact, engine.now())
		if !ok || !receiptMatches(receipt, expected) {
			report.Modified = append(report.Modified, artifact.ID)
			return nil
		}
		diskDigest, err := directoryContentDigest(root, artifact.TargetPath)
		if err != nil {
			return err
		}
		if diskDigest != expectedDirectoryDigest(artifact.Files) {
			report.Modified = append(report.Modified, artifact.ID)
		}
		return nil
	}
	content, exists, err := readManagedFile(root, artifact.TargetPath)
	if err != nil {
		return err
	}
	if !exists {
		report.Missing = append(report.Missing, artifact.ID)
		return nil
	}
	if sha256Hex(content) != sha256Hex(artifact.Files[0].Content) || !modeEquivalent(artifact.Files[0].Mode, info.Mode()) {
		report.Modified = append(report.Modified, artifact.ID)
	}
	return nil
}

func readManagedFile(root *os.Root, relative string) ([]byte, bool, error) {
	info, err := root.Lstat(relative)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		return nil, false, fmt.Errorf("%w: refusing symlink %s", ErrUnsafePath, relative)
	}
	if info.IsDir() {
		return nil, false, fmt.Errorf("%w: %s is a directory", ErrUnsafePath, relative)
	}
	content, err := root.ReadFile(relative)
	if err != nil {
		return nil, false, err
	}
	return content, true, nil
}

// Explain renders the provenance answer for "why did this instance receive
// artifact X?".
func (state ManagedState) Explain(artifactID, targetPath string) string {
	entry, ok := state.ProvenanceFor(artifactID, targetPath)
	if !ok {
		return fmt.Sprintf("no bundle provenance recorded for %s", strings.TrimSpace(artifactID))
	}
	return entry.Summary()
}
