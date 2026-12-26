package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/gdd"
	"github.com/wxxb789/symmetry/daemon/internal/harnesssync"
	"github.com/wxxb789/symmetry/daemon/internal/replay"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

// gddTerminalBody matches contracts/generated/schemas/terminal-transition.schema.json (no forbidden run_id!).
type gddTerminalBody struct {
	SchemaVersion string             `json:"schema_version"`
	Generation    int64              `json:"generation"`
	ClaimID       string             `json:"claim_id"`
	TransitionID  string             `json:"transition_id"`
	State         string             `json:"state"`
	RuntimeEpoch  int64              `json:"runtime_epoch"`
	Outcome       gddTerminalOutcome `json:"outcome"`
}

type gddTerminalOutcome struct {
	ExitCode int `json:"exit_code"`
}

// gddReadOnlyExec runs a command inside checkout.RunReadOnly so review/gate callbacks
// execute exclusively through the enforced read-only runner boundary (P1-03).
type gddReadOnlyExec func(ctx context.Context, extraEnv []string, name string, args ...string) ([]byte, error)

// gddStageBinding carries the frozen stage authority tuple passed to review/gate executors (P1-01).
type gddStageBinding struct {
	SubjectOID             string
	CheckPolicySHA256      string
	CheckPolicyPath        string
	BundleRevisionID       string
	BundleManifestSHA256   string
	BundleProjectionPath   string
	BundleProjectionSHA256 string
	BundleCacheRoot        string
	BundleRevision         *harnesssync.BundleRevision
}

// Env returns explicit frozen-input environment bindings injected into review/gate
// commands executed under checkout.RunReadOnly so commands execute against the verified
// immutable policy file and exact staged bundle projection rather than mutable paths (P1-01).
func (b gddStageBinding) Env() []string {
	env := []string{
		"SYMMETRY_FROZEN_SUBJECT_OID=" + b.SubjectOID,
		"SYMMETRY_FROZEN_CHECK_POLICY_SHA256=" + b.CheckPolicySHA256,
		"SYMMETRY_FROZEN_BUNDLE_REVISION_ID=" + b.BundleRevisionID,
	}
	if b.CheckPolicyPath != "" {
		env = append(env, "SYMMETRY_FROZEN_CHECK_POLICY_PATH="+b.CheckPolicyPath)
	}
	if b.BundleManifestSHA256 != "" {
		env = append(env, "SYMMETRY_FROZEN_BUNDLE_MANIFEST_SHA256="+b.BundleManifestSHA256)
	}
	if b.BundleProjectionPath != "" {
		env = append(env, "SYMMETRY_FROZEN_BUNDLE_PROJECTION_PATH="+b.BundleProjectionPath)
	}
	return env
}

// automationDeps lets tests inject deterministic provider/CLI runners while
// production `symmetryd serve` / `symmetryd gdd` uses ExecRunner and live REST clients.
type automationDeps struct {
	runner         gdd.Runner
	httpClient     *http.Client
	azureBaseURL   string
	githubBaseURL  string
	githubHost     string
	githubToken    string
	azureToken     string
	isolatedConfig *gdd.IsolatedCredentialConfig
	// Optional Mode 2 stage hooks (default to real checkpoint/materialize/verify/publish).
	stageWorkDir   string
	consentedPaths []string
	providerKind   gdd.ProviderKind
	providerScope  gdd.Scope
	expectedAuthor string
	// P1-03: Callbacks receive ONLY the enforced `runRO` runner + read-only path string
	// (NEVER the mutable `*gdd.Checkout` object) so callbacks cannot bypass `runRO`!
	reviewExec func(ctx context.Context, runRO gddReadOnlyExec, roPath string, binding gddStageBinding) (map[string]any, error)
	gateExec   func(ctx context.Context, runRO gddReadOnlyExec, roPath string, binding gddStageBinding) (map[string]any, error)
	// P1-01: Real configured writer commands for implement/simplify (NO fake stop-probe fallback!)
	// and local frozen policy/bundle digests verified before running review/gate commands.
	implementCmd      []string
	simplifyCmd       []string
	reviewCmd         []string
	gateCmd           []string
	checkPolicySHA256 string
	checkPolicyPath   string
	checkPolicyBytes  []byte
	activeBundleRevID string
	activeBundleSHA   string
	activeBundlePath  string
}

