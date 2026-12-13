package gdd

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const actionMarker = "<!-- symmetry-action-key: %s -->"

// Publisher performs deterministic git push + provider readback publication.
//
// Fresh dispatch and readback-only recovery are strictly separated:
//   - `Publish` persists pre-send phase in Journal BEFORE any `git push` or PR `POST`.
//   - If a prior journal phase exists OR `req.AdmissionDisposition == DispositionReplayReadbackOnly`,
//     `Publish` automatically delegates to readback-only `Recover`, NEVER issuing another push or POST!
//   - `Recover` is strictly read-only: it paginates all-state PR listings, matches marker + repo +
//     ref + author identity, and retains `unknown_needs_readback` when empty, incomplete, or ambiguous.
type Publisher struct {
	Runner   Runner
	Provider Provider
	Journal  EffectJournal
}

// Publish pushes the frozen subject (only on verified fresh admission) and reconciles
// or creates the bound pull request.
func (p Publisher) Publish(ctx context.Context, req PublicationRequest) (PublicationResult, error) {
	if res, ok := validatePublicationInputs(req, p.Provider, p.Runner); !ok {
		return res, nil
	}

	// Readback-only recovery path: NEVER push or POST if disposition is replay_readback_only!
	if req.AdmissionDisposition == DispositionReplayReadbackOnly {
		return p.Recover(ctx, req)
	}
	// P1-05: A durable SQLite EffectJournal is MANDATORY for every fresh send so two
	// callers or a post-crash retry can never issue a second push or PR POST.
	if p.Journal == nil {
		res := result(StateAbortedBeforeSend, req, "aborted_before_send", "fresh publication requires a durable effect journal")
		res.Receipt["aborted_phase"] = "journal_error"
		return res, errors.New("gdd: durable effect journal is required for fresh publication")
	}

	// Credential boundary: require verified isolated automation credentials OR an explicit
	// Control-persisted human confirmation grant bound to exact (task, action, provider, repo, target_branch)
	// AND verify the actual Git transport URL matches the authorized destination (P1-04).
	effectiveRemoteURL, isolatedEnv, isolatedCfg, blocked := resolvePublicationAuth(ctx, p.Runner, req)
	if blocked {
		res := result(StateFailed, req, "human_confirmation_required",
			"publication requires verified isolated automation VCS credentials or a Control-persisted human confirmation grant bound to the exact destination remote URL")
		res.Receipt["aborted_phase"] = "auth_blocked"
		return res, nil
	}
	// P1-04: Freeze the isolated credential ONCE before pre-write principal verification AND
	// before git push, verifying its SHA-256 fingerprint against Control's AttestedFingerprint
	// and binding the EXACT same frozen in-memory token to BOTH the REST provider client AND
	// the git push transport (preventing file-rotation or helper/REST split-brain!).
	if isolatedCfg != nil {
		frozenCfg, fErr := freezeAndBindIsolatedCredential(isolatedCfg, p.Provider)
		if fErr != nil {
			res := result(StateFailed, req, "human_confirmation_required",
				"isolated publication credential could not be frozen and verified against Control attestation")
			res.Receipt["aborted_phase"] = "auth_blocked"
			return res, nil
		}
		isolatedCfg = frozenCfg
	}
	// P1-04: Before claiming fresh send or issuing ANY write (`git push` / `CreatePullRequest`),
	// verify the active provider credential principal matches the attested/expected principal!
	if isolatedCfg != nil {
		if pv, ok := p.Provider.(PrincipalVerifier); ok {
			expectedPrincipal := strings.TrimSpace(isolatedCfg.AttestedPrincipal)
			if expectedPrincipal == "" {
				expectedPrincipal = strings.TrimSpace(isolatedCfg.Principal)
			}
			if err := pv.VerifyActivePrincipal(ctx, req.Scope, expectedPrincipal); err != nil {
				res := result(StateFailed, req, "human_confirmation_required",
					"active VCS provider credential principal does not match Control-attested isolated principal")
				res.Receipt["aborted_phase"] = "auth_blocked"
				return res, nil
			}
		}
	}

	// P1-05: Atomically claim single-winner fresh send AND persist trusted destination
	// coordinates in SQLite BEFORE any `git push` or provider `POST`.
	won, existingPhase, err := claimJournal(ctx, p.Journal, req.ActionKey, "publish", "pushing", StatePotentiallyIssued, "starting git push", req.PersistedDestination())
	if err != nil {
		res := result(StateAbortedBeforeSend, req, "aborted_before_send", "failed to atomically claim pre-send journal")
		res.Receipt["aborted_phase"] = "journal_error"
		return res, err
	}
	if !won && existingPhase != "" {
		return p.Recover(ctx, req)
	}

	sourceRef := "refs/heads/" + req.Branch
	var pushErr error
	if isolatedCfg != nil {
		// P1-04: Push via an isolated bare Git directory using sanitized env, explicit
		// protocol allowlist, rewrite-free config, and pre-push effective URL verification!
		pushErr = runSanitizedBarePush(ctx, p.Runner, req, isolatedEnv, isolatedCfg, effectiveRemoteURL, req.SubjectOID, sourceRef)
	} else {
		// P1-04: Shared personal account with verified human grant ALSO pushes from an
		// isolated bare Git directory (never reading coding `.git/config` `url.*.pushInsteadOf`
		// or hooks!), with protocol allowlist + pre-push resolved effective URL check!
		pushErr = runSanitizedBarePush(ctx, p.Runner, req, SanitizedSharedGitEnv(), nil, effectiveRemoteURL, req.SubjectOID, sourceRef)
	}
	if pushErr != nil {
		// A failed/lost git push ACK may still have landed on the remote — NEVER classify
		// a post-attempt transport error as `aborted_before_send`.
		_ = setJournalPhase(ctx, p.Journal, req.ActionKey, "publish", "push_uncertain", StateUnknownNeedsReadback, pushErr.Error())
		return result(StateUnknownNeedsReadback, req, "transport_failed", "git push outcome is uncertain; readback required"), pushErr
	}

	if err := setJournalPhase(ctx, p.Journal, req.ActionKey, "publish", "pushed", StatePotentiallyIssued, "git push acknowledged"); err != nil {
		return result(StateUnknownNeedsReadback, req, "unverified", "failed to persist pushed journal phase"), err
	}

	listRes, err := p.Provider.ListBySourceRef(ctx, req.Scope, sourceRef)
	if err != nil {
		return result(StateUnknownNeedsReadback, req, "unverified", "PR list readback failed after push"), err
	}
	if !listRes.Complete {
		return result(StateUnknownNeedsReadback, req, "unverified", "PR list readback was incomplete/truncated"), ErrIncompleteReadback
	}

	marker := fmt.Sprintf(actionMarker, req.ActionKey)
	matches := filterMatchingPRs(listRes.Pulls, req, sourceRef, marker)

	switch {
	case len(matches) == 1:
		return p.reconcileFound(ctx, req, matches[0], StateAlreadyIssued, "found")
	case len(matches) > 1:
		return result(StateUnknownNeedsReadback, req, "unverified", "multiple pull requests carry the action marker"), nil
	case len(listRes.Pulls) > 0:
		return result(StateUnknownNeedsReadback, req, "unverified",
			"the source branch already has pull requests without this action marker"), nil
	}

	// Persist pre-POST phase BEFORE invoking CreatePullRequest so a crash/lost ACK
	// forces readback-only recovery on retry.
	if err := setJournalPhase(ctx, p.Journal, req.ActionKey, "publish", "creating", StatePotentiallyIssued, "creating pull request"); err != nil {
		return result(StateUnknownNeedsReadback, req, "unverified", "failed to persist pre-POST journal"), err
	}

	body := marker + "\n\n" + req.Body
	created, err := p.Provider.CreatePullRequest(ctx, req.Scope, CreatePullRequest{
		SourceRef: sourceRef,
		TargetRef: "refs/heads/" + req.BaseBranch,
		Title:     req.Title,
		Body:      body,
	})
	if err != nil {
		// git push has already happened and POST was attempted: NEVER classify as aborted_before_send.
		var statusErr *ProviderStatusError
		if errors.As(err, &statusErr) && statusErr.Status >= 400 && statusErr.Status < 500 {
			_ = setJournalPhase(ctx, p.Journal, req.ActionKey, "publish", "create_rejected", StateFailed, err.Error())
			return result(StateFailed, req, "rejected", "provider rejected PR creation after push"), err
		}
		_ = setJournalPhase(ctx, p.Journal, req.ActionKey, "publish", "create_uncertain", StateUnknownNeedsReadback, err.Error())
		return result(StateUnknownNeedsReadback, req, "transport_failed",
			"PR creation request outcome is unknown; readback required"), err
	}

	// P1-06: Run the EXACT SAME destination/source/base/repo/marker/author identity validation
	// predicate on CREATE as on LIST before calling reconcileFound!
	if !prMatchesRequest(created, req, sourceRef, marker) {
		_ = setJournalPhase(ctx, p.Journal, req.ActionKey, "publish", "create_mismatch", StateFailed, "created PR does not match requested destination/refs/marker/author")
		return result(StateFailed, req, "rejected", "created pull request does not match requested repository, refs, marker, or author"), ErrHeadMismatch
	}

	return p.reconcileFound(ctx, req, created, StateSucceeded, "created")
}

