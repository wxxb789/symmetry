package cutover

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/contracts"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

// DrainStatus mirrors Control's `CutoverDrainStatus` response from `/api/v2/cutover/drain`.
type DrainStatus struct {
	State           string  `json:"state"`
	DrainID         *string `json:"drain_id,omitempty"`
	DrainEpoch      int64   `json:"drain_epoch"`
	StateVersion    int64   `json:"state_version"`
	Reason          *string `json:"reason,omitempty"`
	EnteredByUserID *string `json:"entered_by_user_id,omitempty"`
	EnteredAt       *string `json:"entered_at,omitempty"`
	ExitedByUserID  *string `json:"exited_by_user_id,omitempty"`
	ExitedAt        *string `json:"exited_at,omitempty"`
	UpdatedAt       *string `json:"updated_at,omitempty"`
}

// AffectedInstance mirrors Control's `CutoverAffectedInstance`.
type AffectedInstance struct {
	InstanceID   string   `json:"instance_id"`
	TeamID       string   `json:"team_id"`
	InstanceKind string   `json:"instance_kind"`
	Hostname     string   `json:"hostname"`
	Revoked      bool     `json:"revoked"`
	RevokedAt    *string  `json:"revoked_at,omitempty"`
	Reasons      []string `json:"reasons"`
}

// ControlResiduals mirrors Control's `CutoverResiduals`.
type ControlResiduals struct {
	WorktreeClaims       []json.RawMessage `json:"worktree_claims"`
	ActiveRuns           []json.RawMessage `json:"active_runs"`
	ActiveSwitchHandoffs []json.RawMessage `json:"active_switch_handoffs"`
	PausingTasks         []json.RawMessage `json:"pausing_tasks"`
	ActiveRelayTransfers []json.RawMessage `json:"active_relay_transfers"`
	UnsettledGddIntents  []json.RawMessage `json:"unsettled_gdd_intents"`
	UnsettledPrReviews   []json.RawMessage `json:"unsettled_pr_reviews"`
}

// ControlInventory mirrors Control's authoritative `CutoverAffectedFleetInventory`.
type ControlInventory struct {
	Drain          DrainStatus        `json:"drain"`
	DrainID        string             `json:"drain_id"`
	DrainEpoch     int64              `json:"drain_epoch"`
	Revision       string             `json:"revision"`
	ControlDrained bool               `json:"control_drained"`
	InstanceCount  int64              `json:"instance_count"`
	Instances      []AffectedInstance `json:"instances"`
	Residuals      ControlResiduals   `json:"residuals"`
}

// GateVerdict is the machine-readable output of `symmetryd cutover gate`.
type GateVerdict struct {
	SchemaVersion      string            `json:"schema_version"`
	EvaluatedAt        string            `json:"evaluated_at"`
	Passed             bool              `json:"passed"`
	DrainID            string            `json:"drain_id"`
	DrainEpoch         int64             `json:"drain_epoch"`
	InventoryRevision  string            `json:"inventory_revision"`
	ExpectedCount      int               `json:"expected_count"`
	AttestedCount      int               `json:"attested_count"`
	MissingInstances   []string          `json:"missing_instances"`
	UnknownInstances   []string          `json:"unknown_instances"`
	DaemonFingerprints map[string]string `json:"daemon_fingerprints"`
	AttestationDigests map[string]string `json:"attestation_digests"`
	Blockers           []Blocker         `json:"blockers"`
	VerdictDigest      string            `json:"verdict_digest"`
}

// GateOptions configures one fail-closed fleet cutover evaluation.
type GateOptions struct {
	Inventory          *ControlInventory
	Attestations       []Attestation
	ExpectedControlURL string
	PriorVerdict       *GateVerdict
	// LiveReverify re-runs read-only Attest against every attestation's recorded
	// StatePath (used on local/shared-host rehearsals or when verifying live hosts)
	// and fails closed if resident serve restarted or DB state/WAL changed since
	// the attestation was produced.
	LiveReverify bool
	Now          func() time.Time
}

