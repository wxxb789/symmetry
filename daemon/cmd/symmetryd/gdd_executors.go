package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/wxxb789/symmetry/daemon/internal/contracts"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/gdd"
	"github.com/wxxb789/symmetry/daemon/internal/harnesssync"
	"github.com/wxxb789/symmetry/daemon/internal/proc"
)

// parseConfiguredCommand parses either a JSON string array (`["cmd","arg1"]`) or
// whitespace-separated argv for production GDD review/gate CLI runners (P1-01).
func parseConfiguredCommand(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var argv []string
		if err := json.Unmarshal([]byte(trimmed), &argv); err == nil && len(argv) > 0 && strings.TrimSpace(argv[0]) != "" {
			return argv
		}
	}
	return strings.Fields(trimmed)
}

// verifyFrozenStageBinding verifies that the daemon's local check policy and active
// bundle revision match the frozen `check_policy_sha256` and `bundle_revision_id` on the
// Control stage request BEFORE executing any review or gate command (P1-01).
func verifyFrozenStageBinding(binding gddStageBinding, expectedPolicySHA256, expectedBundleID string) error {
	wantPolicy := strings.ToLower(strings.TrimSpace(binding.CheckPolicySHA256))
	wantBundle := strings.TrimSpace(binding.BundleRevisionID)
	if wantPolicy == "" || wantBundle == "" {
		return errors.New("gdd: frozen check_policy_sha256 and bundle_revision_id are required before review/gate execution")
	}
	gotPolicy := strings.ToLower(strings.TrimSpace(expectedPolicySHA256))
	gotBundle := strings.TrimSpace(expectedBundleID)
	if gotPolicy == "" {
		return errors.New("gdd: local check_policy_sha256 is not bound; refusing to execute unbound review/gate command")
	}
	if gotPolicy != wantPolicy {
		return fmt.Errorf("gdd: local check_policy_sha256 %q does not match frozen request policy %q", gotPolicy, wantPolicy)
	}
	if gotBundle == "" {
		return errors.New("gdd: local bundle_revision_id is not bound; refusing to execute unbound review/gate command")
	}
	if gotBundle != wantBundle {
		return fmt.Errorf("gdd: local bundle_revision_id %q does not match frozen request bundle %q", gotBundle, wantBundle)
	}
	return nil
}

// loadLocalCheckPolicy reads the local policy file once from SYMMETRY_GDD_CHECK_POLICY_PATH
// and returns its SHA-256 hex digest, original path, and immutable verified bytes (P1-01).
func loadLocalCheckPolicy() (string, string, []byte) {
	if policyPath := strings.TrimSpace(os.Getenv("SYMMETRY_GDD_CHECK_POLICY_PATH")); policyPath != "" {
		if raw, err := os.ReadFile(policyPath); err == nil {
			sum := sha256.Sum256(raw)
			return hex.EncodeToString(sum[:]), policyPath, raw
		}
	}
	return "", "", nil
}

// captureWriterOutputOID captures the actual post-stop commit OID produced by a writer
// stage (`implement` or `simplify`), NEVER reusing a stale pre-stage seed OID (P1-01).
// If the writer left uncommitted changes and consented paths are configured, checkpoints
// strictly those consented paths; if clean, reads the actual post-stop `git rev-parse HEAD`.
func captureWriterOutputOID(ctx context.Context, deps automationDeps, sr control.PendingGddStageRequest, workDir string) (string, error) {
	if strings.TrimSpace(workDir) == "" {
		return "", fmt.Errorf("stage %s requires a worktree path to capture post-stop commit", sr.Stage)
	}
	consented := deps.consentedPaths
	if len(consented) == 0 {
		if raw, ok := sr.SeedPayload["consented_paths"].([]any); ok {
			for _, item := range raw {
				if s, ok := item.(string); ok && s != "" {
					consented = append(consented, s)
				}
			}
		}
	}
	statusOut, err := deps.runner.Run(ctx, workDir, "git", "status", "--porcelain=v1")
	if err != nil {
		return "", fmt.Errorf("stage %s check working tree after stop: %w", sr.Stage, err)
	}
	dirty := len(bytes.TrimSpace(statusOut)) > 0
	if dirty {
		if len(consented) == 0 {
			return "", fmt.Errorf("stage %s left uncommitted changes without consented checkpoint paths", sr.Stage)
		}
		branch := fmt.Sprintf("symmetry/gdd/%s-gen%d-%s", sr.TaskID[:8], sr.ModeGeneration, sr.Stage)
		return gdd.Checkpoint(ctx, deps.runner, workDir, branch, "symmetry: GDD "+sr.Stage+" checkpoint", consented)
	}
	head, err := deps.runner.Run(ctx, workDir, "git", "rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("stage %s read post-stop HEAD: %w", sr.Stage, err)
	}
	return strings.TrimSpace(string(head)), nil
}