// Recover performs strictly read-only provider reconciliation for a potentially
// issued or replayed publication. It NEVER invokes `git push` or `CreatePullRequest`.
func (p Publisher) Recover(ctx context.Context, req PublicationRequest) (PublicationResult, error) {
	if res, ok := validatePublicationInputs(req, p.Provider, p.Runner); !ok {
		return res, nil
	}
	sourceRef := "refs/heads/" + req.Branch
	listRes, err := p.Provider.ListBySourceRef(ctx, req.Scope, sourceRef)
	if err != nil {
		return result(StateUnknownNeedsReadback, req, "unverified", "PR list readback failed during recovery"), err
	}
	if !listRes.Complete {
		return result(StateUnknownNeedsReadback, req, "unverified", "PR list readback was incomplete during recovery"), ErrIncompleteReadback
	}

	marker := fmt.Sprintf(actionMarker, req.ActionKey)
	matches := filterMatchingPRs(listRes.Pulls, req, sourceRef, marker)
	switch len(matches) {
	case 1:
		return p.reconcileFound(ctx, req, matches[0], StateAlreadyIssued, "found")
	case 0:
		return result(StateUnknownNeedsReadback, req, "unverified",
			"readback found no matching PR; retaining unknown_needs_readback without issuing a new write"), nil
	default:
		return result(StateUnknownNeedsReadback, req, "unverified",
			"readback found multiple matching PRs; retaining unknown_needs_readback"), nil
	}
}