// EvaluateGate verifies Control's active drain and authoritative fleet inventory
// against every supplied daemon attestation and optional prior readiness verdict.
func EvaluateGate(ctx context.Context, opts GateOptions) *GateVerdict {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	verdict := &GateVerdict{
		SchemaVersion:      GateVerdictSchemaVersion,
		EvaluatedAt:        nowFn().UTC().Format(time.RFC3339Nano),
		MissingInstances:   []string{},
		UnknownInstances:   []string{},
		DaemonFingerprints: map[string]string{},
		AttestationDigests: map[string]string{},
		Blockers:           []Blocker{},
	}

	inv := opts.Inventory
	if inv == nil {
		verdict.addBlocker("inventory_missing", "Control inventory is required", "")
		verdict.finalize()
		return verdict
	}
	verdict.DrainID = strings.TrimSpace(inv.DrainID)
	verdict.DrainEpoch = inv.DrainEpoch
	verdict.InventoryRevision = strings.TrimSpace(inv.Revision)
	verdict.ExpectedCount = len(inv.Instances)

	// 1. Verify active Control drain epoch and revision integrity.
	if inv.Drain.State != "draining" {
		verdict.addBlocker("control_drain_inactive", fmt.Sprintf("Control drain state is %q, expected \"draining\"", inv.Drain.State), "")
	}
	if !uuidPattern.MatchString(verdict.DrainID) {
		verdict.addBlocker("invalid_drain_id", fmt.Sprintf("Control inventory drain_id %q is invalid", verdict.DrainID), "")
	}
	if inv.Drain.DrainID == nil || strings.TrimSpace(*inv.Drain.DrainID) != verdict.DrainID {
		verdict.addBlocker("drain_id_mismatch", "Control inventory drain.drain_id does not match top-level drain_id", "")
	}
	if inv.DrainEpoch < 1 || inv.Drain.DrainEpoch != inv.DrainEpoch {
		verdict.addBlocker("invalid_drain_epoch", fmt.Sprintf("Control inventory drain_epoch=%d inconsistent with drain.drain_epoch=%d", inv.DrainEpoch, inv.Drain.DrainEpoch), "")
	}
	if inv.Drain.StateVersion < 1 {
		verdict.addBlocker("invalid_drain_state_version", fmt.Sprintf("Control inventory drain.state_version=%d must be >= 1", inv.Drain.StateVersion), "")
	}
	if len(verdict.InventoryRevision) != 64 || !isLowerHexString(verdict.InventoryRevision) {
		verdict.addBlocker("invalid_inventory_revision", "Control inventory revision must be a 64-hex SHA-256 digest", "")
	}
	if int64(len(inv.Instances)) != inv.InstanceCount {
		verdict.addBlocker("inventory_count_mismatch", fmt.Sprintf("Control inventory instance_count=%d does not match instances length=%d", inv.InstanceCount, len(inv.Instances)), "")
	}

	// 2. Verify zero Control-side residuals (independent of control_drained boolean).
	residualCounts := []struct {
		name  string
		count int
	}{
		{"worktree_claims", len(inv.Residuals.WorktreeClaims)},
		{"active_runs", len(inv.Residuals.ActiveRuns)},
		{"active_switch_handoffs", len(inv.Residuals.ActiveSwitchHandoffs)},
		{"pausing_tasks", len(inv.Residuals.PausingTasks)},
		{"active_relay_transfers", len(inv.Residuals.ActiveRelayTransfers)},
		{"unsettled_gdd_intents", len(inv.Residuals.UnsettledGddIntents)},
		{"unsettled_pr_reviews", len(inv.Residuals.UnsettledPrReviews)},
	}
	anyResidual := false
	for _, entry := range residualCounts {
		if entry.count > 0 {
			anyResidual = true
			verdict.addBlocker(
				"control_residual_"+entry.name,
				fmt.Sprintf("Control reports %d active %s residual(s)", entry.count, entry.name),
				"",
			)
		}
	}
	if !inv.ControlDrained && !anyResidual {
		verdict.addBlocker("control_not_drained", "Control inventory reported control_drained=false", "")
	}

	// 3. Index authoritative inventory instances.
	expectedByID := make(map[string]AffectedInstance, len(inv.Instances))
	for _, inst := range inv.Instances {
		id := strings.TrimSpace(inst.InstanceID)
		if id == "" {
			verdict.addBlocker("inventory_invalid_instance", "Control inventory contains an instance with empty instance_id", "")
			continue
		}
		if _, dup := expectedByID[id]; dup {
			verdict.addBlocker("inventory_duplicate_instance", fmt.Sprintf("Control inventory lists duplicate instance %s", id), id)
			continue
		}
		expectedByID[id] = inst
	}

	// 4. Validate every supplied attestation fail-closed.
	expectedControl := normalizeControlURL(opts.ExpectedControlURL)
	attestedByID := make(map[string]Attestation, len(opts.Attestations))
	for idx, att := range opts.Attestations {
		instID := strings.TrimSpace(att.InstanceID)
		label := instID
		if label == "" {
			label = fmt.Sprintf("attestation[%d]", idx)
		}

		if att.SchemaVersion != AttestationSchemaVersion {
			verdict.addBlocker("attestation_schema_invalid", fmt.Sprintf("%s has unsupported schema_version %q", label, att.SchemaVersion), instID)
			continue
		}
		if !VerifyAttestationDigest(att) {
			verdict.addBlocker("attestation_tampered", fmt.Sprintf("%s failed attestation_digest or db_metadata.fingerprint verification", label), instID)
			continue
		}
		if instID == "" {
			verdict.addBlocker("unknown_instance", fmt.Sprintf("%s has empty instance_id", label), "")
			continue
		}
		if _, known := expectedByID[instID]; !known {
			verdict.UnknownInstances = append(verdict.UnknownInstances, instID)
			verdict.addBlocker("unknown_instance", fmt.Sprintf("attestation for %s is not present in Control authoritative inventory", instID), instID)
			continue
		}
		if _, dup := attestedByID[instID]; dup {
			verdict.addBlocker("duplicate_attestation", fmt.Sprintf("multiple attestations supplied for instance %s", instID), instID)
			continue
		}
		attestedByID[instID] = att

		if strings.TrimSpace(att.DrainID) != verdict.DrainID {
			verdict.addBlocker(
				"stale_attestation_drain_id",
				fmt.Sprintf("instance %s attestation drain_id=%q does not match active Control drain_id=%q", instID, att.DrainID, verdict.DrainID),
				instID,
			)
		}
		if expectedControl != "" && normalizeControlURL(att.ControlURL) != expectedControl {
			verdict.addBlocker(
				"control_url_mismatch",
				fmt.Sprintf("instance %s enrolled control_url=%q does not match expected %q", instID, att.ControlURL, opts.ExpectedControlURL),
				instID,
			)
		}
		computedScope := state.EnrollmentScope(att.ControlURL, instID)
		if !att.ScopeVerified || att.StoredScope == "" || att.StoredScope != computedScope || att.ExpectedScope != computedScope {
			verdict.addBlocker(
				"wrong_enrollment_scope",
				fmt.Sprintf("instance %s failed enrollment scope verification (stored=%q expected=%q)", instID, att.StoredScope, computedScope),
				instID,
			)
		}
		if !att.ResidentStopped {
			verdict.addBlocker("resident_serve_running", fmt.Sprintf("instance %s resident serve was not stopped at attestation", instID), instID)
		}
		if att.Counts.UnacknowledgedReleases > 0 {
			verdict.addBlocker("pending_worktree_releases", fmt.Sprintf("instance %s has %d unacknowledged worktree_releases", instID, att.Counts.UnacknowledgedReleases), instID)
		}
		if att.Counts.EvidencePendingReleases > 0 {
			verdict.addBlocker("evidence_pending_worktree_releases", fmt.Sprintf("instance %s has %d evidence-pending worktree_releases", instID, att.Counts.EvidencePendingReleases), instID)
		}
		if att.Counts.LocalWorktreeLocks > 0 {
			verdict.addBlocker("local_worktree_locks_present", fmt.Sprintf("instance %s has %d local_worktree_locks", instID, att.Counts.LocalWorktreeLocks), instID)
		}
		if att.Counts.UnacknowledgedOutbox > 0 {
			verdict.addBlocker("pending_outbox_effects", fmt.Sprintf("instance %s has %d unacknowledged outbox entries", instID, att.Counts.UnacknowledgedOutbox), instID)
		}
		if !att.Passed || len(att.Blockers) > 0 {
			for _, b := range att.Blockers {
				verdict.addBlocker("daemon_"+b.Code, fmt.Sprintf("instance %s: %s", instID, b.Detail), instID)
			}
			if len(att.Blockers) == 0 {
				verdict.addBlocker("daemon_attestation_failed", fmt.Sprintf("instance %s attestation passed=false", instID), instID)
			}
		}

		// Optional live re-verification against the recorded local state.db catches
		// any daemon restart or SQLite/WAL write after the attestation was written.
		observedFingerprint := att.DBMetadata.Fingerprint
		observedAttDigest := att.AttestationDigest
		if opts.LiveReverify {
			expectedLiveControl := opts.ExpectedControlURL
			if strings.TrimSpace(expectedLiveControl) == "" {
				expectedLiveControl = att.ControlURL
			}
			live, err := Attest(ctx, AttestOptions{
				StatePath:          att.StatePath,
				DrainID:            verdict.DrainID,
				ExpectedControlURL: expectedLiveControl,
				Now:                nowFn,
			})
			if err != nil {
				verdict.addBlocker("live_reverify_error", fmt.Sprintf("instance %s live re-attestation failed: %v", instID, err), instID)
			} else {
				observedFingerprint = live.DBMetadata.Fingerprint
				observedAttDigest = live.AttestationDigest
				if !live.Passed {
					if len(live.Blockers) == 0 {
						verdict.addBlocker("post_attestation_failed", fmt.Sprintf("instance %s live re-attestation returned passed=false", instID), instID)
					} else {
						for _, b := range live.Blockers {
							verdict.addBlocker("post_attestation_"+b.Code, fmt.Sprintf("instance %s changed after attestation: %s", instID, b.Detail), instID)
						}
					}
				}
				if strings.TrimSpace(live.InstanceID) != instID {
					verdict.addBlocker(
						"post_attestation_instance_changed",
						fmt.Sprintf("instance %s live re-attestation observed different instance_id %q", instID, live.InstanceID),
						instID,
					)
				}
				if normalizeControlURL(live.ControlURL) != normalizeControlURL(att.ControlURL) {
					verdict.addBlocker(
						"post_attestation_control_url_changed",
						fmt.Sprintf("instance %s live re-attestation observed control_url %q (was %q)", instID, live.ControlURL, att.ControlURL),
						instID,
					)
				}
				if live.DBMetadata.Fingerprint != att.DBMetadata.Fingerprint {
					verdict.addBlocker(
						"post_attestation_state_changed",
						fmt.Sprintf("instance %s DB metadata fingerprint changed after attestation (%s -> %s)", instID, att.DBMetadata.Fingerprint, live.DBMetadata.Fingerprint),
						instID,
					)
				}
			}
		}

		verdict.DaemonFingerprints[instID] = observedFingerprint
		verdict.AttestationDigests[instID] = observedAttDigest
	}

	// 5. Require 100% coverage of every instance in Control's authoritative inventory.
	for id := range expectedByID {
		if _, ok := attestedByID[id]; !ok {
			verdict.MissingInstances = append(verdict.MissingInstances, id)
			verdict.addBlocker("missing_instance_attestation", fmt.Sprintf("no attestation supplied for inventory instance %s", id), id)
		}
	}
	verdict.AttestedCount = len(attestedByID)

	// 6. Optional prior readiness verdict invalidation check: if Control revision,
	// drain epoch, drain_id, inventory set, or ANY daemon DB fingerprint changed
	// between readiness and cutover, invalidate the prior verdict fail-closed.
	// When --prior-verdict is supplied WITHOUT --live-reverify (multi-host cutover),
	// EVERY instance must supply a FRESH attestation from this final pass (strictly
	// newer attested_at and distinct attestation_digest) so replaying stale JSON
	// files from the prior pass can never pass as fresh proof for an offline host!
	if opts.PriorVerdict != nil {
		validatePriorVerdict(verdict, opts.PriorVerdict, attestedByID, opts.LiveReverify)
	}

	verdict.finalize()
	return verdict
}

