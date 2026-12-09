package harnesssync

import (
	"errors"
	"fmt"
	"os"
	"sort"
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
	if strings.TrimSpace(engine.ManagedRoot) == "" {
		return DriftReport{}, errors.New("harnesssync: engine has no managed root")
	}
	if err := SealBundle(&revision); err != nil {
		return DriftReport{}, err
	}
	report := DriftReport{
		BundleRevisionID: revision.ID,
		Revision:         revision.Revision,
		ManifestSHA256:   revision.ManifestSHA256,
		Missing:          []string{},
		Modified:         []string{},
		Untracked:        []string{},
		PendingApproval:  []string{},
		MergeRequired:    []string{},
		Provenance:       []ProvenanceEntry{},
	}
	desiredTargets := make(map[string]struct{}, len(revision.Artifacts))
	for _, artifact := range sortedArtifacts(revision) {
		desiredTargets[artifact.TargetPath] = struct{}{}
		if entry, ok := state.ProvenanceFor(artifact.ID); ok {
			report.Provenance = append(report.Provenance, entry)
		}
		if artifact.Executable() && !engine.approved(artifact) {
			report.PendingApproval = append(report.PendingApproval, artifact.ID)
			continue
		}
		entry, installed := state.ProvenanceFor(artifact.ID)
		if !installed || entry.TargetPath != artifact.TargetPath {
			report.Missing = append(report.Missing, artifact.ID)
			continue
		}
		targetAbsolute, isDirectory, err := artifactTarget(engine.ManagedRoot, artifact)
		if err != nil {
			return DriftReport{}, err
		}
		if artifact.MixedConfig {
			current, _, err := readOptionalFile(targetAbsolute)
			if err != nil {
				return DriftReport{}, err
			}
			proposal, err := buildMergeProposal(revision, artifact, current, engine.now())
			if err != nil {
				return DriftReport{}, err
			}
			if proposal.UnifiedDiff != "" {
				report.MergeRequired = append(report.MergeRequired, artifact.ID)
			}
			continue
		}
		if isDirectory {
			info, err := os.Lstat(targetAbsolute)
			if os.IsNotExist(err) {
				report.Missing = append(report.Missing, artifact.ID)
				continue
			}
			if err != nil {
				return DriftReport{}, err
			}
			if !info.IsDir() {
				report.Modified = append(report.Modified, artifact.ID)
				continue
			}
			diskDigest, err := directoryContentDigest(targetAbsolute)
			if err != nil {
				return DriftReport{}, err
			}
			if diskDigest != expectedDirectoryDigest(artifact.Files) {
				report.Modified = append(report.Modified, artifact.ID)
			}
			continue
		}
		content, exists, err := readOptionalFile(targetAbsolute)
		if err != nil {
			return DriftReport{}, err
		}
		if !exists {
			report.Missing = append(report.Missing, artifact.ID)
			continue
		}
		if sha256Hex(content) != sha256Hex(artifact.Files[0].Content) {
			report.Modified = append(report.Modified, artifact.ID)
		}
	}
	for target := range state.Entries {
		if _, desired := desiredTargets[target]; !desired {
			report.Untracked = append(report.Untracked, target)
		}
	}
	sort.Strings(report.Untracked)
	return report, nil
}

// Explain renders the provenance answer for "why did this instance receive
// artifact X?".
func (state ManagedState) Explain(artifactID string) string {
	entry, ok := state.ProvenanceFor(artifactID)
	if !ok {
		return fmt.Sprintf("no bundle provenance recorded for %s", artifactID)
	}
	return entry.Summary()
}