func (p Publisher) reconcileFound(ctx context.Context, req PublicationRequest, pr PullRequest, state, outcome string) (PublicationResult, error) {
	// P1-06: Bind VerifySourceRef to the REQUESTED source/target refs & destination repo
	// (never trusting only two self-consistent provider DTOs for a different branch/repo).
	expectedPR := pr
	expectedPR.SourceRef = "refs/heads/" + req.Branch
	expectedPR.TargetRef = "refs/heads/" + req.BaseBranch
	expectedPR.DestinationRepository = req.DestinationRepo()
	verified, liveOID, err := p.Provider.VerifySourceRef(ctx, req.Scope, expectedPR, req.SubjectOID)
	if err != nil {
		receipt := receiptFor(req, pr, outcome)
		if ValidateOID(liveOID) == nil {
			receipt["head_oid"] = liveOID
		} else {
			delete(receipt, "head_oid")
		}
		receipt["verified_head_oid"] = false
		receipt["verified_source_ref"] = false

		if errors.Is(err, ErrHeadMismatch) {
			receipt["outcome"] = "remote_head_mismatch"
			receipt["detail"] = "live remote source ref does not match frozen subject commit"
			if p.Journal != nil {
				_ = setJournalPhase(ctx, p.Journal, req.ActionKey, "publish", "settled", StateFailed, "remote_head_mismatch")
			}
			return PublicationResult{State: StateFailed, Receipt: receipt}, ErrHeadMismatch
		}
		if errors.Is(err, ErrForkPRUnsupported) {
			receipt["outcome"] = "rejected"
			receipt["detail"] = err.Error()
			return PublicationResult{State: StateFailed, Receipt: receipt}, ErrForkPRUnsupported
		}
		receipt["outcome"] = "unverified"
		receipt["verification"] = "none"
		receipt["detail"] = "live source ref verification failed: " + truncate(err.Error(), 256)
		return PublicationResult{State: StateUnknownNeedsReadback, Receipt: receipt}, err
	}
	if !verified {
		receipt := receiptFor(req, pr, "remote_head_mismatch")
		if ValidateOID(liveOID) == nil {
			receipt["head_oid"] = liveOID
		} else {
			delete(receipt, "head_oid")
		}
		receipt["verified_head_oid"] = false
		receipt["verified_source_ref"] = false
		return PublicationResult{State: StateFailed, Receipt: receipt}, ErrHeadMismatch
	}

	receipt := receiptFor(req, pr, outcome)
	receipt["head_oid"] = liveOID
	if pr.ForkRepositoryID != "" || req.Provider == ProviderAzureDevOps {
		receipt["verified_source_ref"] = true
	} else {
		receipt["verified_head_oid"] = true
	}
	if p.Journal != nil {
		_ = setJournalPhase(ctx, p.Journal, req.ActionKey, "publish", "settled", state, outcome)
	}
	return PublicationResult{State: state, Receipt: receipt}, nil
}

func validatePublicationInputs(req PublicationRequest, provider Provider, runner Runner) (PublicationResult, bool) {
	if err := ValidateActionKey(req.ActionKey); err != nil {
		return result(StateFailed, req, "rejected", "invalid action key"), false
	}
	if err := ValidateOID(req.SubjectOID); err != nil {
		return result(StateFailed, req, "rejected", "invalid subject commit"), false
	}
	if err := ValidateBranch(req.Branch); err != nil {
		return result(StateFailed, req, "rejected", "invalid branch"), false
	}
	if err := ValidateBranch(req.BaseBranch); err != nil {
		return result(StateFailed, req, "rejected", "invalid base branch"), false
	}
	if req.Provider == "" || provider == nil || runner == nil {
		return result(StateFailed, req, "rejected", "publisher is not configured"), false
	}
	return PublicationResult{}, true
}