func validatePriorVerdict(current, prior *GateVerdict, attestedByID map[string]Attestation, liveReverified bool) {
	if !VerifyGateVerdictDigest(*prior) {
		current.addBlocker("prior_verdict_tampered", "prior readiness verdict failed digest verification", "")
		return
	}
	if !prior.Passed {
		current.addBlocker("prior_verdict_not_passed", "prior readiness verdict did not pass", "")
	}
	if prior.DrainID != current.DrainID || prior.DrainEpoch != current.DrainEpoch {
		current.addBlocker(
			"prior_verdict_drain_changed",
			fmt.Sprintf("Control drain changed since prior readiness verdict (drain_id %s/epoch %d -> %s/epoch %d)", prior.DrainID, prior.DrainEpoch, current.DrainID, current.DrainEpoch),
			"",
		)
	}
	if prior.InventoryRevision != current.InventoryRevision {
		current.addBlocker(
			"prior_verdict_control_revision_changed",
			fmt.Sprintf("Control inventory revision changed since prior readiness verdict (%s -> %s)", prior.InventoryRevision, current.InventoryRevision),
			"",
		)
	}
	if len(prior.DaemonFingerprints) != len(current.DaemonFingerprints) {
		current.addBlocker(
			"prior_verdict_fleet_changed",
			fmt.Sprintf("attested fleet size changed since prior readiness verdict (%d -> %d)", len(prior.DaemonFingerprints), len(current.DaemonFingerprints)),
			"",
		)
	}
	for id, oldFP := range prior.DaemonFingerprints {
		newFP, ok := current.DaemonFingerprints[id]
		if !ok {
			current.addBlocker("prior_verdict_instance_missing", fmt.Sprintf("previously attested instance %s missing at cutover", id), id)
			continue
		}
		if newFP != oldFP {
			current.addBlocker(
				"prior_verdict_daemon_state_changed",
				fmt.Sprintf("instance %s DB state fingerprint changed since prior readiness verdict (%s -> %s)", id, oldFP, newFP),
				id,
			)
		}
		if !liveReverified {
			oldDigest := prior.AttestationDigests[id]
			curDigest := current.AttestationDigests[id]
			if oldDigest == "" || curDigest == oldDigest {
				current.addBlocker(
					"prior_verdict_stale_attestation_reused",
					fmt.Sprintf("instance %s reused the prior attestation file without fresh re-attestation or --live-reverify", id),
					id,
				)
			} else if att, hasAtt := attestedByID[id]; hasAtt {
				priorEvalAt, priorErr := time.Parse(time.RFC3339Nano, prior.EvaluatedAt)
				curAttAt, attErr := time.Parse(time.RFC3339Nano, att.AttestedAt)
				if priorErr != nil || attErr != nil || !curAttAt.After(priorEvalAt) {
					current.addBlocker(
						"prior_verdict_attestation_not_fresh",
						fmt.Sprintf("instance %s attestation timestamp (%s) is not strictly newer than prior readiness verdict (%s)", id, att.AttestedAt, prior.EvaluatedAt),
						id,
					)
				}
			}
		}
	}
}