func defaultAutomationDeps(rt *daemonRuntime) automationDeps {
	policySHA, policyPath, policyBytes := loadLocalCheckPolicy()
	deps := automationDeps{
		runner:            treeExecRunner{},
		githubBaseURL:     strings.TrimSpace(os.Getenv("SYMMETRY_GITHUB_API_URL")),
		githubHost:        strings.TrimSpace(os.Getenv("SYMMETRY_GITHUB_HOST")),
		githubToken:       strings.TrimSpace(os.Getenv("SYMMETRY_GDD_GITHUB_TOKEN")),
		azureBaseURL:      strings.TrimSpace(os.Getenv("SYMMETRY_AZURE_DEVOPS_URL")),
		azureToken:        strings.TrimSpace(os.Getenv("SYMMETRY_GDD_AZURE_TOKEN")),
		expectedAuthor:    strings.TrimSpace(os.Getenv("SYMMETRY_GDD_EXPECTED_AUTHOR")),
		checkPolicySHA256: policySHA,
		checkPolicyPath:   policyPath,
		checkPolicyBytes:  policyBytes,
	}
	if paths := strings.TrimSpace(os.Getenv("SYMMETRY_GDD_CONSENTED_PATHS")); paths != "" {
		for _, p := range strings.Split(paths, ",") {
			if trimmed := strings.TrimSpace(p); trimmed != "" {
				deps.consentedPaths = append(deps.consentedPaths, trimmed)
			}
		}
	}
	// P1-01: Wire real production writer, review & gate CLI/script executors from config/env
	// (failing closed ONLY when genuinely unconfigured!).
	if cmd := parseConfiguredCommand(os.Getenv("SYMMETRY_GDD_IMPLEMENT_CMD")); len(cmd) > 0 {
		deps.implementCmd = cmd
	}
	if cmd := parseConfiguredCommand(os.Getenv("SYMMETRY_GDD_SIMPLIFY_CMD")); len(cmd) > 0 {
		deps.simplifyCmd = cmd
	}
	if cmd := parseConfiguredCommand(os.Getenv("SYMMETRY_GDD_REVIEW_CMD")); len(cmd) > 0 {
		deps.reviewCmd = cmd
		deps.reviewExec = buildConfiguredReviewExec(cmd)
	}
	if cmd := parseConfiguredCommand(os.Getenv("SYMMETRY_GDD_GATE_CMD")); len(cmd) > 0 {
		deps.gateCmd = cmd
		deps.gateExec = buildConfiguredGateExec(cmd)
	}
	if rt != nil && rt.enrollment != nil && rt.enrollment.InstanceKind == "automation" {
		principal := strings.TrimSpace(os.Getenv("SYMMETRY_GDD_ISOLATED_PRINCIPAL"))
		provider := gdd.ProviderKind(strings.TrimSpace(os.Getenv("SYMMETRY_GDD_ISOLATED_PROVIDER")))
		remoteURL := strings.TrimSpace(os.Getenv("SYMMETRY_GDD_ISOLATED_REMOTE_URL"))
		gitConfig := strings.TrimSpace(os.Getenv("SYMMETRY_GDD_ISOLATED_GIT_CONFIG"))
		credHelper := strings.TrimSpace(os.Getenv("SYMMETRY_GDD_ISOLATED_CREDENTIAL_HELPER"))
		tokenFile := strings.TrimSpace(os.Getenv("SYMMETRY_GDD_ISOLATED_TOKEN_FILE"))
		// P1-04: Never self-assert `ControlVerifiedCustody` from local env! It starts `false`
		// here and is populated strictly from Control's authenticated intent admission response
		// (`intent.IsolatedVCSCustodyVerified`) in `buildPublishRequest`!
		if principal != "" && remoteURL != "" && (gitConfig != "" || credHelper != "" || tokenFile != "") {
			deps.isolatedConfig = &gdd.IsolatedCredentialConfig{
				EnrolledAutomationInstance: true,
				ControlVerifiedCustody:     false,
				Provider:                   provider,
				Principal:                  principal,
				RemoteURL:                  remoteURL,
				GitConfigPath:              gitConfig,
				CredentialHelper:           credHelper,
				TokenFilePath:              tokenFile,
			}
		}
	}
	return deps
}

// runGdd exposes Mode 2 GDD stage execution and Mode 3 PR review poster commands
// on the production `symmetryd` CLI.
func runGdd(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("gdd requires a subcommand: checkpoint|verify|publish|post-reviews")
	}
	switch args[0] {
	case "checkpoint":
		return runGddCheckpoint(ctx, args[1:], stdout)
	case "verify":
		return runGddVerify(ctx, args[1:], stdout)
	case "post-reviews":
		return runGddPostReviews(ctx, args[1:], stdout)
	default:
		return fmt.Errorf("unknown gdd subcommand %q", args[0])
	}
}

func runGddCheckpoint(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("gdd checkpoint", flag.ContinueOnError)
	dir := flags.String("path", ".", "worktree directory")
	branch := flags.String("branch", "", "new checkpoint branch name")
	message := flags.String("message", "symmetry: GDD checkpoint", "checkpoint commit message")
	if err := flags.Parse(args); err != nil {
		return err
	}
	oid, err := gdd.Checkpoint(ctx, gdd.ExecRunner{}, *dir, *branch, *message, flags.Args())
	if err != nil {
		return err
	}
	return writeJSON(stdout, map[string]string{"subject_commit_oid": oid, "branch": *branch})
}

func runGddVerify(ctx context.Context, args []string, stdout io.Writer) (retErr error) {
	flags := flag.NewFlagSet("gdd verify", flag.ContinueOnError)
	dir := flags.String("path", ".", "source repository directory")
	runID := flags.String("run", "", "run UUID")
	subject := flags.String("subject", "", "frozen subject commit OID")
	if err := flags.Parse(args); err != nil {
		return err
	}
	checkout, err := gdd.Materialize(ctx, gdd.ExecRunner{}, *dir, *runID, *subject)
	if err != nil {
		return err
	}
	defer func() {
		if cErr := checkout.Cleanup(ctx); cErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("cleanup disposable checkout: %w", cErr))
		}
	}()

	if err := checkout.Verify(ctx, *subject); err != nil {
		return err
	}
	return writeJSON(stdout, map[string]any{
		"verified_head_oid": *subject,
		"outcome":           "clean",
		"passed":            true,
	})
}

func runGddPostReviews(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("gdd post-reviews", flag.ContinueOnError)
	statePath := flags.String("state", "", "state database path")
	limit := flags.Int("limit", 10, "maximum pending review requests to process")
	if err := flags.Parse(args); err != nil {
		return err
	}
	rt, err := openRuntimeAt(ctx, *statePath)
	if err != nil {
		return err
	}
	defer rt.close()

	processed, err := pollAndPostPrReviews(ctx, rt, defaultAutomationDeps(rt), *limit)
	if err != nil {
		return err
	}
	return writeJSON(stdout, map[string]any{"processed": processed})
}