func resolvePublicationAuth(ctx context.Context, runner Runner, req PublicationRequest) (effectiveRemoteURL string, env []string, isolatedCfg *IsolatedCredentialConfig, blocked bool) {
	if req.CredentialProfile == CredentialIsolated && req.IsolatedCredentials.ValidForWorkDir(req.WorkDir) {
		if req.IsolatedCredentials.AttestedProvider != "" && req.IsolatedCredentials.AttestedProvider != req.Provider {
			return "", nil, nil, true
		}
		if req.IsolatedCredentials.Provider != "" && req.IsolatedCredentials.Provider != req.Provider {
			return "", nil, nil, true
		}
		if strings.TrimSpace(req.ExpectedAuthor) != "" &&
			!strings.EqualFold(strings.TrimSpace(req.IsolatedCredentials.Principal), strings.TrimSpace(req.ExpectedAuthor)) {
			return "", nil, nil, true
		}
		if !RemoteURLMatchesDestination(req.Provider, req.Scope, req.IsolatedCredentials.RemoteURL) {
			return "", nil, nil, true
		}
		return strings.TrimSpace(req.IsolatedCredentials.RemoteURL), SanitizedIsolatedGitEnv(req.IsolatedCredentials), req.IsolatedCredentials, false
	}
	if req.HumanGrant == nil {
		return "", nil, nil, true
	}
	remote := req.Remote
	if remote == "" {
		remote = "origin"
	}
	resolvedURL := resolveRemoteURL(ctx, runner, req.WorkDir, remote)
	if req.HumanGrant.Matches(req, resolvedURL) {
		return resolvedURL, nil, nil, false
	}
	return "", nil, nil, true
}

func resolveRemoteURL(ctx context.Context, runner Runner, workDir, remote string) string {
	trimmed := strings.TrimSpace(remote)
	if strings.Contains(trimmed, "://") || strings.Contains(trimmed, "@") {
		return trimmed
	}
	if runner == nil {
		return ""
	}
	// P1-04: Read the literal configured remote URL (`remote.<name>.url`) rather than
	// `git remote get-url --push` (which applies malicious repo-local `url.*.pushInsteadOf`!),
	// or if a scripted runner returns get-url directly, fall back cleanly.
	if rawOut, err := runner.Run(ctx, workDir, "git", "config", "--get", "remote."+trimmed+".url"); err == nil {
		if val := trimOutput(rawOut); val != "" {
			return val
		}
	}
	out, err := runner.Run(ctx, workDir, "git", "remote", "get-url", "--push", trimmed)
	if err != nil {
		return ""
	}
	return trimOutput(out)
}