func (v *GateVerdict) addBlocker(code, detail, instanceID string) {
	v.Blockers = append(v.Blockers, Blocker{
		Code:       code,
		Detail:     detail,
		InstanceID: instanceID,
	})
}

func (v *GateVerdict) finalize() {
	sort.Strings(v.MissingInstances)
	sort.Strings(v.UnknownInstances)
	sort.SliceStable(v.Blockers, func(i, j int) bool {
		if v.Blockers[i].Code != v.Blockers[j].Code {
			return v.Blockers[i].Code < v.Blockers[j].Code
		}
		if v.Blockers[i].InstanceID != v.Blockers[j].InstanceID {
			return v.Blockers[i].InstanceID < v.Blockers[j].InstanceID
		}
		return v.Blockers[i].Detail < v.Blockers[j].Detail
	})
	v.Passed = len(v.Blockers) == 0 &&
		len(v.MissingInstances) == 0 &&
		len(v.UnknownInstances) == 0 &&
		v.AttestedCount == v.ExpectedCount
	v.VerdictDigest = computeGateVerdictDigest(*v)
}

func computeGateVerdictDigest(v GateVerdict) string {
	copyV := v
	copyV.VerdictDigest = ""
	raw, _ := json.Marshal(copyV)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// VerifyGateVerdictDigest checks that a gate verdict JSON payload has not been altered.
func VerifyGateVerdictDigest(v GateVerdict) bool {
	if v.VerdictDigest == "" || v.SchemaVersion != GateVerdictSchemaVersion {
		return false
	}
	return computeGateVerdictDigest(v) == v.VerdictDigest
}

func isLowerHexString(s string) bool {
	for i := range len(s) {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return len(s) > 0
}

// maxCutoverFileBytes caps offline CLI cutover JSON files (inventory, attestations,
// prior verdicts) at 32 MiB so large unpaginated multi-team fleet inventories
// never hit the 1 MiB HTTP wire cap while still bounding memory usage.
const maxCutoverFileBytes = 32 << 20

// DiscoverAttestationFiles resolves every explicit attestation path and every
// `.json` file inside `dir` in deterministic sorted order.
func DiscoverAttestationFiles(paths []string, dir string) ([]string, error) {
	files := append([]string(nil), paths...)
	if strings.TrimSpace(dir) != "" {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, fmt.Errorf("read attestations dir %s: %w", dir, err)
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(strings.ToLower(entry.Name()), ".json") {
				continue
			}
			files = append(files, filepath.Join(dir, entry.Name()))
		}
	}
	sort.Strings(files)
	return files, nil
}

func readBoundedFileWithInfo(path string, maxBytes int64) ([]byte, os.FileInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, nil, err
	}
	if int64(len(raw)) > maxBytes {
		return nil, nil, fmt.Errorf("file %s exceeds maximum allowed size of %d bytes", path, maxBytes)
	}
	return raw, info, nil
}