// pollAutomationTick runs inside `symmetryd serve` on each heartbeat tick:
//   - For enrolled `automation` instances, discovers, admits, posts/reconciles, and
//     settles ready Mode 3 PR review requests through `gdd.Poster`.
//   - Claims and executes queued Mode 2 GDD stage execution_requests end-to-end
//     (implement/simplify checkpoint -> review/gates disposable verify -> publish).
//   - Discovers and reconciles Mode 2 `gdd_stage_intents` requiring readback.
func pollAutomationTick(ctx context.Context, rt *daemonRuntime, deps automationDeps) {
	if rt == nil || rt.enrollment == nil {
		return
	}
	_, _ = replayPendingGddEffectOutbox(ctx, rt, 20)
	_, _ = replayPendingGddTerminalOutbox(ctx, rt, 20)
	if rt.enrollment.InstanceKind == "automation" {
		_, _ = pollAndPostPrReviews(ctx, rt, deps, 10)
	}
	_, _ = pollAndExecuteGddStages(ctx, rt, deps, 10)
	_, _ = pollAndReconcileGddIntents(ctx, rt, deps, 10)
}

// pollAndPostPrReviews executes the full Mode 3 poster loop for a dedicated
// automation poster instance: list pending -> atomic admit -> `gdd.Poster.Submit`
// (with SQLite pre-send journaling & readback-only replay) -> `PUT /api/v2/receipts/pr-reviews/:action_key`.
func pollAndPostPrReviews(ctx context.Context, rt *daemonRuntime, deps automationDeps, limit int) (int, error) {
	if rt == nil || rt.enrollment == nil {
		return 0, errors.New("daemon runtime is not enrolled")
	}
	if rt.enrollment.InstanceKind != "automation" {
		return 0, errors.New("pr review posting requires an enrolled automation instance")
	}

	// R3-P1-01: At limit==1, alternate `prefer=readback` / `prefer=fresh` across consecutive
	// one-shot invocations so neither queue is starved.
	const preferKey = "pr_review_prefer_readback"
	prefer := ""
	if limit == 1 {
		preferReadback := rt.prReviewPrefer()
		if rt.store != nil {
			if saved, ok, cErr := rt.store.MetaValue(ctx, preferKey); cErr == nil && ok {
				preferReadback = saved == "1"
			}
		}
		if preferReadback {
			prefer = "readback"
		} else {
			prefer = "fresh"
		}
		rt.setPRReviewPrefer(!preferReadback)
		if rt.store != nil {
			value := "0"
			if rt.prReviewPrefer() {
				value = "1"
			}
			_ = rt.store.SetMetaValue(ctx, preferKey, value)
		}
	}
	pending, err := rt.client.ListPendingPrReviewsWithPrefer(ctx, rt.token, limit, prefer)
	if err != nil {
		return 0, err
	}

	poster := gdd.Poster{
		Runner:       deps.runner,
		Journal:      rt.store,
		AzureBaseURL: deps.azureBaseURL,
		GitHubHost:   deps.githubHost,
		GitHubToken:  deps.githubToken,
		HTTPClient:   deps.httpClient,
	}

	processed := 0
	var errs []error
	for _, item := range pending {
		sub, err := rt.client.AdmitPrReview(ctx, rt.token, item.ID)
		if err != nil {
			errs = append(errs, fmt.Errorf("admit pr review %s: %w", item.ID, err))
			continue
		}

		req := gdd.PosterSubmission{
			TaskID:               sub.TaskID,
			ActionKey:            sub.ActionKey,
			AdmissionDisposition: gdd.AdmissionDisposition(sub.AdmissionDisposition),
			Provider:             gdd.ProviderKind(sub.Provider),
			Repository:           sub.Repository,
			Organization:         derefString(sub.Organization),
			Project:              derefString(sub.Project),
			RepositoryID:         derefString(sub.RepositoryID),
			ExpectedActor:        derefString(sub.ExpectedActor),
			Number:               sub.PRNumber,
			CommitOID:            sub.CommitOID,
			IterationID:          derefInt(sub.IterationID),
			Body:                 sub.BodyMarkdown,
		}

		receiptEnvelope, submitErr := poster.Submit(ctx, req)
		if receiptEnvelope != nil {
			// Scrub through mandatory egress boundary before transmitting receipt to Control.
			if raw, mErr := json.Marshal(receiptEnvelope); mErr == nil {
				if scrubbed, sErr := rt.scrubStructured(raw); sErr == nil {
					var scrubbedMap map[string]any
					if uErr := json.Unmarshal(scrubbed, &scrubbedMap); uErr == nil {
						receiptEnvelope = scrubbedMap
					}
				}
			}
			if recErr := rt.client.SubmitPrReviewReceipt(ctx, rt.token, sub.ActionKey, receiptEnvelope); recErr != nil {
				errs = append(errs, fmt.Errorf("submit receipt %s: %w", sub.ActionKey, recErr))
				continue
			}
			processed++
		}
		if submitErr != nil {
			errs = append(errs, fmt.Errorf("post review %s: %w", sub.ActionKey, submitErr))
		}
	}

	return processed, errors.Join(errs...)
}

// pollAndExecuteGddStages drives the production Mode 2 GDD pipeline loop:
// lists pending stage execution_requests -> claims via AdmitWorkroomRequest ->
// executes stage (checkpoint / disposable verify / publish) -> AdmitGddIntent ->
// SubmitEffectReceipt -> settles run cleanly.
func pollAndExecuteGddStages(ctx context.Context, rt *daemonRuntime, deps automationDeps, limit int) (int, error) {
	if rt == nil || rt.enrollment == nil {
		return 0, errors.New("daemon runtime is not enrolled")
	}
	reqs, err := rt.client.ListPendingGddStageRequests(ctx, rt.token, limit)
	if err != nil {
		return 0, err
	}
	executed := 0
	var errs []error
	for _, sr := range reqs {
		if err := executeGddStageRequest(ctx, rt, deps, sr); err != nil {
			errs = append(errs, fmt.Errorf("gdd stage %s (%s): %w", sr.Stage, sr.ExecutionRequestID, err))
			continue
		}
		executed++
	}
	return executed, errors.Join(errs...)
}