// runSanitizedBarePush executes `git push` on BOTH isolated-credential and shared-grant
// paths from a fresh daemon-owned bare Git directory pointing only at the coding repo's
// object store (NEVER reading coding `.git/config`), with:
//   - `GIT_CONFIG_NOSYSTEM=1` and sanitized rewrite-free global config (copying only
//     credential/http/user auth sections if an isolated GitConfigPath exists, stripping
//     all `url.*` / `core.hooksPath` / `core.sshCommand` / `protocol.*` directives!),
//   - explicit `-c core.hooksPath=/dev/null -c protocol.allow=user -c protocol.https.allow=always -c protocol.file.allow=never`,
//   - pre-push `git ls-remote --get-url <remoteURL>` check under that EXACT sanitized config
//     proving the effective push URL equals the authorized destination URL before pushing! (P1-04)
func runSanitizedBarePush(ctx context.Context, runner Runner, req PublicationRequest, baseEnv []string, cfg *IsolatedCredentialConfig, remoteURL, subjectOID, sourceRef string) error {
	envRunner, ok := runner.(EnvRunner)
	if !ok {
		return errors.New("gdd: sanitized publication requires an EnvRunner that enforces sanitized environment")
	}
	isolatedRoot, err := os.MkdirTemp("", "symmetry-isolated-push-")
	if err != nil {
		return fmt.Errorf("gdd: create isolated push dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(isolatedRoot) }()

	gitDir := filepath.Join(isolatedRoot, "repo.git")
	if err := os.MkdirAll(filepath.Join(gitDir, "objects"), 0o700); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(gitDir, "refs", "heads"), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(gitDir, "config"), []byte("[core]\n\trepositoryformatversion = 0\n\tfilemode = false\n\tbare = true\n"), 0o600); err != nil {
		return err
	}

	pushEnv := append([]string{}, baseEnv...)
	tokenAttested := cfg != nil && (strings.TrimSpace(cfg.FrozenToken) != "" || strings.TrimSpace(cfg.AttestedFingerprint) != "")
	if cfg == nil {
		// P2: A shared human-granted push authenticates through the operator's own
		// credential helper. `GIT_CONFIG_GLOBAL` is nulled by `SanitizedSharedGitEnv`, so
		// re-materialize ONLY the helper directives (never includes, rewrites, hooks, or
		// transport overrides) into a fresh allowlisted config before pushing.
		if sharedCfgPath, ok, cfgErr := sharedCredentialHelperConfig(ctx, isolatedRoot); cfgErr != nil {
			return cfgErr
		} else if ok {
			pushEnv = replaceEnvVar(pushEnv, "GIT_CONFIG_GLOBAL", sharedCfgPath)
		}
	}
	if tokenAttested && !IsHTTPSRemoteURL(remoteURL) {
		return fmt.Errorf("gdd: token-attested isolated publication requires an https:// remote URL, got %q", remoteURL)
	}
	// P1-04: Build a FRESH allowlisted temporary Git config file instead of pointing
	// GIT_CONFIG_GLOBAL directly at an arbitrary unscanned/include-capable file.
	// Fail closed if an explicit GitConfigPath cannot be read or contains includes/rewrites!
	hasConfigAuth := false
	if cfg != nil && strings.TrimSpace(cfg.GitConfigPath) != "" {
		allowlistedPath, cfgAuth, cErr := buildAllowlistedGitConfig(isolatedRoot, cfg.GitConfigPath, tokenAttested)
		if cErr != nil {
			return cErr
		}
		hasConfigAuth = cfgAuth
		pushEnv = replaceEnvVar(pushEnv, "GIT_CONFIG_GLOBAL", allowlistedPath)
	}

	pushEnv = append(pushEnv, "GIT_DIR="+gitDir)
	if objDir := resolveGitObjectsDir(req.WorkDir); objDir != "" {
		pushEnv = append(pushEnv, "GIT_ALTERNATE_OBJECT_DIRECTORIES="+objDir)
	}

	sshAllow := "always"
	if tokenAttested {
		sshAllow = "never"
	}
	commonArgs := []string{
		"-c", "core.hooksPath=" + nullHooksPath(),
		"-c", "protocol.allow=user",
		"-c", "protocol.https.allow=always",
		"-c", "protocol.ssh.allow=" + sshAllow,
		"-c", "protocol.file.allow=never",
		"-c", "http.followRedirects=false",
	}
	if cfg != nil {
		// P1-04: Wire the verified isolated auth mechanism directly into git push:
		//  1. FrozenToken (captured ONCE from TokenFilePath and verified against Control
		//     fingerprint + REST principal check) ALWAYS takes precedence over any
		//     credential.helper, forbids SSH (`protocol.ssh.allow=never`), resets ambient
		//     helpers with `-c credential.helper=`, and injects the ONLY `http.extraHeader`.
		//  2. Explicit CredentialHelper resets ambient helpers and pins cfg.CredentialHelper.
		//  3. Config-only isolated profile preserves its allowlisted `credential.helper`
		//     from `allowlisted.gitconfig`.
		frozenTok := strings.TrimSpace(cfg.FrozenToken)
		helper := strings.TrimSpace(cfg.CredentialHelper)
		switch {
		case frozenTok != "":
			commonArgs = append(commonArgs, "-c", "credential.helper=")
			// Bind exact frozen token into an isolated auth header in GIT_CONFIG_COUNT env (never in argv).
			authHeader := isolatedGitAuthHeader(req.Provider, frozenTok)
			pushEnv = append(pushEnv,
				"GIT_CONFIG_COUNT=1",
				"GIT_CONFIG_KEY_0=http.extraHeader",
				"GIT_CONFIG_VALUE_0="+authHeader,
			)
		case helper != "":
			commonArgs = append(commonArgs, "-c", "credential.helper=", "-c", "credential.helper="+helper)
		case hasConfigAuth:
			// Preserve the allowlisted credential.helper from allowlisted.gitconfig!
		default:
			return errors.New("gdd: isolated publication has no verified push authentication mechanism")
		}
	}

	// P1-04: Verify effective resolved push URL under this EXACT sanitized config BEFORE pushing!
	verifyArgs := append(append([]string{}, commonArgs...), "ls-remote", "--get-url", remoteURL)
	resolvedOut, err := envRunner.RunWithEnv(ctx, isolatedRoot, pushEnv, nil, "git", verifyArgs...)
	if err != nil {
		return fmt.Errorf("gdd: verify effective push url: %w", err)
	}
	effectiveURL := trimOutput(resolvedOut)
	if effectiveURL == "" {
		return fmt.Errorf("gdd: git ls-remote --get-url returned empty effective push url for %q", remoteURL)
	}
	if effectiveURL != strings.TrimSpace(remoteURL) || !RemoteURLMatchesDestination(req.Provider, req.Scope, effectiveURL) {
		return fmt.Errorf("gdd: resolved effective push url %q does not match authorized destination %q", effectiveURL, remoteURL)
	}

	pushArgs := append(append([]string{}, commonArgs...), "push", remoteURL, subjectOID+":"+sourceRef)
	_, err = envRunner.RunWithEnv(ctx, isolatedRoot, pushEnv, nil, "git", pushArgs...)
	return err
}

// sharedCredentialHelperConfig materializes the operator's own `credential.*.helper`
// directives into a fresh allowlisted config so a shared human-granted HTTPS push can
// authenticate, while still refusing includes, URL rewrites, hooks, and transport
// overrides. Returns ok=false when the ambient config declares no helper at all.
func sharedCredentialHelperConfig(ctx context.Context, isolatedRoot string) (string, bool, error) {
	discover := ExecRunner{}
	helperKeys := make([]string, 0, 4)
	helperValues := make([]string, 0, 4)
	for _, scope := range []string{"--system", "--global"} {
		out, err := discover.Run(ctx, isolatedRoot, "git", "config", scope, "--get-regexp", `^credential\..*\.?helper$`)
		if err != nil {
			// A missing system/global config is not an authentication failure.
			continue
		}
		for _, line := range strings.Split(string(out), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			key, value, ok := strings.Cut(line, " ")
			if !ok {
				continue
			}
			key = strings.ToLower(strings.TrimSpace(key))
			value = strings.TrimSpace(value)
			if value == "" || key != "credential.helper" && !strings.HasSuffix(key, ".helper") {
				continue
			}
			helperKeys = append(helperKeys, key)
			helperValues = append(helperValues, value)
		}
	}
	if len(helperKeys) == 0 {
		return "", false, nil
	}
	configPath := filepath.Join(isolatedRoot, "shared-credential.gitconfig")
	if err := os.WriteFile(configPath, []byte{}, 0o600); err != nil {
		return "", false, fmt.Errorf("gdd: create shared credential config: %w", err)
	}
	for i, key := range helperKeys {
		if _, err := discover.Run(ctx, isolatedRoot, "git", "config", "--file", configPath, "--add", key, helperValues[i]); err != nil {
			return "", false, fmt.Errorf("gdd: materialize shared credential helper: %w", err)
		}
	}
	return configPath, true, nil
}

// buildAllowlistedGitConfig reads the configured isolated Git config file (failing closed
// if unreadable!), rejects `[include]`/`[includeIf]` and all rewrite/hook/transport sections,
// and writes a FRESH minimal allowlisted config containing ONLY safe non-auth directives
// (`[user]`, `[http]` TLS keys `sslCAInfo`/`sslVerify`, and `[credential]` ONLY when
// `stripAuth` is false). NEVER copies `http.extraHeader` (or any `http.*.extraHeader`) so
// token-attested pushes send EXACTLY ONE Authorization header (P1-04).
func buildAllowlistedGitConfig(isolatedRoot, sourcePath string, stripAuth bool) (string, bool, error) {
	raw, err := os.ReadFile(sourcePath)
	if err != nil {
		return "", false, fmt.Errorf("gdd: read isolated git config %q: %w", sourcePath, err)
	}
	var out strings.Builder
	currentSection := ""
	sectionAllowed := false
	hasAuth := false
	for _, rawLine := range strings.Split(string(raw), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		lower := strings.ToLower(line)
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			inner := strings.TrimSpace(line[1 : len(line)-1])
			innerLower := strings.ToLower(inner)
			secName := innerLower
			if sp := strings.IndexAny(innerLower, " \t\""); sp > 0 {
				secName = innerLower[:sp]
			}
			switch secName {
			case "include", "includeif", "url", "protocol", "core":
				return "", false, fmt.Errorf("gdd: isolated git config contains prohibited section [%s]", inner)
			case "user", "http":
				currentSection = secName
				sectionAllowed = true
				out.WriteString(line)
				out.WriteByte('\n')
			case "credential":
				if stripAuth {
					currentSection = secName
					sectionAllowed = false
					continue
				}
				currentSection = secName
				sectionAllowed = true
				out.WriteString(line)
				out.WriteByte('\n')
			default:
				currentSection = secName
				sectionAllowed = false
			}
			continue
		}
		if !sectionAllowed {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			return "", false, fmt.Errorf("gdd: malformed directive in isolated git config section [%s]", currentSection)
		}
		keyLower := strings.ToLower(strings.TrimSpace(key))
		valTrim := strings.TrimSpace(val)
		valLower := strings.ToLower(valTrim)
		if strings.Contains(valLower, "insteadof") || strings.Contains(valLower, "ext::") ||
			strings.Contains(lower, "hookspath") || strings.Contains(lower, "sshcommand") {
			return "", false, fmt.Errorf("gdd: isolated git config contains prohibited directive %q", keyLower)
		}
		allowedKey := false
		switch currentSection {
		case "user":
			allowedKey = keyLower == "name" || keyLower == "email"
		case "credential":
			allowedKey = keyLower == "helper" || keyLower == "username" || keyLower == "usehttppath"
			if keyLower == "helper" && valTrim != "" {
				hasAuth = true
			}
		case "http":
			// P1-04: NEVER copy `http.extraHeader` (or `http.*.extraHeader`) from GitConfigPath
			// into the sanitized push config so Git cannot emit a second Authorization header!
			if keyLower == "extraheader" {
				continue
			}
			allowedKey = keyLower == "sslcainfo" || keyLower == "sslverify"
		}
		if !allowedKey {
			return "", false, fmt.Errorf("gdd: isolated git config key %s.%s is not allowlisted", currentSection, keyLower)
		}
		out.WriteString("\t")
		out.WriteString(strings.TrimSpace(key))
		out.WriteString(" = ")
		out.WriteString(valTrim)
		out.WriteByte('\n')
	}
	dst := filepath.Join(isolatedRoot, "allowlisted.gitconfig")
	if err := os.WriteFile(dst, []byte(out.String()), 0o600); err != nil {
		return "", false, fmt.Errorf("gdd: write allowlisted git config: %w", err)
	}
	return dst, hasAuth, nil
}