// LoadInventoryFile scans raw JSON (rejecting duplicate keys/control chars),
// validates against the canonical `cutover-affected-fleet-inventory` Draft
// 2020-12 schema (failing closed on missing/null `instances` or `residuals` or
// unknown fields), and decodes into ControlInventory.
func LoadInventoryFile(path string) (*ControlInventory, error) {
	inv, _, err := LoadInventoryFileWithInfo(path)
	return inv, err
}

// LoadInventoryFileWithInfo loads an inventory file and returns the exact
// handle-derived os.FileInfo of the file handle actually read.
func LoadInventoryFileWithInfo(path string) (*ControlInventory, os.FileInfo, error) {
	raw, info, err := readBoundedFileWithInfo(path, maxCutoverFileBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("read inventory file %s: %w", path, err)
	}
	inv, err := ParseInventoryJSON(raw, path)
	if err != nil {
		return nil, nil, err
	}
	return inv, info, nil
}

// ParseInventoryJSON validates raw inventory JSON bytes against the canonical
// `cutover-affected-fleet-inventory` schema and decodes into ControlInventory.
func ParseInventoryJSON(raw []byte, label string) (*ControlInventory, error) {
	wireVal, err := contracts.DecodeJSONValueWithLimit(raw, maxCutoverFileBytes)
	if err != nil {
		return nil, fmt.Errorf("scan inventory %s: %w", label, err)
	}
	validator, err := contracts.Shared()
	if err != nil {
		return nil, fmt.Errorf("compile contract validator: %w", err)
	}
	if err := validator.Validate("cutover-affected-fleet-inventory", wireVal); err != nil {
		return nil, fmt.Errorf("validate inventory %s against cutover-affected-fleet-inventory schema: %w", label, err)
	}
	var inv ControlInventory
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&inv); err != nil {
		return nil, fmt.Errorf("decode inventory %s: %w", label, err)
	}
	return &inv, nil
}