// resolveStageExecBinding verifies BOTH:
//  1. Check policy: reads policy bytes once (from deps.checkPolicyPath or deps.checkPolicyBytes),
//     verifies sha256(bytes) == binding.CheckPolicySHA256, and caches the exact verified bytes
//     so they can be frozen into a private read-only file inside checkout.ScratchDir (NEVER
//     passing the mutable workspace policy path to review/gate commands!).
//  2. Bundle revision: resolves the EXACT `binding.BundleRevisionID` via `revisionByID` +
//     `engine.Stage(revision)` when runtime is available (NOT the highest cached row!),
//     verifying its sealed manifest/artifact digests and binding its staged projection path
//     (failing closed if that exact revision is absent or fails verification!) (P1-01).
func resolveStageExecBinding(ctx context.Context, rt *daemonRuntime, binding gddStageBinding, deps automationDeps) (gddStageBinding, []byte, error) {
	wantPolicy := strings.ToLower(strings.TrimSpace(binding.CheckPolicySHA256))
	wantBundle := strings.TrimSpace(binding.BundleRevisionID)
	if wantPolicy == "" || wantBundle == "" {
		return gddStageBinding{}, nil, errors.New("gdd: frozen check_policy_sha256 and bundle_revision_id are required before review/gate execution")
	}

	var policyBytes []byte
	resolvedPolicy := strings.ToLower(strings.TrimSpace(deps.checkPolicySHA256))
	if pPath := strings.TrimSpace(deps.checkPolicyPath); pPath != "" {
		raw, err := os.ReadFile(pPath)
		if err != nil {
			return gddStageBinding{}, nil, fmt.Errorf("gdd: read frozen check policy file %q: %w", pPath, err)
		}
		sum := sha256.Sum256(raw)
		resolvedPolicy = hex.EncodeToString(sum[:])
		policyBytes = raw
	} else if len(deps.checkPolicyBytes) > 0 {
		sum := sha256.Sum256(deps.checkPolicyBytes)
		resolvedPolicy = hex.EncodeToString(sum[:])
		policyBytes = append([]byte(nil), deps.checkPolicyBytes...)
	}

	resolvedBundle := strings.TrimSpace(deps.activeBundleRevID)
	resolvedBundleSHA := strings.TrimSpace(deps.activeBundleSHA)
	resolvedBundlePath := strings.TrimSpace(deps.activeBundlePath)
	var (
		resolvedBundleCacheRoot string
		resolvedBundleRev       *harnesssync.BundleRevision
	)

	// P1-01: Resolve the EXACT requested `bundle_revision_id` from SQLite cache or Control
	// and stage/verify its exact immutable content-addressed projection! Fail closed if
	// that exact bundle_revision_id is missing or fails verification!
	if resolvedBundlePath == "" && rt != nil && rt.store != nil && rt.enrollment != nil {
		cached, cErr := rt.store.HarnessBundleByID(ctx, wantBundle)
		if cErr != nil {
			return gddStageBinding{}, nil, fmt.Errorf("gdd: lookup exact bundle revision %s: %w", wantBundle, cErr)
		}
		if cached != nil || (resolvedBundle == "" && rt.client != nil) {
			rev, rErr := revisionByID(ctx, rt, wantBundle, "")
			if rErr != nil {
				return gddStageBinding{}, nil, fmt.Errorf("gdd: resolve exact bundle revision %s: %w", wantBundle, rErr)
			}
			eng, eErr := harnessEngine(ctx, rt.store, rt.enrollment, utcNow)
			if eErr != nil {
				return gddStageBinding{}, nil, fmt.Errorf("gdd: initialize harness engine for bundle %s: %w", wantBundle, eErr)
			}
			staged, sErr := eng.Stage(rev)
			if sErr != nil {
				return gddStageBinding{}, nil, fmt.Errorf("gdd: stage verified bundle %s: %w", wantBundle, sErr)
			}
			resolvedBundle = rev.ID
			resolvedBundleSHA = staged.ManifestSHA256
			resolvedBundlePath = staged.Root
			resolvedBundleCacheRoot = eng.BundleRoot
			revCopy := rev
			resolvedBundleRev = &revCopy
		}
	}
	// When a real runtime is active and no explicit test activeBundlePath override was supplied,
	// require a verified staged bundle projection path (fail closed if the exact revision was not staged!).
	if resolvedBundlePath == "" && rt != nil && rt.store != nil && deps.activeBundleRevID == "" {
		return gddStageBinding{}, nil, fmt.Errorf("gdd: exact bundle revision %s is not verified/staged", wantBundle)
	}

	if err := verifyFrozenStageBinding(binding, resolvedPolicy, resolvedBundle); err != nil {
		return gddStageBinding{}, nil, err
	}
	out := binding
	out.CheckPolicySHA256 = resolvedPolicy
	out.BundleRevisionID = resolvedBundle
	out.BundleManifestSHA256 = resolvedBundleSHA
	out.BundleProjectionPath = resolvedBundlePath
	out.BundleCacheRoot = resolvedBundleCacheRoot
	out.BundleRevision = resolvedBundleRev
	if resolvedBundlePath != "" {
		bundleDigest, dErr := hashDirectoryContents(resolvedBundlePath)
		if dErr != nil {
			return gddStageBinding{}, nil, fmt.Errorf("gdd: hash staged bundle projection %s: %w", resolvedBundlePath, dErr)
		}
		out.BundleProjectionSHA256 = bundleDigest
	}
	return out, policyBytes, nil
}