func isolatedGitAuthHeader(provider ProviderKind, token string) string {
	if provider == ProviderAzureDevOps {
		return "AUTHORIZATION: Basic " + base64.StdEncoding.EncodeToString([]byte(":"+token))
	}
	return "AUTHORIZATION: basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token))
}

// freezeAndBindIsolatedCredential captures the isolated token material ONCE into memory
// (if not already frozen by buildPublishRequest), verifies its SHA-256 fingerprint against
// Control's AttestedFingerprint when set, and binds that EXACT frozen token onto the REST
// provider client so pre-write principal verification, git push, and PR creation all execute
// with one identical credential (P1-04).
func freezeAndBindIsolatedCredential(cfg *IsolatedCredentialConfig, provider Provider) (*IsolatedCredentialConfig, error) {
	if cfg == nil {
		return nil, nil
	}
	frozen := *cfg
	tok := strings.TrimSpace(frozen.FrozenToken)
	if tok == "" && strings.TrimSpace(frozen.TokenFilePath) != "" {
		raw, err := os.ReadFile(strings.TrimSpace(frozen.TokenFilePath))
		if err != nil {
			return nil, fmt.Errorf("gdd: read isolated token file: %w", err)
		}
		tok = strings.TrimSpace(string(raw))
		if tok == "" {
			return nil, errors.New("gdd: isolated token file is empty")
		}
		frozen.FrozenToken = tok
	}
	if attFP := strings.TrimSpace(frozen.AttestedFingerprint); attFP != "" {
		if tok == "" {
			return nil, errors.New("gdd: attested credential fingerprint requires a frozen token")
		}
		sum := sha256.Sum256([]byte(tok))
		if !strings.EqualFold(hex.EncodeToString(sum[:]), attFP) {
			return nil, errors.New("gdd: frozen isolated token fingerprint does not match Control attestation")
		}
	}
	if tok != "" {
		if !IsHTTPSRemoteURL(frozen.RemoteURL) {
			return nil, errors.New("gdd: token-attested isolated publication requires an https:// remote URL")
		}
		// Never let a credential.helper override the verified frozen token!
		frozen.CredentialHelper = ""
		switch p := provider.(type) {
		case *GitHubProvider:
			p.Token = tok
			p.VerifyPrincipal = true
		case *AzureProvider:
			p.Token = tok
			p.VerifyPrincipal = true
		}
	} else if strings.TrimSpace(frozen.CredentialHelper) != "" || strings.TrimSpace(frozen.GitConfigPath) != "" {
		// Helper/config-only isolated profile without a frozen token cannot bind both
		// REST principal verification and Git push transport to one attested credential;
		// fail closed if VerifyPrincipal is enabled without a frozen token.
		switch p := provider.(type) {
		case *GitHubProvider:
			if p.VerifyPrincipal {
				return nil, errors.New("gdd: helper/config-only profile cannot prove REST and git push use one identical credential")
			}
		case *AzureProvider:
			if p.VerifyPrincipal {
				return nil, errors.New("gdd: helper/config-only profile cannot prove REST and git push use one identical credential")
			}
		}
	}
	return &frozen, nil
}