func executeGddStageRequest(ctx context.Context, rt *daemonRuntime, deps automationDeps, sr control.PendingGddStageRequest) error {
	launchID := newLaunchIncarnationID()
	receiptID := newLaunchIncarnationID()
	admittedRun, err := rt.client.AdmitWorkroomRequest(ctx, rt.token, sr.WorkroomID, control.AdmitRequest{
		RequestID: sr.ExecutionRequestID,
		LaunchID:  launchID,
		ReceiptID: receiptID,
	})
	if err != nil {
		return err
	}
	stopRenewal := startLeaseRenewal(ctx, rt, admittedRun)
	defer stopRenewal()
	if admittedRun.LaunchID != "" {
		launchID = admittedRun.LaunchID
	}
	if admittedRun.ReceiptID != "" {
		receiptID = admittedRun.ReceiptID
	}
	// P1-01: For review/gates, run the stage and ensure any failed intent receipt is
	// journaled+submitted BEFORE settling the run terminal state.

	// P1-01: Execute stage commands and capture real OS process-tree stop-proof for writer
	// stages through `supervise.Run` before settling/releasing!
	stageErr, disposition, actionKey, provenMech, provenPid := runAdmittedGddStage(ctx, rt, deps, sr, admittedRun)

	// P1-01: NEVER settle a run `succeeded` before Control accepts the effect receipt!
	// When a positive effect receipt hits a retryable delivery error and is durably journaled,
	// `gdd_settlement:<actionKey>` is ALREADY persisted BEFORE the outbox row and initial HTTP
	// send; release any writer worktree stop-proof now and hold the terminal transition until
	// replay confirms acceptance (settling `succeeded`) OR permanent 4xx rejection (`failed`).
	if disposition == gddStageDeferred {
		relErr := releaseGddStageWriterWorktree(ctx, rt, admittedRun, launchID, receiptID, provenMech, provenPid)
		return errors.Join(stageErr, relErr)
	}

	// P1-01: Settle the claimed run AND release the physical writer worktree claim through
	// the existing typed, SQLite-journaled replay paths (`journalOutbox` + `SubmitTerminal`,
	// `RecordWorktreeRelease` + `releaseWriter`/`sendWorktreeRelease`) using strict v2 schemas!
	termState := "succeeded"
	exitCode := 0
	if disposition != gddStageSucceeded {
		termState = "failed"
		exitCode = 1
	}
	// When a positive/deferred effect receipt already durably queued the deterministic
	// terminal outbox row before ACKing the effect, deliver that exact transition_id so
	// we never emit duplicate terminal rows for the same run/actionKey!
	settleErr := submitGddRunTerminalForAction(ctx, rt, admittedRun, actionKey, termState, exitCode)
	relErr := releaseGddStageWriterWorktree(ctx, rt, admittedRun, launchID, receiptID, provenMech, provenPid)
	return errors.Join(stageErr, settleErr, relErr)
}

func submitGddRunTerminal(
	ctx context.Context,
	rt *daemonRuntime,
	admitted *control.AdmittedRun,
	termState string,
	exitCode int,
) error {
	return submitGddRunTerminalForAction(ctx, rt, admitted, "", termState, exitCode)
}

func submitGddRunTerminalForAction(
	ctx context.Context,
	rt *daemonRuntime,
	admitted *control.AdmittedRun,
	actionKey string,
	termState string,
	exitCode int,
) error {
	transitionID := "gdd-term-" + newLaunchIncarnationID()
	if actionKey != "" {
		transitionID = gddDeferredTerminalID(actionKey, admitted.RunID, termState)
	}
	scrubbedTerm, err := buildGddTerminalPayload(rt, admitted, transitionID, termState, exitCode)
	if err != nil {
		return err
	}
	outboxID := "gdd-term:" + admitted.RunID + ":" + transitionID
	if jErr := rt.journalOutbox(ctx, outboxID, replay.TerminalKind(admitted.RunID, transitionID), scrubbedTerm); jErr != nil {
		return fmt.Errorf("journal gdd terminal transition: %w", jErr)
	}
	if _, err := rt.client.SubmitTerminal(ctx, rt.token, admitted.RunID, transitionID, scrubbedTerm); err != nil {
		return fmt.Errorf("settle gdd run %s (journaled for replay): %w", admitted.RunID, err)
	}
	_ = rt.store.AckOutbox(ctx, outboxID)
	return nil
}

func releaseGddStageWriterWorktree(
	ctx context.Context,
	rt *daemonRuntime,
	admitted *control.AdmittedRun,
	launchID, receiptID string,
	provenMech string,
	provenPid int,
) error {
	if admitted.AccessMode == "writer" && admitted.LocalWorktreeID != "" {
		if provenMech == "" {
			return fmt.Errorf("writer worktree %s lacks verified OS process-tree stop proof", admitted.LocalWorktreeID)
		}
		ownerSession := admitted.OwnerSessionID
		if ownerSession == "" {
			ownerSession = "session-" + admitted.RunID
		}
		// P1-01: Reuse the existing durable SQLite stop-proof + typed `releaseBody`
		// (`symmetry.v2.worktree_release`, NO forbidden `instance_id`!) replay path!
		rec := state.WorktreeRelease{
			WorktreeID:     admitted.LocalWorktreeID,
			OwnerRunID:     admitted.RunID,
			OwnerSessionID: ownerSession,
			LaunchID:       launchID,
			ReceiptID:      receiptID,
			ClaimID:        admitted.ClaimID,
			Generation:     admitted.Generation,
			RuntimeEpoch:   admitted.RuntimeEpoch,
			OSMechanism:    provenMech,
			Pid:            provenPid,
			ProvenAt:       utcNow(),
			TaskID:         admitted.TaskID,
		}
		if rErr := rt.store.RecordWorktreeRelease(ctx, rec); rErr != nil {
			return fmt.Errorf("journal writer worktree stop proof: %w", rErr)
		}
		if _, relErr := releaseWriter(ctx, rt, admitted.LocalWorktreeID, admitted.RunID, ownerSession); relErr != nil {
			return fmt.Errorf("release writer worktree %s (journaled for replay): %w", admitted.LocalWorktreeID, relErr)
		}
	}
	return nil
}