// verifyPostExecutionInputs re-verifies that the frozen policy file and staged bundle
// directory presented to a review/gate command were not mutated (contents OR permissions!)
// or removed during execution, reusing `harnesssync.VerifyStagedBundle` when available.
func verifyPostExecutionInputs(stage string, binding gddStageBinding) error {
	if binding.CheckPolicyPath != "" {
		raw, err := os.ReadFile(binding.CheckPolicyPath)
		if err != nil {
			return fmt.Errorf("gdd: re-read frozen policy after %s: %w", stage, err)
		}
		if sha256Hex(raw) != strings.ToLower(strings.TrimSpace(binding.CheckPolicySHA256)) {
			return fmt.Errorf("gdd: frozen policy digest mutated during %s", stage)
		}
	}
	if binding.BundleCacheRoot != "" && binding.BundleRevision != nil {
		if err := harnesssync.VerifyStagedBundle(binding.BundleCacheRoot, *binding.BundleRevision); err != nil {
			return fmt.Errorf("gdd: re-verify staged bundle manifest after %s: %w", stage, err)
		}
	}
	if binding.BundleProjectionPath != "" && binding.BundleProjectionSHA256 != "" {
		currentDigest, err := hashDirectoryContents(binding.BundleProjectionPath)
		if err != nil {
			return fmt.Errorf("gdd: re-verify staged bundle projection after %s: %w", stage, err)
		}
		if currentDigest != binding.BundleProjectionSHA256 {
			return fmt.Errorf("gdd: staged bundle projection mutated during %s", stage)
		}
	}
	return nil
}