// LoadAttestations loads JSON attestation files from explicit paths and/or a directory.
func LoadAttestations(paths []string, dir string) ([]Attestation, error) {
	atts, _, err := LoadAttestationsWithInfo(paths, dir)
	return atts, err
}

// LoadAttestationsWithInfo loads attestation files and returns the exact
// handle-derived os.FileInfo for every file handle actually read.
func LoadAttestationsWithInfo(paths []string, dir string) ([]Attestation, []os.FileInfo, error) {
	files, err := DiscoverAttestationFiles(paths, dir)
	if err != nil {
		return nil, nil, err
	}
	result := make([]Attestation, 0, len(files))
	infos := make([]os.FileInfo, 0, len(files))
	for _, file := range files {
		raw, info, err := readBoundedFileWithInfo(file, maxCutoverFileBytes)
		if err != nil {
			return nil, nil, fmt.Errorf("read attestation %s: %w", file, err)
		}
		wireVal, err := contracts.DecodeJSONValueWithLimit(raw, maxCutoverFileBytes)
		if err != nil {
			return nil, nil, fmt.Errorf("scan attestation %s: %w", file, err)
		}
		if err := validateAttestationEnvelope(wireVal); err != nil {
			return nil, nil, fmt.Errorf("validate attestation %s: %w", file, err)
		}
		var att Attestation
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&att); err != nil {
			return nil, nil, fmt.Errorf("decode attestation %s: %w", file, err)
		}
		result = append(result, att)
		infos = append(infos, info)
	}
	return result, infos, nil
}

