// Package gdd implements the daemon half of the GDD autonomous pipeline and the
// externally isolated PR review poster: consented checkpoint adoption, read-only
// disposable subject checkouts, deterministic publication with live source-ref
// readback, and commit-bound review submission.
package gdd

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/state"
)

// Provider names match the v2 control contract enum.
type ProviderKind string

const (
	ProviderGitHub      ProviderKind = "github"
	ProviderAzureDevOps ProviderKind = "azure_devops"
)

// Publication states match symmetry.v2.gdd_publication_result.
const (
	StateSucceeded            = "succeeded"
	StateAlreadyIssued        = "already_issued"
	StatePotentiallyIssued    = "potentially_issued"
	StateAbortedBeforeSend    = "aborted_before_send"
	StateFailed               = "failed"
	StateUnknownNeedsReadback = "unknown_needs_readback"
)

// AdmissionDisposition distinguishes fresh write permission from readback-only recovery.
type AdmissionDisposition string

const (
	DispositionFresh              AdmissionDisposition = "fresh"
	DispositionReplayReadbackOnly AdmissionDisposition = "replay_readback_only"
)

// CredentialProfile distinguishes dedicated isolated publication credentials from a
// shared personal OS account that ordinary coding turns can already push with.
type CredentialProfile string

const (
	CredentialIsolated       CredentialProfile = "isolated"
	CredentialSharedPersonal CredentialProfile = "shared_personal"
)

// IsolatedCredentialConfig carries operator-configured isolated VCS credentials
// derived from authenticated automation enrollment. It is unreachable by coding
// turns and replaces ambient daemon credentials/helpers during push.
type IsolatedCredentialConfig struct {
	EnrolledAutomationInstance bool
	// ControlVerifiedCustody MUST be attested by Control/operator enrollment (NEVER a
	// self-asserted local string!) before isolated publication may bypass human confirmation (P1-04).
	ControlVerifiedCustody bool
	// AttestedProvider, AttestedPrincipal, and AttestedFingerprint bind Control's
	// custody grant to ONE exact provider, principal, and optional credential fingerprint.
	AttestedProvider    ProviderKind
	AttestedPrincipal   string
	AttestedFingerprint string
	Provider            ProviderKind
	Principal           string
	RemoteURL           string
	GitConfigPath       string
	CredentialHelper    string
	// TokenFilePath optionally pins an isolated bearer/PAT token file outside the coding
	// checkout whose token is read in-memory and wired directly into push auth (`http.extraHeader`),
	// NEVER leaving ambient Git credentials reachable (P1-04).
	TokenFilePath string
	// FrozenToken holds the single in-memory token snapshot read ONCE at publication start
	// and verified against AttestedFingerprint so BOTH the REST principal check AND the
	// subsequent `git push` use the EXACT same immutable credential bytes (P1-04).
	FrozenToken string
	ExtraEnv    []string
}

// Valid reports whether this credential config represents a verified isolated
// automation VCS principal rather than ambient shared personal credentials.
func (c *IsolatedCredentialConfig) Valid() bool {
	if c == nil || !c.EnrolledAutomationInstance || !c.ControlVerifiedCustody {
		return false
	}
	if strings.TrimSpace(c.Principal) == "" || strings.TrimSpace(c.RemoteURL) == "" {
		return false
	}
	// P1-04: When Control attests a bound principal/provider, enforce exact match!
	if strings.TrimSpace(c.AttestedPrincipal) != "" &&
		!strings.EqualFold(strings.TrimSpace(c.Principal), strings.TrimSpace(c.AttestedPrincipal)) {
		return false
	}
	if c.AttestedProvider != "" && c.Provider != "" && c.Provider != c.AttestedProvider {
		return false
	}
	// P1-04: Token-attested isolated publication (FrozenToken, TokenFilePath, or
	// Control AttestedFingerprint) MUST use an https:// remote URL — SSH remotes
	// cannot bind transport authentication to the attested HTTPS token!
	if (strings.TrimSpace(c.FrozenToken) != "" || strings.TrimSpace(c.TokenFilePath) != "" ||
		strings.TrimSpace(c.AttestedFingerprint) != "") && !IsHTTPSRemoteURL(c.RemoteURL) {
		return false
	}
	// P1-04: Require an explicit isolated push authentication mechanism (allowlisted
	// GitConfigPath with credential.helper, explicit CredentialHelper,
	// or FrozenToken/readable TokenFilePath wired into push auth) AND ControlVerifiedCustody!
	if strings.TrimSpace(c.FrozenToken) == "" && strings.TrimSpace(c.GitConfigPath) == "" &&
		strings.TrimSpace(c.CredentialHelper) == "" && strings.TrimSpace(c.TokenFilePath) == "" {
		return false
	}
	return true
}