func runAdmittedGddStage(ctx context.Context, rt *daemonRuntime, deps automationDeps, sr control.PendingGddStageRequest, admittedRun *control.AdmittedRun) (retErr error, disposition gddStageDisposition, actionKey string, provenMech string, provenPid int) {
	if sr.BundleRevisionID == nil || strings.TrimSpace(*sr.BundleRevisionID) == "" {
		return errors.New("gdd stage requires non-empty frozen bundle_revision_id"), gddStageFailed, "", "", 0
	}

	workDir := deps.stageWorkDir
	if workDir == "" && sr.WorktreePath != nil {
		workDir = *sr.WorktreePath
	}
	// D2/D7: Control refuses unbound writer admission, so a writer stage without a worktree
	// path is not a product-reachable request. If one reaches the daemon anyway (stale row or
	// hand-built request), fail closed instead of running the writer command in the daemon's
	// own working directory (probe G-CWD).
	if (sr.AccessMode == "writer" || sr.Stage == "implement" || sr.Stage == "simplify") &&
		strings.TrimSpace(workDir) == "" {
		return fmt.Errorf("gdd writer stage %q has no bound worktree path; refusing to run in the daemon working directory", sr.Stage),
			gddStageFailed, "", "", 0
	}
	subjectOID, _ := sr.SeedPayload["subject_commit_oid"].(string)
	baseBranch, _ := sr.SeedPayload["base_branch"].(string)
	if baseBranch == "" {
		baseBranch = "main"
	}

	switch sr.Stage {
	case "implement", "simplify":
		// P1-01: Require and execute the real configured writer stage command under
		// `supervise.Run` and prove its stop via the shared stop proof — NEVER running a
		// fake stop-probe (`true` / `cmd.exe /c exit 0`) or letting simplify succeed with zero work!
		writerCmd := deps.implementCmd
		if sr.Stage == "simplify" {
			writerCmd = deps.simplifyCmd
		}
		// P1: Bind a live Workroom relay for the writer run so `Pause & Take Over` abort
		// commands reach the supervised process tree instead of leaving a hung writer
		// pausing takeover forever. A relay that cannot connect never blocks stage
		// execution; takeover still fences the run and converges once the writer exits.
		writerSink := newWorkroomTimelineSink(io.Discard)
		writerSink.RegisterRunFence(admittedRun.RunID, admittedRun.ClaimID, admittedRun.Generation, admittedRun.RuntimeEpoch)
		stopWriterRelay := func() {}
		if strings.TrimSpace(sr.WorkroomID) != "" {
			if _, _, stopRelay, relayErr := startWorkroomLiveRelay(ctx, rt, sr.WorkroomID, writerSink); relayErr == nil {
				stopWriterRelay = stopRelay
			}
		}
		mech, pid, pErr := runWriterStageTree(ctx, sr.Stage, workDir, writerCmd, writerSink, admittedRun.RunID)
		stopWriterRelay()
		writerSink.UnregisterRunFence(admittedRun.RunID)
		if pErr != nil {
			return pErr, gddStageFailed, "", mech, pid
		} else {
			provenMech, provenPid = mech, pid
		}
		// P1-01: ALWAYS capture the actual post-stop writer output commit OID for BOTH
		// `implement` and `simplify` (NEVER skipping because an input/seed OID was present!).
		// If dirty work exists and consented paths are specified, checkpoint cleanly;
		// otherwise read actual post-stop `git rev-parse HEAD` (requiring clean tree!).
		outputOID, oidErr := captureWriterOutputOID(ctx, deps, sr, workDir)
		if oidErr != nil {
			return oidErr, gddStageFailed, "", provenMech, provenPid
		}
		subjectOID = outputOID
		if err := gdd.ValidateOID(subjectOID); err != nil {
			return fmt.Errorf("stage %s missing valid subject_commit_oid: %w", sr.Stage, err), gddStageFailed, "", provenMech, provenPid
		}
		if err := rt.client.FreezeGddRunSubject(ctx, rt.token, admittedRun.RunID, admittedRun.ClaimID, admittedRun.Generation, admittedRun.RuntimeEpoch, subjectOID); err != nil {
			return err, gddStageFailed, "", provenMech, provenPid
		}
		intent, err := rt.client.CreateGddIntent(ctx, rt.token, control.CreateGddIntentRequest{
			TaskID:            sr.TaskID,
			ModeGeneration:    sr.ModeGeneration,
			Stage:             sr.Stage,
			SubjectCommitOID:  subjectOID,
			ContractRev:       sr.ContractRev,
			CheckPolicySHA256: sr.CheckPolicySHA256,
			BundleRevisionID:  sr.BundleRevisionID,
		})
		if err != nil {
			return err, gddStageFailed, "", provenMech, provenPid
		}
		admittedIntent, err := admitGddIntentWithReconcile(ctx, rt, sr, intent, admittedRun, gddStageBinding{
			SubjectOID:        subjectOID,
			CheckPolicySHA256: sr.CheckPolicySHA256,
			BundleRevisionID:  strings.TrimSpace(*sr.BundleRevisionID),
		})
		if err != nil {
			return err, gddStageFailed, intent.ActionKey, provenMech, provenPid
		}
		receipt := map[string]any{
			"schema_version":     "symmetry.v2.gdd_stage_receipt",
			"action_key":         admittedIntent.ActionKey,
			"task_id":            sr.TaskID,
			"stage":              sr.Stage,
			"subject_commit_oid": subjectOID,
			"state":              gdd.StateSucceeded,
			"remote_receipt": map[string]any{
				"outcome":           "created",
				"passed":            true,
				"verified_head_oid": subjectOID,
			},
		}
		receiptErr, disp := submitDurableStageReceipt(ctx, rt, admittedIntent.ActionKey, receipt, admittedRun)
		return receiptErr, disp, admittedIntent.ActionKey, provenMech, provenPid

	case "review", "gates":
		if err := gdd.ValidateOID(subjectOID); err != nil {
			return fmt.Errorf("stage %s requires frozen subject_commit_oid: %w", sr.Stage, err), gddStageFailed, "", "", 0
		}
		// P1-01: FAIL CLOSED when required stage executor is not configured — NEVER synthesize
		// approved/passed receipts without actually running the reviewer or gate command!
		if sr.Stage == "review" && deps.reviewExec == nil {
			return errors.New("gdd review executor is not configured; refusing to synthesize approval"), gddStageFailed, "", "", 0
		}
		if sr.Stage == "gates" && deps.gateExec == nil {
			return errors.New("gdd gate executor is not configured; refusing to synthesize pass"), gddStageFailed, "", "", 0
		}
		binding := gddStageBinding{
			SubjectOID:        subjectOID,
			CheckPolicySHA256: sr.CheckPolicySHA256,
			BundleRevisionID:  strings.TrimSpace(*sr.BundleRevisionID),
		}
		// P1-01: Bind review/gate execution to the exact frozen check_policy_sha256 and
		// exact verified bundle_revision_id projection BEFORE creating/admitting or running!
		resolvedBinding, verifiedPolicyBytes, err := resolveStageExecBinding(ctx, rt, binding, deps)
		if err != nil {
			return err, gddStageFailed, "", "", 0
		}
		binding = resolvedBinding
		intent, err := rt.client.CreateGddIntent(ctx, rt.token, control.CreateGddIntentRequest{
			TaskID:            sr.TaskID,
			ModeGeneration:    sr.ModeGeneration,
			Stage:             sr.Stage,
			SubjectCommitOID:  subjectOID,
			ContractRev:       sr.ContractRev,
			CheckPolicySHA256: sr.CheckPolicySHA256,
			BundleRevisionID:  sr.BundleRevisionID,
		})
		if err != nil {
			return err, gddStageFailed, "", "", 0
		}
		admittedIntent, err := admitGddIntentWithReconcile(ctx, rt, sr, intent, admittedRun, binding)
		if err != nil {
			return err, gddStageFailed, intent.ActionKey, "", 0
		}
		execErr, disp := executeAdmittedReadOnlyStage(ctx, rt, deps, sr, admittedRun, admittedIntent, workDir, binding, verifiedPolicyBytes)
		return execErr, disp, admittedIntent.ActionKey, "", 0

	case "publish":
		if err := gdd.ValidateOID(subjectOID); err != nil {
			return fmt.Errorf("publish requires frozen subject_commit_oid: %w", err), gddStageFailed, "", "", 0
		}
		dest := buildStageDestination(sr, deps, baseBranch)
		if dest == nil {
			return errors.New("publish destination/provider is not configured"), gddStageFailed, "", "", 0
		}
		intent, err := rt.client.CreateGddIntent(ctx, rt.token, control.CreateGddIntentRequest{
			TaskID:            sr.TaskID,
			ModeGeneration:    sr.ModeGeneration,
			Stage:             "publish",
			SubjectCommitOID:  subjectOID,
			ContractRev:       sr.ContractRev,
			CheckPolicySHA256: sr.CheckPolicySHA256,
			BundleRevisionID:  sr.BundleRevisionID,
			Destination:       dest,
		})
		if err != nil {
			return err, gddStageFailed, "", "", 0
		}
		admittedIntent, err := admitGddIntentWithReconcile(ctx, rt, sr, intent, admittedRun, gddStageBinding{
			SubjectOID:        subjectOID,
			CheckPolicySHA256: sr.CheckPolicySHA256,
			BundleRevisionID:  strings.TrimSpace(*sr.BundleRevisionID),
		})
		if err != nil {
			return err, gddStageFailed, intent.ActionKey, "", 0
		}
		pubReq, provider, ok := buildPublishRequest(ctx, rt, *admittedIntent, workDir, deps)
		if !ok {
			return errors.New("publish destination/provider is not configured"), gddStageFailed, admittedIntent.ActionKey, "", 0
		}
		pub := gdd.Publisher{
			Runner:   deps.runner,
			Provider: provider,
			Journal:  rt.store,
		}
		var res gdd.PublicationResult
		if admittedIntent.AdmissionDisposition == string(gdd.DispositionReplayReadbackOnly) {
			res, _ = pub.Recover(ctx, pubReq)
		} else {
			res, _ = pub.Publish(ctx, pubReq)
		}
		env := res.Envelope(sr.TaskID, admittedIntent.ActionKey, "publish", subjectOID)
		var deferredRun *control.AdmittedRun
		if res.State == gdd.StateSucceeded || res.State == gdd.StateAlreadyIssued {
			deferredRun = admittedRun
		}
		receiptErr, disp := submitDurableStageReceipt(ctx, rt, admittedIntent.ActionKey, env, deferredRun)
		if deferredRun == nil {
			disp = gddStageFailed
		}
		return receiptErr, disp, admittedIntent.ActionKey, "", 0

	default:
		return fmt.Errorf("unsupported gdd stage %q", sr.Stage), gddStageFailed, "", "", 0
	}
}