// LoadGateVerdictFile decodes a prior `GateVerdict` JSON file for pre-cutover re-verification.
func LoadGateVerdictFile(path string) (*GateVerdict, error) {
	v, _, err := LoadGateVerdictFileWithInfo(path)
	return v, err
}

// LoadGateVerdictFileWithInfo decodes a prior `GateVerdict` file and returns
// the exact handle-derived os.FileInfo of the file handle actually read.
func LoadGateVerdictFileWithInfo(path string) (*GateVerdict, os.FileInfo, error) {
	raw, info, err := readBoundedFileWithInfo(path, maxCutoverFileBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("read prior verdict %s: %w", path, err)
	}
	wireVal, err := contracts.DecodeJSONValueWithLimit(raw, maxCutoverFileBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("scan prior verdict %s: %w", path, err)
	}
	if err := validateGateVerdictEnvelope(wireVal); err != nil {
		return nil, nil, fmt.Errorf("validate prior verdict %s: %w", path, err)
	}
	var verdict GateVerdict
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&verdict); err != nil {
		return nil, nil, fmt.Errorf("decode prior verdict %s: %w", path, err)
	}
	return &verdict, info, nil
}

func requireObject(val any, label string) (map[string]any, error) {
	m, ok := val.(map[string]any)
	if !ok || m == nil {
		return nil, fmt.Errorf("%s must be a JSON object", label)
	}
	return m, nil
}

func requireStringField(obj map[string]any, key string) error {
	v, exists := obj[key]
	if !exists || v == nil {
		return fmt.Errorf("missing required string field %q", key)
	}
	if _, ok := v.(string); !ok {
		return fmt.Errorf("field %q must be a string", key)
	}
	return nil
}

func requireBoolField(obj map[string]any, key string) error {
	v, exists := obj[key]
	if !exists || v == nil {
		return fmt.Errorf("missing required boolean field %q", key)
	}
	if _, ok := v.(bool); !ok {
		return fmt.Errorf("field %q must be a boolean", key)
	}
	return nil
}

func requireArrayField(obj map[string]any, key string) error {
	v, exists := obj[key]
	if !exists || v == nil {
		return fmt.Errorf("missing required array field %q", key)
	}
	if _, ok := v.([]any); !ok {
		return fmt.Errorf("field %q must be an array", key)
	}
	return nil
}

func requireNonNegIntField(obj map[string]any, key string) error {
	v, exists := obj[key]
	if !exists || v == nil {
		return fmt.Errorf("missing required integer field %q", key)
	}
	n, ok := v.(int64)
	if !ok || n < 0 {
		return fmt.Errorf("field %q must be a non-negative integer", key)
	}
	return nil
}

func requireStringMapField(obj map[string]any, key string) error {
	v, exists := obj[key]
	if !exists || v == nil {
		return fmt.Errorf("missing required object field %q", key)
	}
	m, ok := v.(map[string]any)
	if !ok {
		return fmt.Errorf("field %q must be an object", key)
	}
	for k, elem := range m {
		if _, ok := elem.(string); !ok {
			return fmt.Errorf("field %q[%q] must be a string", key, k)
		}
	}
	return nil
}