// ValidForWorkDir verifies Valid() AND ensures any configured isolated GitConfigPath or
// CredentialHelper or TokenFilePath is strictly outside the coding checkout workDir,
// exists when a file path is given, is non-world-writable (POSIX), and is not a symlink
// escaping back into workDir (P1-04).
func (c *IsolatedCredentialConfig) ValidForWorkDir(workDir string) bool {
	if !c.Valid() {
		return false
	}
	var absWork string
	if strings.TrimSpace(workDir) != "" {
		var err error
		absWork, err = filepath.Abs(workDir)
		if err != nil {
			return false
		}
		if resolved, rErr := filepath.EvalSymlinks(absWork); rErr == nil {
			absWork = resolved
		}
	}
	for _, candidate := range []string{
		strings.TrimSpace(c.GitConfigPath),
		strings.TrimSpace(c.CredentialHelper),
		strings.TrimSpace(c.TokenFilePath),
	} {
		if candidate == "" {
			continue
		}
		// Ignore non-path credential helper expressions (e.g., "store --file=...").
		if !filepath.IsAbs(candidate) && !strings.ContainsAny(candidate, `/\`) {
			continue
		}
		absCand, cErr := filepath.Abs(candidate)
		if cErr != nil {
			return false
		}
		if resolved, rErr := filepath.EvalSymlinks(absCand); rErr == nil {
			absCand = resolved
		}
		if absWork != "" {
			if rel, rErr := filepath.Rel(absWork, absCand); rErr == nil &&
				(rel == "." || (!strings.HasPrefix(rel, "..") && rel != "..")) {
				return false
			}
		}
		// P1-04: On POSIX, fail closed if an existing custody file is group/world-writable.
		if !isWindows() {
			if info, stErr := os.Stat(absCand); stErr == nil && info.Mode().Perm()&0o022 != 0 {
				return false
			}
		}
	}
	// If a TokenFilePath is explicitly configured, verify it exists and is readable.
	if tf := strings.TrimSpace(c.TokenFilePath); tf != "" && strings.TrimSpace(c.FrozenToken) == "" {
		info, err := os.Stat(tf)
		if err != nil || info.IsDir() {
			return false
		}
		raw, rErr := os.ReadFile(tf)
		if rErr != nil || strings.TrimSpace(string(raw)) == "" {
			return false
		}
	}
	// P1-04: When only GitConfigPath is given (no FrozenToken, CredentialHelper, or TokenFilePath),
	// verify the allowlisted config actually defines an explicit credential helper or
	// http.extraHeader auth mechanism rather than bare [user] identity!
	if strings.TrimSpace(c.FrozenToken) == "" && strings.TrimSpace(c.CredentialHelper) == "" && strings.TrimSpace(c.TokenFilePath) == "" {
		if !gitConfigHasExplicitAuth(c.GitConfigPath) {
			return false
		}
	}
	return true
}

func gitConfigHasExplicitAuth(path string) bool {
	raw, err := os.ReadFile(strings.TrimSpace(path))
	if err != nil {
		return false
	}
	section := ""
	for _, rawLine := range strings.Split(string(raw), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			inner := strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			if sp := strings.IndexAny(inner, " \t\""); sp > 0 {
				section = inner[:sp]
			} else {
				section = inner
			}
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k := strings.ToLower(strings.TrimSpace(key))
		v := strings.TrimSpace(val)
		if v == "" {
			continue
		}
		if section == "credential" && k == "helper" {
			return true
		}
	}
	return false
}

// IsHTTPSRemoteURL reports whether raw is a valid https:// Git remote URL (P1-04).
func IsHTTPSRemoteURL(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if !strings.Contains(trimmed, "://") {
		return false
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return false
	}
	return strings.EqualFold(parsed.Scheme, "https") && parsed.Hostname() != ""
}

// HumanConfirmationGrant binds one explicit human approval persisted on Control
// to the exact reviewed task, action, provider, destination repository, and target branch.
type HumanConfirmationGrant struct {
	GrantID         string
	TaskID          string
	ActionKey       string
	Provider        ProviderKind
	DestinationRepo string
	TargetBranch    string
	GrantedBy       string
}

// Matches reports whether grant authorizes this exact publication request.
// effectiveRemoteURL MUST be the resolved remote URL (never just a bare alias like "origin"),
// verified against (g.Provider, g.DestinationRepo) so a hijacked remote URL cannot bypass the grant (P1-04).
func (g *HumanConfirmationGrant) Matches(req PublicationRequest, effectiveRemoteURL string) bool {
	if g == nil || strings.TrimSpace(g.GrantID) == "" || strings.TrimSpace(g.GrantedBy) == "" {
		return false
	}
	if !RemoteURLMatchesDestination(req.Provider, req.Scope, effectiveRemoteURL) {
		return false
	}
	expectedRepo := req.DestinationRepo()
	return g.TaskID == req.TaskID &&
		g.ActionKey == req.ActionKey &&
		g.Provider == req.Provider &&
		strings.EqualFold(strings.TrimSpace(g.DestinationRepo), expectedRepo) &&
		g.TargetBranch == req.BaseBranch
}

// RemoteURLMatchesDestination reports whether remoteURL targets the exact authorized
// provider host and repository in scope (P1-04). Accepts canonical HTTPS or SSH URLs
// for GitHub (`github.com/<owner>/<repo>[.git]`) and Azure DevOps
// (`dev.azure.com/<org>/<project>/_git/<repo>` or `<org>.visualstudio.com/<project>/_git/<repo>`).
func RemoteURLMatchesDestination(provider ProviderKind, scope Scope, remoteURL string) bool {
	raw := strings.TrimSpace(remoteURL)
	if raw == "" {
		return false
	}
	host, path, ok := parseGitRemoteHostAndPath(raw)
	if !ok || host == "" || path == "" {
		return false
	}
	host = strings.ToLower(host)
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")

	switch provider {
	case ProviderGitHub:
		if scope.Owner == "" || scope.Repo == "" {
			return false
		}
		if host != "github.com" {
			return false
		}
		return strings.EqualFold(path, scope.Owner+"/"+scope.Repo)

	case ProviderAzureDevOps:
		if scope.Organization == "" || scope.Project == "" || scope.RepositoryID == "" {
			return false
		}
		org := strings.ToLower(scope.Organization)
		proj := strings.ToLower(scope.Project)
		repo := strings.ToLower(scope.RepositoryID)
		lowerPath := strings.ToLower(path)
		switch {
		case host == "dev.azure.com" || host == "ssh.dev.azure.com":
			// https://dev.azure.com/<org>/<proj>/_git/<repo> OR ssh://git@ssh.dev.azure.com/v3/<org>/<proj>/<repo>
			return lowerPath == org+"/"+proj+"/_git/"+repo || lowerPath == "v3/"+org+"/"+proj+"/"+repo
		case host == org+".visualstudio.com":
			return lowerPath == proj+"/_git/"+repo || lowerPath == "defaultcollection/"+proj+"/_git/"+repo
		default:
			return false
		}
	default:
		return false
	}
}

func parseGitRemoteHostAndPath(raw string) (string, string, bool) {
	// SCP-like SSH syntax: git@github.com:owner/repo.git
	if !strings.Contains(raw, "://") {
		at := strings.IndexByte(raw, '@')
		colon := strings.IndexByte(raw, ':')
		if at > 0 && colon > at+1 {
			return raw[at+1 : colon], raw[colon+1:], true
		}
		return "", "", false
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", "", false
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "https" && scheme != "ssh" {
		return "", "", false
	}
	return parsed.Hostname(), parsed.Path, true
}

var (
	// ErrForkPRUnsupported rejects managed publication of a fork PR when the caller
	// requires same-repository PRs.
	ErrForkPRUnsupported = errors.New("gdd: fork pull request is not supported for managed publication")
	// ErrHeadMismatch reports a live remote source ref that differs from the subject.
	ErrHeadMismatch = errors.New("gdd: live remote source ref does not match subject commit")
	// ErrBranchExists rejects overwriting a pre-existing task branch during checkpoint.
	ErrBranchExists = errors.New("gdd: checkpoint target branch already exists")
	// ErrIncompleteReadback reports a truncated/incomplete provider listing.
	ErrIncompleteReadback = errors.New("gdd: provider listing was incomplete")
)

var (
	oidPattern       = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
	actionKeyPattern = regexp.MustCompile(`^[A-Za-z0-9:_-]{8,256}$`)
	branchPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,254}$`)
	runIDPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	unsafeBranch     = regexp.MustCompile(`\.\.|@\{|//`)
)

// ValidateOID rejects empty or non-hex commit object ids.
func ValidateOID(oid string) error {
	if !oidPattern.MatchString(oid) {
		return errors.New("gdd: invalid commit object id")
	}
	return nil
}

// ValidateActionKey rejects keys that cannot be embedded in a PR marker.
func ValidateActionKey(key string) error {
	if !actionKeyPattern.MatchString(key) {
		return errors.New("gdd: invalid action key")
	}
	return nil
}

// ValidateBranch rejects branch names that could escape the ref namespace.
func ValidateBranch(branch string) error {
	if !branchPattern.MatchString(branch) || unsafeBranch.MatchString(branch) ||
		strings.HasSuffix(branch, "/") || strings.HasSuffix(branch, ".") || strings.HasSuffix(branch, ".lock") {
		return errors.New("gdd: invalid branch name")
	}
	return nil
}

// ValidateRunID rejects run ids that could escape the disposable checkout root.
func ValidateRunID(runID string) error {
	if !runIDPattern.MatchString(runID) {
		return errors.New("gdd: invalid run id")
	}
	return nil
}

// Scope locates one repository across providers. GitHub uses Owner/Repo; Azure
// DevOps uses Organization/Project/RepositoryID.
type Scope struct {
	Owner        string
	Repo         string
	Organization string
	Project      string
	RepositoryID string
}

// PullRequest is the provider-neutral projection used for readback and verification.
type PullRequest struct {
	Number                int
	State                 string
	Body                  string
	HeadOID               string
	SourceRef             string
	TargetRef             string
	SourceRepository      string
	DestinationRepository string
	Author                string
	AuthorID              string
	HasForkSource         bool
	ForkRepositoryID      string
	ForkProjectID         string
	AllowFork             bool
}

// ListResult carries all retrieved pull requests plus pagination completeness.
type ListResult struct {
	Pulls    []PullRequest
	Complete bool
}

// CreatePullRequest is the deterministic creation input.
type CreatePullRequest struct {
	SourceRef string
	TargetRef string
	Title     string
	Body      string
}

// Provider performs deterministic provider API operations. Production callers use
// the loopback-HTTP-testable REST implementations.
type Provider interface {
	ListBySourceRef(ctx context.Context, scope Scope, sourceRef string) (ListResult, error)
	CreatePullRequest(ctx context.Context, scope Scope, input CreatePullRequest) (PullRequest, error)
	GetPullRequest(ctx context.Context, scope Scope, number int) (PullRequest, error)
	VerifySourceRef(ctx context.Context, scope Scope, pr PullRequest, subjectOID string) (bool, string, error)
}

// PrincipalVerifier optionally verifies the active authenticated provider API principal
// BEFORE issuing any mutating `git push` or `CreatePullRequest` write (P1-04).
type PrincipalVerifier interface {
	VerifyActivePrincipal(ctx context.Context, scope Scope, expectedPrincipal string) error
}

// PersistedDestination stores trusted destination coordinates in the local SQLite
// journal BEFORE any external push or PR creation so crash recovery never depends
// on a missing remote receipt.
type PersistedDestination struct {
	Provider       ProviderKind `json:"provider"`
	Repository     string       `json:"repository,omitempty"`
	Organization   string       `json:"organization,omitempty"`
	Project        string       `json:"project,omitempty"`
	RepositoryID   string       `json:"repository_id,omitempty"`
	SourceBranch   string       `json:"source_branch"`
	TargetBranch   string       `json:"target_branch"`
	ExpectedAuthor string       `json:"expected_author"`
}

// EffectJournal persists per-action pre-send/post-send phases in SQLite.
// *state.Store satisfies it directly; domain helpers in effects.go encode the
// PersistedDestination payload.
type EffectJournal interface {
	GetExternalEffectJournal(ctx context.Context, actionKey string) (*state.ExternalEffectJournal, error)
	ClaimFreshSend(ctx context.Context, entry state.ExternalEffectJournal) (bool, string, error)
	UpsertExternalEffectJournal(ctx context.Context, entry state.ExternalEffectJournal) error
}

// PublicationRequest is one deterministic publication action bound to a subject.
type PublicationRequest struct {
	TaskID               string
	ActionKey            string
	AdmissionDisposition AdmissionDisposition
	Provider             ProviderKind
	Scope                Scope
	WorkDir              string
	Remote               string
	Branch               string
	BaseBranch           string
	SubjectOID           string
	Title                string
	Body                 string
	ExpectedAuthor       string
	CredentialProfile    CredentialProfile
	IsolatedCredentials  *IsolatedCredentialConfig
	HumanGrant           *HumanConfirmationGrant
}

// PublicationResult is the terminal (or conservative) publication outcome.
type PublicationResult struct {
	State   string
	Receipt map[string]any
}

// DestinationRepo returns the canonical destination repository identifier for req.
func (req PublicationRequest) DestinationRepo() string {
	switch req.Provider {
	case ProviderGitHub:
		if req.Scope.Owner == "" || req.Scope.Repo == "" {
			return ""
		}
		return req.Scope.Owner + "/" + req.Scope.Repo
	case ProviderAzureDevOps:
		return req.Scope.RepositoryID
	default:
		return ""
	}
}

// PersistedDestination builds the trusted destination payload stored before send.
func (req PublicationRequest) PersistedDestination() *PersistedDestination {
	d := &PersistedDestination{
		Provider:       req.Provider,
		SourceBranch:   req.Branch,
		TargetBranch:   req.BaseBranch,
		ExpectedAuthor: req.ExpectedAuthor,
	}
	if req.Provider == ProviderGitHub {
		d.Repository = req.DestinationRepo()
	} else if req.Provider == ProviderAzureDevOps {
		d.Organization = req.Scope.Organization
		d.Project = req.Scope.Project
		d.RepositoryID = req.Scope.RepositoryID
	}
	return d
}

// Envelope formats PublicationResult as a schema-valid symmetry.v2.gdd_publication_result.
func (r PublicationResult) Envelope(taskID, actionKey, stage, subjectOID string) map[string]any {
	return map[string]any{
		"schema_version":     "symmetry.v2.gdd_publication_result",
		"action_key":         actionKey,
		"task_id":            taskID,
		"stage":              stage,
		"subject_commit_oid": subjectOID,
		"state":              r.State,
		"remote_receipt":     r.Receipt,
	}
}

// PosterSubmission binds one review to the exact reviewed commit/iteration.
type PosterSubmission struct {
	TaskID               string
	ActionKey            string
	AdmissionDisposition AdmissionDisposition
	Provider             ProviderKind
	Repository           string
	Organization         string
	Project              string
	RepositoryID         string
	ExpectedActor        string
	Number               int
	CommitOID            string
	IterationID          int
	Body                 string
}