func buildStageDestination(sr control.PendingGddStageRequest, deps automationDeps, baseBranch string) *control.GddIntentDestination {
	branch := fmt.Sprintf("symmetry/gdd/%s-gen%d", sr.TaskID[:8], sr.ModeGeneration)
	if b, ok := sr.SeedPayload["source_branch"].(string); ok && b != "" {
		branch = b
	}
	provider := deps.providerKind
	scope := deps.providerScope
	if provider == "" {
		if p, ok := sr.SeedPayload["provider"].(string); ok && p != "" {
			provider = gdd.ProviderKind(p)
		}
	}
	if provider == gdd.ProviderGitHub && (scope.Owner == "" || scope.Repo == "") {
		if full, ok := sr.SeedPayload["repository"].(string); ok {
			if owner, repo, cutOK := strings.Cut(full, "/"); cutOK && owner != "" && repo != "" {
				scope.Owner, scope.Repo = owner, repo
			}
		}
	} else if provider == gdd.ProviderAzureDevOps && scope.RepositoryID == "" {
		if id, ok := sr.SeedPayload["repository_id"].(string); ok && id != "" {
			scope.RepositoryID = id
		}
		if org, ok := sr.SeedPayload["organization"].(string); ok && scope.Organization == "" {
			scope.Organization = org
		}
		if proj, ok := sr.SeedPayload["project"].(string); ok && scope.Project == "" {
			scope.Project = proj
		}
	}
	author := deps.expectedAuthor
	if author == "" && deps.isolatedConfig != nil {
		author = deps.isolatedConfig.Principal
	}
	d := &control.GddIntentDestination{
		Provider:       string(provider),
		SourceBranch:   &branch,
		TargetBranch:   &baseBranch,
		ExpectedAuthor: &author,
	}
	if provider == gdd.ProviderGitHub && scope.Owner != "" && scope.Repo != "" {
		repo := scope.Owner + "/" + scope.Repo
		d.Repository = &repo
	} else if provider == gdd.ProviderAzureDevOps && scope.Organization != "" && scope.Project != "" && scope.RepositoryID != "" {
		org := scope.Organization
		proj := scope.Project
		repoID := scope.RepositoryID
		d.Organization = &org
		d.Project = &proj
		d.RepositoryID = &repoID
	} else {
		return nil
	}
	if d.Provider == "" || author == "" {
		return nil
	}
	return d
}