func validateAttestationEnvelope(rawVal any) error {
	obj, err := requireObject(rawVal, "attestation")
	if err != nil {
		return err
	}
	for _, k := range []string{"schema_version", "drain_id", "attested_at", "state_path", "instance_id", "control_url", "stored_scope", "expected_scope", "attestation_digest"} {
		if err := requireStringField(obj, k); err != nil {
			return err
		}
	}
	for _, k := range []string{"passed", "scope_verified", "resident_stopped"} {
		if err := requireBoolField(obj, k); err != nil {
			return err
		}
	}
	for _, k := range []string{"local_worktree_locks", "pending_releases", "pending_outbox", "blockers"} {
		if err := requireArrayField(obj, k); err != nil {
			return err
		}
	}
	if err := validateBlockersArray(obj["blockers"].([]any)); err != nil {
		return err
	}
	for i, item := range obj["local_worktree_locks"].([]any) {
		m, err := requireObject(item, fmt.Sprintf("local_worktree_locks[%d]", i))
		if err != nil {
			return err
		}
		for _, k := range []string{"worktree_id", "owner_run_id", "owner_session_id", "launch_id", "launch_state", "state"} {
			if err := requireStringField(m, k); err != nil {
				return fmt.Errorf("local_worktree_locks[%d]: %w", i, err)
			}
		}
	}
	for i, item := range obj["pending_releases"].([]any) {
		m, err := requireObject(item, fmt.Sprintf("pending_releases[%d]", i))
		if err != nil {
			return err
		}
		for _, k := range []string{"worktree_id", "owner_run_id", "launch_id", "receipt_id"} {
			if err := requireStringField(m, k); err != nil {
				return fmt.Errorf("pending_releases[%d]: %w", i, err)
			}
		}
		if err := requireNonNegIntField(m, "ready_for_release"); err != nil {
			return fmt.Errorf("pending_releases[%d]: %w", i, err)
		}
		if err := requireBoolField(m, "acknowledged"); err != nil {
			return fmt.Errorf("pending_releases[%d]: %w", i, err)
		}
	}
	for i, item := range obj["pending_outbox"].([]any) {
		m, err := requireObject(item, fmt.Sprintf("pending_outbox[%d]", i))
		if err != nil {
			return err
		}
		for _, k := range []string{"id", "kind", "created_at"} {
			if err := requireStringField(m, k); err != nil {
				return fmt.Errorf("pending_outbox[%d]: %w", i, err)
			}
		}
		if err := requireNonNegIntField(m, "attempts"); err != nil {
			return fmt.Errorf("pending_outbox[%d]: %w", i, err)
		}
	}
	countsObj, err := requireObject(obj["counts"], "counts")
	if err != nil {
		return err
	}
	for _, k := range []string{"unacknowledged_releases", "evidence_pending_releases", "local_worktree_locks", "unacknowledged_outbox"} {
		if err := requireNonNegIntField(countsObj, k); err != nil {
			return err
		}
	}
	metaObj, err := requireObject(obj["db_metadata"], "db_metadata")
	if err != nil {
		return err
	}
	for _, k := range []string{"state_path", "resident_lock_path", "resident_lock_mtime_nano", "fingerprint"} {
		if err := requireStringField(metaObj, k); err != nil {
			return err
		}
	}
	for _, k := range []string{"wal_present", "resident_lock_present"} {
		if err := requireBoolField(metaObj, k); err != nil {
			return err
		}
	}
	for _, k := range []string{"state_size_bytes", "wal_size_bytes", "schema_version", "change_counter"} {
		if err := requireNonNegIntField(metaObj, k); err != nil {
			return err
		}
	}
	return nil
}

func validateGateVerdictEnvelope(rawVal any) error {
	obj, err := requireObject(rawVal, "prior verdict")
	if err != nil {
		return err
	}
	for _, k := range []string{"schema_version", "evaluated_at", "drain_id", "inventory_revision", "verdict_digest"} {
		if err := requireStringField(obj, k); err != nil {
			return err
		}
	}
	if err := requireBoolField(obj, "passed"); err != nil {
		return err
	}
	for _, k := range []string{"drain_epoch", "expected_count", "attested_count"} {
		if err := requireNonNegIntField(obj, k); err != nil {
			return err
		}
	}
	for _, k := range []string{"missing_instances", "unknown_instances", "blockers"} {
		if err := requireArrayField(obj, k); err != nil {
			return err
		}
	}
	for _, listKey := range []string{"missing_instances", "unknown_instances"} {
		for i, item := range obj[listKey].([]any) {
			if _, ok := item.(string); !ok {
				return fmt.Errorf("%s[%d] must be a string", listKey, i)
			}
		}
	}
	if err := validateBlockersArray(obj["blockers"].([]any)); err != nil {
		return err
	}
	for _, k := range []string{"daemon_fingerprints", "attestation_digests"} {
		if err := requireStringMapField(obj, k); err != nil {
			return err
		}
	}
	return nil
}

func validateBlockersArray(items []any) error {
	for i, item := range items {
		m, err := requireObject(item, fmt.Sprintf("blockers[%d]", i))
		if err != nil {
			return err
		}
		for _, k := range []string{"code", "detail"} {
			if err := requireStringField(m, k); err != nil {
				return fmt.Errorf("blockers[%d]: %w", i, err)
			}
		}
		if v, exists := m["instance_id"]; exists && v != nil {
			if _, ok := v.(string); !ok {
				return fmt.Errorf("blockers[%d]: field \"instance_id\" must be a string", i)
			}
		}
	}
	return nil
}