// hashDirectoryContents computes a deterministic SHA-256 over all relative paths,
// permission modes, and file bytes inside dir (rejecting symlinks) so post-execution
// checks detect both content AND mode-only changes to staged bundle files (P1-01).
func hashDirectoryContents(root string) (string, error) {
	h := sha256.New()
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, rErr := filepath.Rel(root, path)
		if rErr != nil {
			return rErr
		}
		if rel == "." {
			return nil
		}
		info, lErr := os.Lstat(path)
		if lErr != nil {
			return lErr
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlink not permitted in staged bundle projection: %s", rel)
		}
		_, _ = fmt.Fprintf(h, "%s|%04o|", filepath.ToSlash(rel), info.Mode().Perm())
		if info.IsDir() {
			_, _ = fmt.Fprintln(h, "dir")
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		_, _ = fmt.Fprintf(h, "file:%s\n", sha256Hex(data))
		return nil
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// submitFailedStageReceipt constructs a scrubbed negative effect receipt for ANY
// post-admission review/gate failure (preparation, checkout, policy freeze, non-approved
// verdict, executor failure, post-execution verification, or cleanup) and durably
// journals + submits it BEFORE run terminal settlement.
func submitFailedStageReceipt(
	ctx context.Context,
	rt *daemonRuntime,
	sr control.PendingGddStageRequest,
	actionKey string,
	binding gddStageBinding,
	stageReceipt map[string]any,
	cause error,
) error {
	failReceipt := map[string]any{
		"outcome":             "failed",
		"passed":              false,
		"verified_head_oid":   binding.SubjectOID,
		"check_policy_sha256": binding.CheckPolicySHA256,
		"bundle_revision_id":  binding.BundleRevisionID,
		"failure_code":        sanitizeStageFailureSummary(sr.Stage, cause),
	}
	if stageReceipt != nil {
		if v, ok := stageReceipt["verdict"].(string); ok && v != "" {
			failReceipt["verdict"] = v
		}
		if o, ok := stageReceipt["outcome"].(string); ok && o != "" && o != "passed" {
			failReceipt["outcome"] = o
		}
	}
	failEnv := map[string]any{
		"schema_version":     "symmetry.v2.gdd_stage_receipt",
		"action_key":         actionKey,
		"task_id":            sr.TaskID,
		"stage":              sr.Stage,
		"subject_commit_oid": binding.SubjectOID,
		"state":              gdd.StateFailed,
		"remote_receipt":     failReceipt,
	}
	err, _ := submitDurableStageReceipt(ctx, rt, actionKey, failEnv, nil)
	return err
}

// executeAdmittedReadOnlyStage runs an already-admitted `review` or `gates` intent through
// materialize -> verify -> freeze policy -> execute -> post-verify -> cleanup, guaranteeing
// EVERY post-admission exit produces ONE consistent durable effect receipt (succeeded ONLY
// when positive criteria & verifications hold, failed on ANY preparation/verdict/exec/
// verification/cleanup error).
// Returns (stageErr, positiveOutcome) where positiveOutcome == true means the stage itself
// passed all checks and journaled a `succeeded` receipt even if the HTTP PUT transport failed
// (so the run still settles `succeeded` while outbox replay delivers the matching receipt!).
func executeAdmittedReadOnlyStage(
	ctx context.Context,
	rt *daemonRuntime,
	deps automationDeps,
	sr control.PendingGddStageRequest,
	admittedRun *control.AdmittedRun,
	intent *control.GddIntentProjection,
	workDir string,
	binding gddStageBinding,
	verifiedPolicyBytes []byte,
) (error, gddStageDisposition) {
	failWith := func(stageReceipt map[string]any, cause error) (error, gddStageDisposition) {
		submitErr := submitFailedStageReceipt(ctx, rt, sr, intent.ActionKey, binding, stageReceipt, cause)
		return errors.Join(cause, submitErr), gddStageFailed
	}

	checkout, err := gdd.Materialize(ctx, deps.runner, workDir, admittedRun.RunID, binding.SubjectOID)
	if err != nil {
		return failWith(nil, err)
	}
	cleaned := false
	cleanupCheckout := func() error {
		if cleaned {
			return nil
		}
		cleaned = true
		if cErr := checkout.Cleanup(ctx); cErr != nil {
			return fmt.Errorf("cleanup disposable checkout: %w", cErr)
		}
		return nil
	}
	defer func() {
		_ = cleanupCheckout()
	}()

	if err := checkout.Verify(ctx, binding.SubjectOID); err != nil {
		return failWith(nil, errors.Join(err, cleanupCheckout()))
	}
	if frozenPolicyPath, pErr := freezePolicyInScratch(checkout.ScratchDir, verifiedPolicyBytes, binding.CheckPolicySHA256); pErr != nil {
		return failWith(nil, errors.Join(pErr, cleanupCheckout()))
	} else if frozenPolicyPath != "" {
		binding.CheckPolicyPath = frozenPolicyPath
	}

	runRO := func(callCtx context.Context, extraEnv []string, name string, args ...string) ([]byte, error) {
		return checkout.RunReadOnlyWithEnv(callCtx, binding.SubjectOID, extraEnv, name, args...)
	}
	var stageReceipt map[string]any
	if sr.Stage == "review" {
		stageReceipt, err = deps.reviewExec(ctx, runRO, checkout.Path, binding)
	} else {
		stageReceipt, err = deps.gateExec(ctx, runRO, checkout.Path, binding)
	}
	if err != nil {
		return failWith(stageReceipt, errors.Join(err, cleanupCheckout()))
	}
	if sr.Stage == "review" {
		if verdict, _ := stageReceipt["verdict"].(string); verdict != "approved" {
			return failWith(stageReceipt, errors.Join(fmt.Errorf("review verdict %q is not approved", verdict), cleanupCheckout()))
		}
	} else {
		passedVal, _ := stageReceipt["passed"].(bool)
		outcomeStr, _ := stageReceipt["outcome"].(string)
		if !passedVal || outcomeStr != "passed" {
			return failWith(stageReceipt, errors.Join(fmt.Errorf("gate result not passed: passed=%v outcome=%q", passedVal, outcomeStr), cleanupCheckout()))
		}
	}
	if err := verifyPostExecutionInputs(sr.Stage, binding); err != nil {
		return failWith(stageReceipt, errors.Join(err, cleanupCheckout()))
	}
	if err := checkout.Verify(ctx, binding.SubjectOID); err != nil {
		return failWith(stageReceipt, errors.Join(err, cleanupCheckout()))
	}
	if cErr := cleanupCheckout(); cErr != nil {
		return failWith(stageReceipt, cErr)
	}
	receipt := map[string]any{
		"schema_version":     "symmetry.v2.gdd_stage_receipt",
		"action_key":         intent.ActionKey,
		"task_id":            sr.TaskID,
		"stage":              sr.Stage,
		"subject_commit_oid": binding.SubjectOID,
		"state":              gdd.StateSucceeded,
		"remote_receipt":     stageReceipt,
	}
	return submitDurableStageReceipt(ctx, rt, intent.ActionKey, receipt, admittedRun)
}

// freezePolicyInScratch writes the already-verified policy bytes into a private read-only
// file inside checkout.ScratchDir and returns that immutable path (NEVER the mutable
// workspace path!) so review/gate commands execute against verified frozen policy bytes (P1-01).
func freezePolicyInScratch(scratchDir string, policyBytes []byte, expectedSHA string) (string, error) {
	if strings.TrimSpace(scratchDir) == "" || len(policyBytes) == 0 {
		return "", nil
	}
	sum := sha256.Sum256(policyBytes)
	if hex.EncodeToString(sum[:]) != strings.ToLower(strings.TrimSpace(expectedSHA)) {
		return "", errors.New("gdd: frozen policy bytes digest mismatch before scratch write")
	}
	frozenPath := filepath.Join(scratchDir, "policy-frozen-"+expectedSHA[:12]+".policy")
	if err := os.WriteFile(frozenPath, policyBytes, 0o600); err != nil {
		return "", fmt.Errorf("gdd: write frozen policy file: %w", err)
	}
	if err := os.Chmod(frozenPath, 0o400); err != nil {
		_ = os.Remove(frozenPath)
		return "", fmt.Errorf("gdd: lock frozen policy file read-only: %w", err)
	}
	return frozenPath, nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// readFrozenIsolatedToken reads the isolated token file ONCE into memory and computes
// its SHA-256 fingerprint so fingerprint validation, REST principal verification, and
// git push all consume the exact same frozen in-memory bytes (P1-04).
func readFrozenIsolatedToken(cfg *gdd.IsolatedCredentialConfig) (token string, fingerprint string, ok bool) {
	if cfg == nil {
		return "", "", false
	}
	if tok := strings.TrimSpace(cfg.FrozenToken); tok != "" {
		return tok, sha256Hex([]byte(tok)), true
	}
	if tf := strings.TrimSpace(cfg.TokenFilePath); tf != "" {
		raw, err := os.ReadFile(tf)
		if err != nil {
			return "", "", false
		}
		if trimmed := strings.TrimSpace(string(raw)); trimmed != "" {
			return trimmed, sha256Hex([]byte(trimmed)), true
		}
	}
	return "", "", false
}

// bindFrozenProviderToken pins the provider REST client to the exact frozen in-memory
// isolated token and enables mandatory pre-write active-principal verification (P1-04).
func bindFrozenProviderToken(provider gdd.Provider, frozenTok string) {
	if provider == nil {
		return
	}
	switch p := provider.(type) {
	case *gdd.GitHubProvider:
		if frozenTok != "" {
			p.Token = frozenTok
		}
		p.VerifyPrincipal = true
	case *gdd.AzureProvider:
		if frozenTok != "" {
			p.Token = frozenTok
		}
		p.VerifyPrincipal = true
	}
}

var (
	gddContractValidatorOnce sync.Once
	gddContractValidator     *contracts.Validator
	gddContractValidatorErr  error
)

func validateStageReceiptSchema(raw []byte) error {
	gddContractValidatorOnce.Do(func() {
		gddContractValidator, gddContractValidatorErr = contracts.NewValidator()
	})
	if gddContractValidatorErr != nil {
		return fmt.Errorf("init contract validator: %w", gddContractValidatorErr)
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return fmt.Errorf("decode stage receipt: %w", err)
	}
	if obj, ok := decoded.(map[string]any); ok {
		if sv, _ := obj["schema_version"].(string); sv == "symmetry.v2.gdd_publication_result" {
			return gddContractValidator.Validate("gdd-publication-result", decoded)
		}
	}
	return gddContractValidator.Validate("receipts", decoded)
}

// sanitizeStageFailureSummary returns a scrubbed, bounded structured failure summary
// code instead of copying raw `err.Error()` / raw subprocess stderr into receipts (P1-01).
func sanitizeStageFailureSummary(stage string, err error) string {
	if err == nil {
		return stage + "_failed"
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "passed=false") || strings.Contains(msg, "reported failure") || strings.Contains(msg, "is not approved") || strings.Contains(msg, "not passed"):
		return stage + "_rejected_by_verdict"
	case strings.Contains(msg, "cleanup disposable checkout"):
		return stage + "_cleanup_failed"
	case strings.Contains(msg, "mutated") || strings.Contains(msg, "re-read frozen policy") || strings.Contains(msg, "re-verify staged bundle"):
		return stage + "_integrity_failed"
	case strings.Contains(msg, "json"):
		return stage + "_invalid_output_format"
	case strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline exceeded"):
		return stage + "_timed_out"
	default:
		return stage + "_command_failed"
	}
}

// buildConfiguredReviewExec runs the operator-configured review CLI strictly inside
// `checkout.RunReadOnly` after verifying the frozen policy & bundle binding, and parses
// its structured JSON verdict (requiring `verdict == "approved"` for positive acceptance).
func buildConfiguredReviewExec(argv []string) func(ctx context.Context, runRO gddReadOnlyExec, roPath string, binding gddStageBinding) (map[string]any, error) {
	return func(ctx context.Context, runRO gddReadOnlyExec, _ string, binding gddStageBinding) (map[string]any, error) {
		out, err := runRO(ctx, binding.Env(), argv[0], argv[1:]...)
		if err != nil {
			return nil, fmt.Errorf("configured review command failed: %w", err)
		}
		var parsed map[string]any
		if uErr := json.Unmarshal(bytes.TrimSpace(out), &parsed); uErr != nil {
			return nil, fmt.Errorf("configured review command must emit JSON verdict: %w", uErr)
		}
		if v, _ := parsed["verdict"].(string); v == "" {
			return nil, errors.New("configured review command JSON omitted verdict")
		}
		// P1-01: Emit ONLY allowlisted compact structured receipt fields (well under the
		// 64-property limit in contracts/generated/schemas/receipts.schema.json) — NEVER forwarding
		// arbitrary unbounded CLI keys into `remote_receipt`!
		verdict, _ := parsed["verdict"].(string)
		compact := buildAllowlistedStageReceipt(parsed, binding, "review")
		compact["verdict"] = verdict
		compact["passed"] = verdict == "approved"
		if verdict != "approved" {
			return compact, fmt.Errorf("configured review command verdict %q is not approved", verdict)
		}
		return compact, nil
	}
}

// buildConfiguredGateExec runs the operator-configured gate check CLI strictly inside
// `checkout.RunReadOnly` and records pass only when the command exits 0.
// P1-01: When the gate JSON specifies `passed: false` and omits `outcome`, set
// `outcome: "failed"` (NEVER defaulting to `"passed"`!) and return an error so a failing
// gate verdict can never settle as succeeded!
func buildConfiguredGateExec(argv []string) func(ctx context.Context, runRO gddReadOnlyExec, roPath string, binding gddStageBinding) (map[string]any, error) {
	return func(ctx context.Context, runRO gddReadOnlyExec, _ string, binding gddStageBinding) (map[string]any, error) {
		out, err := runRO(ctx, binding.Env(), argv[0], argv[1:]...)
		if err != nil {
			return nil, fmt.Errorf("configured gate command failed: %w", err)
		}
		var parsed map[string]any
		if len(bytes.TrimSpace(out)) > 0 && json.Unmarshal(bytes.TrimSpace(out), &parsed) == nil && parsed != nil {
			passedVal, hasPassed := parsed["passed"].(bool)
			if !hasPassed {
				passedVal = true
			}
			outcomeStr, hasOutcome := parsed["outcome"].(string)
			if !hasOutcome || strings.TrimSpace(outcomeStr) == "" {
				if passedVal {
					outcomeStr = "passed"
				} else {
					outcomeStr = "failed"
				}
			}
			compact := buildAllowlistedStageReceipt(parsed, binding, "gates")
			compact["passed"] = passedVal
			compact["outcome"] = outcomeStr
			if !passedVal || outcomeStr != "passed" {
				return compact, fmt.Errorf("configured gate command reported failure: passed=%v outcome=%q", passedVal, outcomeStr)
			}
			return compact, nil
		}
		return map[string]any{
			"outcome":             "passed",
			"passed":              true,
			"verified_head_oid":   binding.SubjectOID,
			"check_policy_sha256": binding.CheckPolicySHA256,
			"bundle_revision_id":  binding.BundleRevisionID,
		}, nil
	}
}

// buildAllowlistedStageReceipt projects only a compact, bounded allowlist of safe
// structured fields from CLI JSON output into `remote_receipt` so arbitrary CLI
// properties can never overflow the 64-property limit in receipts.schema.json (P1-01).
func buildAllowlistedStageReceipt(parsed map[string]any, binding gddStageBinding, stage string) map[string]any {
	compact := map[string]any{
		"verified_head_oid":   binding.SubjectOID,
		"check_policy_sha256": binding.CheckPolicySHA256,
		"bundle_revision_id":  binding.BundleRevisionID,
	}
	if s, ok := parsed["summary"].(string); ok && strings.TrimSpace(s) != "" {
		if len(s) > 1024 {
			s = s[:1024]
		}
		compact["summary"] = s
	}
	if fc, ok := parsed["findings_count"].(float64); ok {
		compact["findings_count"] = int(fc)
	} else if findings, ok := parsed["findings"].([]any); ok {
		compact["findings_count"] = len(findings)
	}
	if o, ok := parsed["outcome"].(string); ok && strings.TrimSpace(o) != "" && stage == "review" {
		compact["outcome"] = o
	}
	return compact
}

// treeExecRunner executes commands inside a real OS-supervised `proc.StartTree`
// (Windows Job Object / Linux process group) so every descendant is proven stopped
// before returning (P1-01).
type treeExecRunner struct{}

func (treeExecRunner) Run(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
	return (treeExecRunner{}).RunWithEnv(ctx, dir, nil, nil, name, args...)
}

func (treeExecRunner) RunWithStdin(ctx context.Context, dir string, stdin io.Reader, name string, args ...string) ([]byte, error) {
	return (treeExecRunner{}).RunWithEnv(ctx, dir, nil, stdin, name, args...)
}

func (treeExecRunner) RunWithEnv(ctx context.Context, dir string, env []string, stdin io.Reader, name string, args ...string) ([]byte, error) {
	out, _, err := runSupervisedCommandTree(ctx, dir, env, stdin, name, args...)
	return out, err
}

func runSupervisedCommandTree(ctx context.Context, dir string, env []string, stdin io.Reader, name string, args ...string) ([]byte, string, error) {
	resolved, err := exec.LookPath(name)
	if err != nil {
		return nil, "", fmt.Errorf("resolve %s: %w", name, err)
	}
	var childEnv []string
	if env != nil {
		childEnv = append(cleanProcessEnv(env), "GIT_TERMINAL_PROMPT=0", "GH_PROMPT_DISABLED=1")
	} else {
		childEnv = append(cleanProcessEnv(os.Environ()), "GIT_TERMINAL_PROMPT=0", "GH_PROMPT_DISABLED=1")
	}

	outR, outW, err := os.Pipe()
	if err != nil {
		return nil, "", err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		_ = outR.Close()
		_ = outW.Close()
		return nil, "", err
	}
	var inR, inW *os.File
	if stdin != nil {
		// Write stdin to a private temp file instead of an OS pipe so Windows
		// CreateProcess (which inherits all inheritable handles including pipe
		// write ends when inheritHandles=true) can NEVER deadlock waiting for EOF
		// on a pipe whose write end leaked into the child (e.g. `git cat-file --batch`).
		tmpIn, fErr := os.CreateTemp("", "symmetry-stdin-*")
		if fErr != nil {
			_ = outR.Close()
			_ = outW.Close()
			_ = errR.Close()
			_ = errW.Close()
			return nil, "", fErr
		}
		tmpInPath := tmpIn.Name()
		defer func() { _ = os.Remove(tmpInPath) }()
		if _, cpErr := io.Copy(tmpIn, stdin); cpErr != nil {
			_ = tmpIn.Close()
			_ = outR.Close()
			_ = outW.Close()
			_ = errR.Close()
			_ = errW.Close()
			return nil, "", cpErr
		}
		if _, seekErr := tmpIn.Seek(0, io.SeekStart); seekErr != nil {
			_ = tmpIn.Close()
			_ = outR.Close()
			_ = outW.Close()
			_ = errR.Close()
			_ = errW.Close()
			return nil, "", seekErr
		}
		inR = tmpIn
	}
	_ = inW

	tree, err := proc.StartTree(proc.Spec{
		Path:         resolved,
		Args:         args,
		Dir:          dir,
		Env:          childEnv,
		Stdin:        inR,
		Stdout:       outW,
		Stderr:       errW,
		StartContext: ctx,
	})
	_ = outW.Close()
	_ = errW.Close()
	if inR != nil {
		_ = inR.Close()
	}
	if err != nil {
		_ = outR.Close()
		_ = errR.Close()
		if inW != nil {
			_ = inW.Close()
		}
		return nil, "", fmt.Errorf("start %s tree: %w", name, err)
	}

	if inW != nil {
		go func() {
			_, _ = io.Copy(inW, stdin)
			_ = inW.Close()
		}()
	}
	var stdoutBuf, stderrBuf bytes.Buffer
	outDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(&stdoutBuf, outR)
		_ = outR.Close()
		close(outDone)
	}()
	errDone := make(chan struct{})
	go func() {
		_, _ = io.Copy(&stderrBuf, errR)
		_ = errR.Close()
		close(errDone)
	}()

	waitCh := make(chan error, 1)
	go func() { waitCh <- tree.Wait() }()

	var waitErr error
	select {
	case waitErr = <-waitCh:
	case <-ctx.Done():
		waitErr = ctx.Err()
	}
	mechanism, stopErr := proveStoppedTree(ctx, tree)
	<-outDone
	<-errDone
	if stopErr != nil {
		return nil, "", errors.Join(waitErr, stopErr)
	}
	if waitErr != nil {
		msg := strings.TrimSpace(stderrBuf.String())
		if len(msg) > 512 {
			msg = msg[:512]
		}
		return nil, mechanism, fmt.Errorf("%s failed: %w: %s", name, waitErr, msg)
	}
	return stdoutBuf.Bytes(), mechanism, nil
}

// runWriterStageTree executes the real configured writer-stage command (`implement` /
// `simplify`) inside a real `proc.StartTree` process tree and obtains a real OS-proven
// stop mechanism from that exact writer process tree via `proveStoppedTree`.
// P1-01: FAILS CLOSED if no real writer command is configured — NEVER running `true` or
// `cmd.exe /c exit 0` as a fake stop-probe!
func runWriterStageTree(ctx context.Context, stage, workDir string, writerCmd []string, sink *workroomTimelineSink, runID string) (string, int, error) {
	if len(writerCmd) == 0 || strings.TrimSpace(writerCmd[0]) == "" {
		return "", 0, fmt.Errorf("gdd writer stage %q executor command is not configured; refusing fake stop-probe", stage)
	}
	name := writerCmd[0]
	args := writerCmd[1:]
	resolved, err := exec.LookPath(name)
	if err != nil {
		return "", 0, fmt.Errorf("resolve writer stage %q command %s: %w", stage, name, err)
	}
	tree, err := proc.StartTree(proc.Spec{
		Path:         resolved,
		Args:         args,
		Dir:          workDir,
		Env:          gdd.SanitizedCodingTurnEnv(os.Environ()),
		StartContext: ctx,
	})
	if err != nil {
		return "", 0, fmt.Errorf("start writer stage %q process tree: %w", stage, err)
	}
	// P1: Register the admitted GDD writer as the live supervised control consumer for its
	// run so a `Pause & Take Over` abort command terminates THIS process tree instead of
	// letting a hung writer block takeover indefinitely.
	if sink != nil && runID != "" {
		sink.RegisterSessionControl(runID, "", tree)
		defer sink.UnregisterSessionControl(runID)
	}
	// P1: Honor `symmetryd serve` cancellation while waiting — a stalled writer must never
	// pin shutdown; the tree is stopped and reaped by `proveStoppedTree` below.
	waitCh := make(chan error, 1)
	go func() { waitCh <- tree.Wait() }()
	var waitErr error
	select {
	case waitErr = <-waitCh:
	case <-ctx.Done():
		waitErr = ctx.Err()
	}
	mech, stopErr := proveStoppedTree(ctx, tree)
	if stopErr != nil {
		return "", tree.Pid(), errors.Join(waitErr, stopErr)
	}
	if waitErr != nil {
		return mech, tree.Pid(), waitErr
	}
	return mech, tree.Pid(), nil
}

// cleanProcessEnv drops malformed/empty keys (including Windows `=C:=...` drive pseudo-vars)
// so `proc.StartTree` never rejects the inherited OS environment.
func cleanProcessEnv(base []string) []string {
	out := make([]string, 0, len(base))
	for _, kv := range base {
		key, _, ok := strings.Cut(kv, "=")
		if !ok || strings.TrimSpace(key) == "" {
			continue
		}
		out = append(out, kv)
	}
	return out
}