func buildPublishRequest(ctx context.Context, rt *daemonRuntime, intent control.GddIntentProjection, workDir string, deps automationDeps) (gdd.PublicationRequest, gdd.Provider, bool) {
	req, provider, ok := buildReadbackRequest(ctx, rt, intent, deps)
	if !ok {
		return gdd.PublicationRequest{}, nil, false
	}
	req.WorkDir = workDir
	req.AdmissionDisposition = gdd.AdmissionDisposition(intent.AdmissionDisposition)
	if req.AdmissionDisposition == "" {
		req.AdmissionDisposition = gdd.DispositionFresh
	}
	req.Title = fmt.Sprintf("Symmetry GDD task %s", intent.TaskID[:8])
	req.Body = "Automated GDD publication."
	// P1-04: Derive ControlVerifiedCustody strictly from Control's authenticated intent
	// admission attestation bound to `(provider, principal, credential_fingerprint)` and
	// read the isolated token file EXACTLY ONCE into FrozenToken so fingerprint check,
	// REST principal verification, PR creation, and git push all use the exact same bytes!
	if deps.isolatedConfig != nil {
		cfgCopy := *deps.isolatedConfig
		attestedProvider := gdd.ProviderKind(strings.TrimSpace(derefString(intent.IsolatedVCSProvider)))
		attestedPrincipal := strings.TrimSpace(derefString(intent.IsolatedVCSPrincipal))
		attestedFP := strings.TrimSpace(derefString(intent.IsolatedVCSCredentialFingerprint))
		if intent.IsolatedVCSCustodyVerified {
			// Require Control-attested provider, principal, AND non-empty credential fingerprint
			// matching the single frozen token read (fail closed on omitted fingerprint, mismatch,
			// or helper/config-only profiles that cannot bind push + REST to one verified credential!).
			providerMatches := attestedProvider != "" && attestedProvider == req.Provider &&
				(cfgCopy.Provider == "" || cfgCopy.Provider == attestedProvider)
			principalMatches := attestedPrincipal != "" &&
				strings.EqualFold(strings.TrimSpace(cfgCopy.Principal), attestedPrincipal) &&
				strings.EqualFold(strings.TrimSpace(req.ExpectedAuthor), attestedPrincipal)
			frozenTok, tokFP, tokOK := readFrozenIsolatedToken(&cfgCopy)
			fpMatches := attestedFP != "" && tokOK && strings.EqualFold(tokFP, attestedFP)
			httpsRemote := gdd.IsHTTPSRemoteURL(cfgCopy.RemoteURL)
			if providerMatches && principalMatches && fpMatches && httpsRemote {
				cfgCopy.FrozenToken = frozenTok
				cfgCopy.CredentialHelper = ""
				cfgCopy.ControlVerifiedCustody = true
				cfgCopy.AttestedProvider = attestedProvider
				cfgCopy.AttestedPrincipal = attestedPrincipal
				cfgCopy.AttestedFingerprint = attestedFP
			} else {
				cfgCopy.ControlVerifiedCustody = false
			}
		}
		if cfgCopy.Valid() {
			req.CredentialProfile = gdd.CredentialIsolated
			req.IsolatedCredentials = &cfgCopy
			bindFrozenProviderToken(provider, cfgCopy.FrozenToken)
		} else {
			req.CredentialProfile = gdd.CredentialSharedPersonal
		}
	} else {
		req.CredentialProfile = gdd.CredentialSharedPersonal
	}
	if intent.HumanGrant != nil {
		req.HumanGrant = &gdd.HumanConfirmationGrant{
			GrantID:         intent.HumanGrant.GrantID,
			TaskID:          intent.HumanGrant.TaskID,
			ActionKey:       intent.HumanGrant.ActionKey,
			Provider:        gdd.ProviderKind(intent.HumanGrant.Provider),
			DestinationRepo: intent.HumanGrant.DestinationRepo,
			TargetBranch:    intent.HumanGrant.TargetBranch,
			GrantedBy:       intent.HumanGrant.GrantedBy,
		}
	}
	return req, provider, true
}