func replaceEnvVar(env []string, key, value string) []string {
	prefix := strings.ToUpper(key) + "="
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if strings.HasPrefix(strings.ToUpper(kv), prefix) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, key+"="+value)
}

func resolveGitObjectsDir(workDir string) string {
	if strings.TrimSpace(workDir) == "" {
		return ""
	}
	dotGit := filepath.Join(workDir, ".git")
	info, err := os.Stat(dotGit)
	if err != nil {
		return ""
	}
	if info.IsDir() {
		objDir := filepath.Join(dotGit, "objects")
		if st, err := os.Stat(objDir); err == nil && st.IsDir() {
			return objDir
		}
		return ""
	}
	// Linked worktree `.git` file: `gitdir: <path>` -> commondir -> objects
	raw, err := os.ReadFile(dotGit)
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(string(raw))
	if !strings.HasPrefix(line, "gitdir:") {
		return ""
	}
	gd := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
	if !filepath.IsAbs(gd) {
		gd = filepath.Join(workDir, gd)
	}
	if commonRaw, err := os.ReadFile(filepath.Join(gd, "commondir")); err == nil {
		cd := strings.TrimSpace(string(commonRaw))
		if !filepath.IsAbs(cd) {
			cd = filepath.Join(gd, cd)
		}
		objDir := filepath.Join(cd, "objects")
		if st, err := os.Stat(objDir); err == nil && st.IsDir() {
			return objDir
		}
	}
	objDir := filepath.Join(gd, "objects")
	if st, err := os.Stat(objDir); err == nil && st.IsDir() {
		return objDir
	}
	return ""
}