// pollAndReconcileGddIntents polls Control for fenced Mode 2 intents needing
// readback reconciliation (`dispatch_admitted` / `potentially_issued` / `unknown_needs_readback`) and
// runs readback-only `gdd.Publisher.Recover` when provider coordinates are configured.
func pollAndReconcileGddIntents(ctx context.Context, rt *daemonRuntime, deps automationDeps, limit int) (int, error) {
	if rt == nil || rt.enrollment == nil {
		return 0, errors.New("daemon runtime is not enrolled")
	}
	intents, err := rt.client.ListPendingGddIntents(ctx, rt.token, limit)
	if err != nil {
		return 0, err
	}
	reconciled := 0
	for _, intent := range intents {
		if intent.State != "dispatch_admitted" && intent.State != "potentially_issued" && intent.State != "unknown_needs_readback" {
			continue
		}
		if intent.Stage != "publish" {
			continue
		}
		req, provider, ok := buildReadbackRequest(ctx, rt, intent, deps)
		if !ok {
			continue
		}
		pub := gdd.Publisher{
			Runner:   deps.runner,
			Provider: provider,
			Journal:  rt.store,
		}
		res, _ := pub.Recover(ctx, req)
		env := res.Envelope(intent.TaskID, intent.ActionKey, "publish", intent.SubjectCommitOID)
		if _, err := rt.client.ReconcileGddIntent(ctx, rt.token, intent.ID, env); err == nil {
			reconciled++
		}
	}
	return reconciled, nil
}

// buildReadbackRequest reconstructs the exact destination coordinates and ExpectedAuthor
// from Control's persisted `intent.Destination` OR the daemon's local SQLite journal
// (NEVER relying on an absent RemoteReceipt after a crash!).
func buildReadbackRequest(ctx context.Context, rt *daemonRuntime, intent control.GddIntentProjection, deps automationDeps) (gdd.PublicationRequest, gdd.Provider, bool) {
	var providerName, repo, org, proj, repoID, branch, baseBranch, expectedAuthor string

	if intent.Destination != nil {
		providerName = intent.Destination.Provider
		repo = derefString(intent.Destination.Repository)
		org = derefString(intent.Destination.Organization)
		proj = derefString(intent.Destination.Project)
		repoID = derefString(intent.Destination.RepositoryID)
		branch = derefString(intent.Destination.SourceBranch)
		baseBranch = derefString(intent.Destination.TargetBranch)
		expectedAuthor = derefString(intent.Destination.ExpectedAuthor)
	}

	if rt != nil && rt.store != nil {
		if jDest, err := gdd.JournalDestination(ctx, rt.store, intent.ActionKey); err == nil && jDest != nil {
			if providerName == "" {
				providerName = string(jDest.Provider)
			}
			if repo == "" {
				repo = jDest.Repository
			}
			if org == "" {
				org = jDest.Organization
			}
			if proj == "" {
				proj = jDest.Project
			}
			if repoID == "" {
				repoID = jDest.RepositoryID
			}
			if branch == "" {
				branch = jDest.SourceBranch
			}
			if baseBranch == "" {
				baseBranch = jDest.TargetBranch
			}
			if expectedAuthor == "" {
				expectedAuthor = jDest.ExpectedAuthor
			}
		}
	}

	// P1-05: Require frozen destination coordinates AND expected_author from Control's
	// persisted intent or the local pre-send SQLite journal — NEVER synthesize from current config!
	if providerName == "" || branch == "" || baseBranch == "" || expectedAuthor == "" {
		return gdd.PublicationRequest{}, nil, false
	}

	req := gdd.PublicationRequest{
		TaskID:               intent.TaskID,
		ActionKey:            intent.ActionKey,
		AdmissionDisposition: gdd.DispositionReplayReadbackOnly,
		Branch:               branch,
		BaseBranch:           baseBranch,
		SubjectOID:           intent.SubjectCommitOID,
		ExpectedAuthor:       expectedAuthor,
	}

	switch providerName {
	case "github":
		owner, name, ok := strings.Cut(repo, "/")
		if !ok || owner == "" || name == "" {
			return gdd.PublicationRequest{}, nil, false
		}
		req.Provider = gdd.ProviderGitHub
		req.Scope = gdd.Scope{Owner: owner, Repo: name}
		return req, &gdd.GitHubProvider{
			BaseURL: deps.githubBaseURL,
			Token:   deps.githubToken,
			Client:  deps.httpClient,
		}, true
	case "azure_devops":
		if org == "" || proj == "" || repoID == "" {
			return gdd.PublicationRequest{}, nil, false
		}
		req.Provider = gdd.ProviderAzureDevOps
		req.Scope = gdd.Scope{Organization: org, Project: proj, RepositoryID: repoID}
		return req, &gdd.AzureProvider{
			BaseURL: deps.azureBaseURL,
			Token:   deps.azureToken,
			Client:  deps.httpClient,
		}, true
	default:
		return gdd.PublicationRequest{}, nil, false
	}
}

func derefString(ptr *string) string {
	if ptr == nil {
		return ""
	}
	return *ptr
}

func derefInt(ptr *int) int {
	if ptr == nil {
		return 0
	}
	return *ptr
}