func nullHooksPath() string {
	// Git accepts `/dev/null` on all platforms (including Git for Windows) to disable hooks.
	return "/dev/null"
}

func runGit(ctx context.Context, runner Runner, dir string, env []string, args ...string) error {
	if env != nil {
		if envRunner, ok := runner.(EnvRunner); ok {
			_, err := envRunner.RunWithEnv(ctx, dir, env, nil, "git", args...)
			return err
		}
		return errors.New("gdd: isolated publication requires an EnvRunner that enforces sanitized environment")
	}
	_, err := runner.Run(ctx, dir, "git", args...)
	return err
}

func filterMatchingPRs(pulls []PullRequest, req PublicationRequest, sourceRef, marker string) []PullRequest {
	var matched []PullRequest
	for _, pr := range pulls {
		if prMatchesRequest(pr, req, sourceRef, marker) {
			matched = append(matched, pr)
		}
	}
	return matched
}

// prMatchesRequest enforces unconditional identity binding across BOTH LIST and CREATE:
// marker, exact requested source/target refs, exact destination & source repo, and author!
func prMatchesRequest(pr PullRequest, req PublicationRequest, sourceRef, marker string) bool {
	expectedTarget := "refs/heads/" + req.BaseBranch
	if !strings.Contains(pr.Body, marker) {
		return false
	}
	if pr.SourceRef != sourceRef || pr.TargetRef != expectedTarget {
		return false
	}
	switch req.Provider {
	case ProviderGitHub:
		expectedRepo := req.Scope.Owner + "/" + req.Scope.Repo
		if expectedRepo == "/" || pr.DestinationRepository == "" || pr.SourceRepository == "" {
			return false
		}
		if !strings.EqualFold(pr.DestinationRepository, expectedRepo) || !strings.EqualFold(pr.SourceRepository, expectedRepo) {
			return false
		}
	case ProviderAzureDevOps:
		if req.Scope.RepositoryID == "" || pr.DestinationRepository == "" {
			return false
		}
		if !strings.EqualFold(pr.DestinationRepository, req.Scope.RepositoryID) {
			return false
		}
	}
	// P1-05 & P1-07: Require unconditional stable author identity match (`Author` or `AuthorID`,
	// NEVER displayName) during reconciliation!
	if _, matched := canonicalMatchedActor(pr, req.ExpectedAuthor); !matched {
		return false
	}
	return true
}

// canonicalMatchedActor matches pr's stable identity (`Author` or `AuthorID`, NEVER
// displayName) against the frozen expectedAuthor grant and returns the exact canonical
// matched actor string so Azure create (`uniqueName` + `id`) and list (`id` only) emit
// identical canonical actor receipts (P1-05).
func canonicalMatchedActor(pr PullRequest, expectedAuthor string) (string, bool) {
	want := strings.TrimSpace(expectedAuthor)
	if want == "" {
		return "", false
	}
	if id := strings.TrimSpace(pr.AuthorID); id != "" && strings.EqualFold(id, want) {
		return id, true
	}
	if author := strings.TrimSpace(pr.Author); author != "" && strings.EqualFold(author, want) {
		return author, true
	}
	return "", false
}

func result(state string, req PublicationRequest, outcome, detail string) PublicationResult {
	return PublicationResult{
		State: state,
		Receipt: map[string]any{
			"provider":     string(req.Provider),
			"outcome":      outcome,
			"source_ref":   "refs/heads/" + req.Branch,
			"base_ref":     "refs/heads/" + req.BaseBranch,
			"verification": "none",
			"detail":       detail,
		},
	}
}

func receiptFor(req PublicationRequest, pr PullRequest, outcome string) map[string]any {
	receipt := map[string]any{
		"provider":                  string(req.Provider),
		"outcome":                   outcome,
		"pr_number":                 pr.Number,
		"pr_state":                  normalizePRState(pr.State),
		"source_ref":                pr.SourceRef,
		"base_ref":                  pr.TargetRef,
		"verification":              "head_ref_oid",
		"fork_source_repository_id": nil,
	}
	if ValidateOID(pr.HeadOID) == nil {
		receipt["head_oid"] = pr.HeadOID
	}
	// P1-05: Emit the canonical matched actor against frozen ExpectedAuthor so Azure
	// create (returning both uniqueName and id) and readback (returning id) converge
	// to the EXACT same actor string!
	if matchedActor, ok := canonicalMatchedActor(pr, req.ExpectedAuthor); ok {
		receipt["actor"] = matchedActor
	} else if pr.Author != "" {
		receipt["actor"] = pr.Author
	}
	if pr.ForkRepositoryID != "" {
		receipt["fork_source_repository_id"] = pr.ForkRepositoryID
		receipt["verification"] = "fork_source_ref"
	}
	return receipt
}

func normalizePRState(state string) string {
	switch strings.ToLower(state) {
	case "open", "active":
		return "open"
	case "closed":
		return "closed"
	case "completed", "merged":
		return "merged"
	case "abandoned":
		return "abandoned"
	default:
		return "closed"
	}
}
