package gdd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	maxReviewBody       = 32768
	azureDevOpsResource = "499b84ac-1321-427f-aa17-267ca6975798"
	posterReadbackPages = 25
)

// Poster is the separate deterministic commit-bound review poster. It executes
// only after Control atomically admitted the request to dispatch_admitted.
//
// Safe replay & no-disk-payload contract:
//   - Embeds the stable `<!-- symmetry-action-key: <action_key> -->` marker in every review/thread.
//   - Persists pre-send phase in Journal BEFORE issuing any write.
//   - On `AdmissionDisposition == DispositionReplayReadbackOnly` or when a prior send phase
//     is recorded in Journal, performs readback-only reconciliation verifying marker + expected actor
//   - commit/iteration + remote review/thread ID; NEVER issues a duplicate POST!
//   - GitHub uses `gh api ... --input -` (stdin JSON, never argv body).
//   - Azure DevOps acquires a native Bearer token in memory via `az account get-access-token`
//     and calls the PR Threads REST API over HTTPS in memory (zero temp files on disk) and
//     verifies the returned thread id and iteration context from the server response.
type Poster struct {
	Runner       Runner
	Journal      EffectJournal
	WorkDir      string
	AzureBaseURL string // defaults to https://dev.azure.com; tests point at loopback httptest
	GitHubHost   string // defaults to github.com; pinned across both `gh api user` and review POST (P1-07)
	GitHubToken  string // explicit granted poster token pinned via GH_TOKEN across gh calls (P1-07)
	HTTPClient   *http.Client
}

// Submit posts (on fresh admission) or reconciles (on replay/recovery) one COMMENT
// review bound to the exact reviewed commit/iteration and returns a schema-valid
// `symmetry.v2.gdd_publication_result` envelope.
func (p Poster) Submit(ctx context.Context, sub PosterSubmission) (map[string]any, error) {
	if p.Runner == nil {
		return nil, errors.New("gdd: poster runner is not configured")
	}
	if err := ValidateActionKey(sub.ActionKey); err != nil {
		return nil, err
	}
	if err := ValidateOID(sub.CommitOID); err != nil {
		return nil, err
	}
	if strings.TrimSpace(sub.Body) == "" || len(sub.Body) > maxReviewBody {
		return nil, errors.New("gdd: invalid review body")
	}
	if sub.Number < 1 {
		return nil, errors.New("gdd: invalid pull request number")
	}
	if sub.AdmissionDisposition == "" {
		sub.AdmissionDisposition = DispositionFresh
	}

	readbackOnly := sub.AdmissionDisposition == DispositionReplayReadbackOnly
	if !readbackOnly {
		if p.Journal == nil {
			return posterEnvelope(sub, StateAbortedBeforeSend, "aborted_before_send", 0, 0, "fresh review submission requires a durable effect journal"),
				errors.New("gdd: durable effect journal is required for fresh poster submission")
		}
		phase, err := journalPhase(ctx, p.Journal, sub.ActionKey)
		if err != nil {
			return posterEnvelope(sub, StateUnknownNeedsReadback, "unverified", 0, 0, "failed to read poster journal"), err
		}
		if phase != "" && phase != "admitted" {
			readbackOnly = true
		}
	}

	switch sub.Provider {
	case ProviderGitHub:
		if readbackOnly {
			return p.recoverGitHub(ctx, sub)
		}
		return p.submitGitHub(ctx, sub)
	case ProviderAzureDevOps:
		if readbackOnly {
			return p.recoverAzure(ctx, sub)
		}
		return p.submitAzure(ctx, sub)
	default:
		return nil, fmt.Errorf("gdd: unsupported provider %q", sub.Provider)
	}
}

func (p Poster) submitGitHub(ctx context.Context, sub PosterSubmission) (map[string]any, error) {
	if sub.Repository == "" {
		return nil, errors.New("gdd: missing repository")
	}
	// P1-07: Verify active GitHub CLI/token principal identity matches granted ExpectedActor
	// BEFORE claiming fresh send or issuing ANY mutating POST!
	if err := p.verifyGitHubPrincipal(ctx, sub.ExpectedActor); err != nil {
		env := posterEnvelope(sub, StateAbortedBeforeSend, "aborted_before_send", 0, 0, err.Error())
		env["remote_receipt"].(map[string]any)["aborted_phase"] = "auth_blocked"
		return env, err
	}
	markedBody := withActionMarker(sub.ActionKey, sub.Body)
	if len(markedBody) > maxReviewBody {
		return nil, errors.New("gdd: marked review body exceeds 32768 bytes")
	}

	payload := map[string]any{
		"commit_id": sub.CommitOID,
		"event":     "COMMENT",
		"body":      markedBody,
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	won, existingPhase, err := claimJournal(ctx, p.Journal, sub.ActionKey, "pr_review", "posting", StatePotentiallyIssued, "submitting github review", nil)
	if err != nil {
		env := posterEnvelope(sub, StateAbortedBeforeSend, "aborted_before_send", 0, 0, "failed to atomically claim pre-send journal")
		env["remote_receipt"].(map[string]any)["aborted_phase"] = "journal_error"
		return env, err
	}
	if !won && existingPhase != "" {
		return p.recoverGitHub(ctx, sub)
	}

	// Stream JSON payload via stdin (`--input -`) so long bodies never hit OS argv limits
	// and never appear in command error strings.
	// P1-07: Pin `--hostname <host>` AND explicit granted `GH_TOKEN` consistently on BOTH
	// preflight (`gh api user`) and the mutating POST so ambient CLI state cannot split them!
	args := p.githubAPIArgs(
		fmt.Sprintf("repos/%s/pulls/%d/reviews", sub.Repository, sub.Number),
		"--method", "POST",
		"--input", "-",
	)
	out, err := p.runGitHubCmd(ctx, encoded, args...)
	if err != nil {
		if p.Journal != nil {
			_ = setJournalPhase(ctx, p.Journal, sub.ActionKey, "pr_review", "post_uncertain", StateUnknownNeedsReadback, err.Error())
		}
		return posterEnvelope(sub, StateUnknownNeedsReadback, "transport_failed", 0, 0, "github review POST outcome uncertain; readback required"), err
	}

	var ack struct {
		ID       int    `json:"id"`
		CommitID string `json:"commit_id"`
		User     struct {
			Login string `json:"login"`
		} `json:"user"`
	}
	if err := json.Unmarshal(out, &ack); err != nil || ack.ID < 1 {
		if p.Journal != nil {
			_ = setJournalPhase(ctx, p.Journal, sub.ActionKey, "pr_review", "post_uncertain", StateUnknownNeedsReadback, "malformed review response")
		}
		return posterEnvelope(sub, StateUnknownNeedsReadback, "unverified", 0, 0, "malformed github review response; missing review id"), errors.New("gdd: github review response missing id")
	}
	// P1-08: Require non-empty observed remote commit_id matching sub.CommitOID (NEVER
	// substitute the requested OID when GitHub omits commit_id!).
	if ack.CommitID == "" {
		_ = setJournalPhase(ctx, p.Journal, sub.ActionKey, "pr_review", "post_uncertain", StateUnknownNeedsReadback, "missing remote commit_id")
		return posterEnvelope(sub, StateUnknownNeedsReadback, "unverified", ack.ID, 0, "github review response omitted commit_id"), errors.New("gdd: github review response missing commit_id")
	}
	if ack.CommitID != sub.CommitOID {
		return posterEnvelope(sub, StateFailed, "remote_head_mismatch", ack.ID, 0, "github review commit_id mismatch"), ErrHeadMismatch
	}
	// P1-07: Require POSITIVE observed remote actor identity matching expected dedicated poster!
	if strings.TrimSpace(sub.ExpectedActor) == "" || strings.TrimSpace(ack.User.Login) == "" ||
		!strings.EqualFold(strings.TrimSpace(ack.User.Login), strings.TrimSpace(sub.ExpectedActor)) {
		_ = setJournalPhase(ctx, p.Journal, sub.ActionKey, "pr_review", "post_uncertain", StateUnknownNeedsReadback, "github review actor missing or mismatch")
		return posterEnvelope(sub, StateUnknownNeedsReadback, "unverified", ack.ID, 0, "github review actor mismatch"), errors.New("gdd: github review actor mismatch")
	}
	_ = setJournalPhase(ctx, p.Journal, sub.ActionKey, "pr_review", "settled", StateSucceeded, "posted")
	env := posterEnvelope(sub, StateSucceeded, "posted", ack.ID, 0, "")
	env["remote_receipt"].(map[string]any)["commit_oid"] = ack.CommitID
	env["remote_receipt"].(map[string]any)["head_oid"] = ack.CommitID
	env["remote_receipt"].(map[string]any)["actor"] = strings.TrimSpace(ack.User.Login)
	return env, nil
}

func (p Poster) recoverGitHub(ctx context.Context, sub PosterSubmission) (map[string]any, error) {
	if sub.Repository == "" {
		return nil, errors.New("gdd: missing repository")
	}
	marker := fmt.Sprintf(actionMarker, sub.ActionKey)
	for page := 1; page <= posterReadbackPages; page++ {
		args := p.githubAPIArgs(
			fmt.Sprintf("repos/%s/pulls/%d/reviews?per_page=100&page=%d", sub.Repository, sub.Number, page),
			"--method", "GET",
		)
		out, err := p.runGitHubCmd(ctx, nil, args...)
		if err != nil {
			return posterEnvelope(sub, StateUnknownNeedsReadback, "unverified", 0, 0, "github review readback failed"), err
		}
		var reviews []struct {
			ID       int    `json:"id"`
			Body     string `json:"body"`
			CommitID string `json:"commit_id"`
			User     struct {
				Login string `json:"login"`
			} `json:"user"`
		}
		if err := json.Unmarshal(out, &reviews); err != nil {
			return posterEnvelope(sub, StateUnknownNeedsReadback, "unverified", 0, 0, "malformed github reviews list"), err
		}
		for _, rev := range reviews {
			if rev.ID < 1 || !strings.Contains(rev.Body, marker) {
				continue
			}
			if strings.TrimSpace(sub.ExpectedActor) == "" || !strings.EqualFold(strings.TrimSpace(rev.User.Login), strings.TrimSpace(sub.ExpectedActor)) {
				continue
			}
			if rev.CommitID == "" || rev.CommitID != sub.CommitOID {
				continue
			}
			if p.Journal != nil {
				_ = setJournalPhase(ctx, p.Journal, sub.ActionKey, "pr_review", "settled", StateAlreadyIssued, "found")
			}
			env := posterEnvelope(sub, StateAlreadyIssued, "found", rev.ID, 0, "")
			env["remote_receipt"].(map[string]any)["commit_oid"] = rev.CommitID
			env["remote_receipt"].(map[string]any)["head_oid"] = rev.CommitID
			if rev.User.Login != "" {
				env["remote_receipt"].(map[string]any)["actor"] = rev.User.Login
			}
			return env, nil
		}
		if len(reviews) < 100 {
			return posterEnvelope(sub, StateUnknownNeedsReadback, "unverified", 0, 0,
				"readback found no matching github review; retaining unknown_needs_readback without reposting"), nil
		}
	}
	return posterEnvelope(sub, StateUnknownNeedsReadback, "unverified", 0, 0,
		"github review readback pagination incomplete"), ErrIncompleteReadback
}

func (p Poster) submitAzure(ctx context.Context, sub PosterSubmission) (map[string]any, error) {
	if sub.Organization == "" || sub.Project == "" || sub.RepositoryID == "" {
		return nil, errors.New("gdd: incomplete Azure DevOps coordinates")
	}
	if sub.IterationID < 1 {
		return nil, errors.New("gdd: Azure DevOps review must bind a reviewed iteration")
	}
	markedBody := withActionMarker(sub.ActionKey, sub.Body)
	if len(markedBody) > maxReviewBody {
		return nil, errors.New("gdd: marked review body exceeds 32768 bytes")
	}

	// P1-12: Enforce https:// BEFORE calling `az account get-access-token` or sending any Bearer token!
	endpoint, err := p.azureThreadsURL(sub)
	if err != nil {
		env := posterEnvelope(sub, StateAbortedBeforeSend, "aborted_before_send", 0, 0, err.Error())
		env["remote_receipt"].(map[string]any)["aborted_phase"] = "preflight"
		return env, err
	}

	token, err := p.azureAccessToken(ctx)
	if err != nil {
		env := posterEnvelope(sub, StateAbortedBeforeSend, "transport_failed", 0, 0, "failed to acquire Azure DevOps access token")
		env["remote_receipt"].(map[string]any)["aborted_phase"] = "credential_error"
		return env, err
	}
	// P1-07: Verify active Azure DevOps principal identity (`uniqueName` or `id`, NEVER
	// `displayName`) matches granted ExpectedActor BEFORE claiming fresh send or POSTing!
	if err := p.verifyAzurePrincipal(ctx, sub, token); err != nil {
		env := posterEnvelope(sub, StateAbortedBeforeSend, "aborted_before_send", 0, 0, err.Error())
		env["remote_receipt"].(map[string]any)["aborted_phase"] = "auth_blocked"
		return env, err
	}

	payload := map[string]any{
		"comments": []map[string]any{{"content": markedBody, "commentType": "text"}},
		"status":   "active",
		"pullRequestThreadContext": map[string]any{
			"iterationContext": map[string]any{
				"firstComparingIteration":  sub.IterationID,
				"secondComparingIteration": sub.IterationID,
			},
		},
	}

	won, existingPhase, err := claimJournal(ctx, p.Journal, sub.ActionKey, "pr_review", "posting", StatePotentiallyIssued, "submitting azure thread", nil)
	if err != nil {
		env := posterEnvelope(sub, StateAbortedBeforeSend, "aborted_before_send", 0, 0, "failed to atomically claim pre-send journal")
		env["remote_receipt"].(map[string]any)["aborted_phase"] = "journal_error"
		return env, err
	}
	if !won && existingPhase != "" {
		return p.recoverAzure(ctx, sub)
	}

	var created azureThreadResponse
	if _, err := requestJSON(ctx, p.httpClient(), http.MethodPost, endpoint, token, "Bearer", payload, &created); err != nil {
		if p.Journal != nil {
			_ = setJournalPhase(ctx, p.Journal, sub.ActionKey, "pr_review", "post_uncertain", StateUnknownNeedsReadback, err.Error())
		}
		return posterEnvelope(sub, StateUnknownNeedsReadback, "transport_failed", 0, 0, "azure thread POST outcome uncertain; readback required"), err
	}

	if created.ID < 1 {
		if p.Journal != nil {
			_ = setJournalPhase(ctx, p.Journal, sub.ActionKey, "pr_review", "post_uncertain", StateUnknownNeedsReadback, "missing thread id")
		}
		return posterEnvelope(sub, StateUnknownNeedsReadback, "unverified", 0, 0, "azure thread response missing id"), errors.New("gdd: azure thread response missing id")
	}

	// Verify returned iteration context from server response rather than copying the request!
	returnedIter := created.returnedIteration()
	if returnedIter != sub.IterationID {
		return posterEnvelope(sub, StateUnknownNeedsReadback, "unverified", created.ID, returnedIter,
			"azure thread response did not confirm expected iteration context"), errors.New("gdd: azure thread response missing expected iteration context")
	}

	// P1-07: Use the EXACT SAME unified Azure actor match predicate as preflight and
	// readback (matching EITHER `uniqueName` OR `id`, NEVER rejecting a valid GUID
	// when `uniqueName` is also present, and NEVER falling back to `displayName`!).
	observedActor, actorMatched := created.matchingAuthor(sub.ExpectedActor)
	if !actorMatched {
		if p.Journal != nil {
			_ = setJournalPhase(ctx, p.Journal, sub.ActionKey, "pr_review", "post_uncertain", StateUnknownNeedsReadback, "azure thread actor missing or mismatch")
		}
		return posterEnvelope(sub, StateUnknownNeedsReadback, "unverified", created.ID, returnedIter,
			"azure thread response actor missing or does not match expected dedicated poster"), errors.New("gdd: azure thread actor mismatch")
	}

	if p.Journal != nil {
		_ = setJournalPhase(ctx, p.Journal, sub.ActionKey, "pr_review", "settled", StateSucceeded, "posted")
	}
	env := posterEnvelope(sub, StateSucceeded, "posted", created.ID, returnedIter, "")
	env["remote_receipt"].(map[string]any)["actor"] = observedActor
	return env, nil
}

func (p Poster) recoverAzure(ctx context.Context, sub PosterSubmission) (map[string]any, error) {
	if sub.Organization == "" || sub.Project == "" || sub.RepositoryID == "" {
		return nil, errors.New("gdd: incomplete Azure DevOps coordinates")
	}
	endpoint, err := p.azureThreadsURL(sub)
	if err != nil {
		return posterEnvelope(sub, StateUnknownNeedsReadback, "unverified", 0, 0, err.Error()), err
	}
	token, err := p.azureAccessToken(ctx)
	if err != nil {
		return posterEnvelope(sub, StateUnknownNeedsReadback, "unverified", 0, 0, "failed to acquire Azure DevOps access token for readback"), err
	}

	var list struct {
		Value []azureThreadResponse `json:"value"`
	}
	if _, err := requestJSON(ctx, p.httpClient(), http.MethodGet, endpoint, token, "Bearer", nil, &list); err != nil {
		return posterEnvelope(sub, StateUnknownNeedsReadback, "unverified", 0, 0, "azure threads readback failed"), err
	}

	marker := fmt.Sprintf(actionMarker, sub.ActionKey)
	for _, thread := range list.Value {
		// P1-08: Require marker AND expected author on the SAME comment!
		actor, matched := thread.matchingCommentAuthor(marker, sub.ExpectedActor)
		if thread.ID < 1 || !matched {
			continue
		}
		returnedIter := thread.returnedIteration()
		if sub.IterationID > 0 && returnedIter != sub.IterationID {
			continue
		}
		if p.Journal != nil {
			_ = setJournalPhase(ctx, p.Journal, sub.ActionKey, "pr_review", "settled", StateAlreadyIssued, "found")
		}
		env := posterEnvelope(sub, StateAlreadyIssued, "found", thread.ID, returnedIter, "")
		if actor != "" {
			env["remote_receipt"].(map[string]any)["actor"] = actor
		}
		return env, nil
	}

	return posterEnvelope(sub, StateUnknownNeedsReadback, "unverified", 0, 0,
		"readback found no matching azure thread; retaining unknown_needs_readback without reposting"), nil
}

type azureThreadResponse struct {
	ID       int `json:"id"`
	Comments []struct {
		Content string `json:"content"`
		Author  struct {
			ID          string `json:"id"`
			UniqueName  string `json:"uniqueName"`
			DisplayName string `json:"displayName"`
		} `json:"author"`
	} `json:"comments"`
	PullRequestThreadContext *struct {
		IterationContext *struct {
			FirstComparingIteration  int `json:"firstComparingIteration"`
			SecondComparingIteration int `json:"secondComparingIteration"`
		} `json:"iterationContext"`
	} `json:"pullRequestThreadContext"`
}

func (t azureThreadResponse) returnedIteration() int {
	if t.PullRequestThreadContext == nil || t.PullRequestThreadContext.IterationContext == nil {
		return 0
	}
	ic := t.PullRequestThreadContext.IterationContext
	if ic.SecondComparingIteration > 0 && ic.FirstComparingIteration == ic.SecondComparingIteration {
		return ic.SecondComparingIteration
	}
	return 0
}

func (t azureThreadResponse) matchingCommentAuthor(marker, expectedActor string) (string, bool) {
	want := strings.TrimSpace(expectedActor)
	if want == "" {
		return "", false
	}
	for _, c := range t.Comments {
		if !strings.Contains(c.Content, marker) {
			continue
		}
		if matched, ok := azureActorMatches(c.Author.UniqueName, c.Author.ID, want); ok {
			return matched, true
		}
	}
	return "", false
}

func (t azureThreadResponse) matchingAuthor(expectedActor string) (string, bool) {
	want := strings.TrimSpace(expectedActor)
	if want == "" {
		return "", false
	}
	for _, c := range t.Comments {
		if matched, ok := azureActorMatches(c.Author.UniqueName, c.Author.ID, want); ok {
			return matched, true
		}
	}
	return "", false
}

// azureActorMatches enforces one unified Azure principal matcher across preflight, fresh
// ACK, and readback: exact case-insensitive match against `uniqueName` OR `id` (NEVER `displayName`).
func azureActorMatches(uniqueName, id, expectedActor string) (string, bool) {
	want := strings.TrimSpace(expectedActor)
	if want == "" {
		return "", false
	}
	for _, candidate := range []string{strings.TrimSpace(uniqueName), strings.TrimSpace(id)} {
		if candidate != "" && strings.EqualFold(candidate, want) {
			return candidate, true
		}
	}
	return "", false
}

func (p Poster) githubHost() string {
	host := strings.TrimSpace(p.GitHubHost)
	if host == "" {
		return "github.com"
	}
	if strings.Contains(host, "://") {
		if u, err := url.Parse(host); err == nil && u.Hostname() != "" {
			return u.Hostname()
		}
	}
	return host
}

func (p Poster) githubAPIArgs(extra ...string) []string {
	args := make([]string, 0, len(extra)+3)
	args = append(args, "api", "--hostname", p.githubHost())
	args = append(args, extra...)
	return args
}

func (p Poster) githubPinnedEnv() []string {
	token := strings.TrimSpace(p.GitHubToken)
	if token == "" {
		return nil
	}
	host := p.githubHost()
	env := make([]string, 0, len(os.Environ())+2)
	for _, kv := range os.Environ() {
		key, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		upper := strings.ToUpper(key)
		// Strip ambient GitHub tokens/host overrides so ONLY the pinned poster token + host apply!
		if upper == "GH_TOKEN" || upper == "GITHUB_TOKEN" || upper == "GH_ENTERPRISE_TOKEN" ||
			upper == "GITHUB_ENTERPRISE_TOKEN" || upper == "GH_HOST" {
			continue
		}
		env = append(env, kv)
	}
	// P1-07: Official `gh help environment` contract uses GH_TOKEN for github.com,
	// GitHub Enterprise Cloud data residency (*.ghe.com), and github.localhost, and
	// GH_ENTERPRISE_TOKEN for GitHub Enterprise Server hosts!
	if isGitHubDotComTokenHost(host) {
		env = append(env, "GH_TOKEN="+token, "GH_HOST="+host)
	} else {
		env = append(env, "GH_ENTERPRISE_TOKEN="+token, "GH_HOST="+host)
	}
	return env
}

// isGitHubDotComTokenHost matches the official `gh help environment` host classes
// that read GH_TOKEN rather than GH_ENTERPRISE_TOKEN: github.com, *.ghe.com, and github.localhost.
func isGitHubDotComTokenHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	return h == "github.com" || h == "github.localhost" || (strings.HasSuffix(h, ".ghe.com") && len(h) > len(".ghe.com"))
}

func (p Poster) runGitHubCmd(ctx context.Context, stdin []byte, args ...string) ([]byte, error) {
	pinnedEnv := p.githubPinnedEnv()
	if pinnedEnv == nil {
		return nil, errors.New("gdd: explicit GitHubToken is required to pin GH_TOKEN across gh calls")
	}
	envRunner, ok := p.Runner.(EnvRunner)
	if !ok {
		return nil, errors.New("gdd: pinned GH_TOKEN execution requires an EnvRunner")
	}
	var reader io.Reader
	if stdin != nil {
		reader = bytes.NewReader(stdin)
	}
	return envRunner.RunWithEnv(ctx, p.WorkDir, pinnedEnv, reader, "gh", args...)
}

// verifyGitHubPrincipal checks active `gh` CLI identity (`gh api --hostname <host> user --jq .login`)
// using the EXACT same pinned host and GH_TOKEN as the mutating POST BEFORE issuing any write (P1-07).
func (p Poster) verifyGitHubPrincipal(ctx context.Context, expectedActor string) error {
	want := strings.TrimSpace(expectedActor)
	if want == "" {
		return errors.New("gdd: expected github poster actor is required before send")
	}
	out, err := p.runGitHubCmd(ctx, nil, p.githubAPIArgs("user", "--jq", ".login")...)
	if err != nil {
		return fmt.Errorf("gdd: verify active github poster identity: %w", err)
	}
	active := strings.TrimSpace(string(out))
	if strings.HasPrefix(active, "{") {
		var user struct {
			Login string `json:"login"`
		}
		if uErr := json.Unmarshal(out, &user); uErr == nil {
			active = strings.TrimSpace(user.Login)
		}
	}
	active = strings.Trim(active, "\" \t\r\n")
	if active == "" || !strings.EqualFold(active, want) {
		return fmt.Errorf("gdd: active github CLI principal %q does not match granted poster %q", active, want)
	}
	return nil
}

// verifyAzurePrincipal checks active Azure DevOps authenticated principal (`connectionData`
// authenticatedUser `uniqueName`/`id`, NEVER `properties.Account.$value` or `displayName`)
// against granted ExpectedActor using the EXACT same matcher as fresh ACK and readback (P1-07).
func (p Poster) verifyAzurePrincipal(ctx context.Context, sub PosterSubmission, token string) error {
	want := strings.TrimSpace(sub.ExpectedActor)
	if want == "" {
		return errors.New("gdd: expected azure poster actor is required before send")
	}
	base := strings.TrimRight(strings.TrimSpace(p.AzureBaseURL), "/")
	if base == "" {
		base = "https://dev.azure.com"
	}
	connURL := fmt.Sprintf("%s/%s/_apis/connectionData?api-version=7.1-preview", base, url.PathEscape(sub.Organization))
	var data struct {
		AuthenticatedUser struct {
			ID         string `json:"id"`
			UniqueName string `json:"uniqueName"`
		} `json:"authenticatedUser"`
	}
	if _, err := requestJSON(ctx, p.httpClient(), http.MethodGet, connURL, token, "Bearer", nil, &data); err != nil {
		return fmt.Errorf("gdd: verify active azure poster identity: %w", err)
	}
	if _, matched := azureActorMatches(data.AuthenticatedUser.UniqueName, data.AuthenticatedUser.ID, want); matched {
		return nil
	}
	return fmt.Errorf("gdd: active azure principal does not match granted poster %q", want)
}

func (p Poster) azureAccessToken(ctx context.Context) (string, error) {
	out, err := p.Runner.Run(ctx, p.WorkDir, "az",
		"account", "get-access-token",
		"--resource", azureDevOpsResource,
		"--query", "accessToken",
		"-o", "tsv",
	)
	if err != nil {
		return "", err
	}
	token := trimOutput(out)
	if token == "" {
		return "", errors.New("gdd: az account get-access-token returned empty token")
	}
	return token, nil
}

func (p Poster) azureThreadsURL(sub PosterSubmission) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(p.AzureBaseURL), "/")
	if base == "" {
		base = "https://dev.azure.com"
	}
	parsed, err := url.Parse(base)
	if err != nil || !strings.EqualFold(parsed.Scheme, "https") || parsed.Host == "" {
		return "", fmt.Errorf("gdd: Azure DevOps Threads endpoint MUST use https:// (got %q)", base)
	}
	return fmt.Sprintf("%s/%s/%s/_apis/git/repositories/%s/pullRequests/%d/threads?api-version=7.1",
		base, url.PathEscape(sub.Organization), url.PathEscape(sub.Project),
		url.PathEscape(sub.RepositoryID), sub.Number), nil
}

func (p Poster) httpClient() *http.Client {
	var base *http.Client
	if p.HTTPClient != nil {
		cloned := *p.HTTPClient
		base = &cloned
	} else {
		base = &http.Client{Timeout: 30 * time.Second}
	}
	// P1-12: Disable cross-host redirects and HTTP downgrade redirects so Bearer tokens
	// can NEVER be forwarded to another host or over plain HTTP!
	base.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) == 0 {
			return nil
		}
		orig := via[0].URL
		if !strings.EqualFold(req.URL.Scheme, "https") || !strings.EqualFold(req.URL.Host, orig.Host) {
			return errors.New("gdd: cross-host or non-HTTPS redirect refused for Azure DevOps request")
		}
		if len(via) >= 3 {
			return errors.New("gdd: too many redirects")
		}
		return nil
	}
	return base
}

func withActionMarker(actionKey, body string) string {
	marker := fmt.Sprintf(actionMarker, actionKey)
	if strings.Contains(body, marker) {
		return body
	}
	return marker + "\n\n" + body
}

func runWithInput(ctx context.Context, runner Runner, dir string, stdin []byte, name string, args ...string) ([]byte, error) {
	if stdinRunner, ok := runner.(StdinRunner); ok {
		return stdinRunner.RunWithStdin(ctx, dir, bytes.NewReader(stdin), name, args...)
	}
	return nil, errors.New("gdd: runner does not support stdin payload streaming")
}

func posterEnvelope(sub PosterSubmission, state, outcome string, reviewID, iterationID int, detail string) map[string]any {
	verification := "commit_bound"
	if sub.Provider == ProviderAzureDevOps {
		verification = "iteration_bound"
	}
	if state != StateSucceeded && state != StateAlreadyIssued {
		verification = "none"
	}
	remote := map[string]any{
		"provider":     string(sub.Provider),
		"outcome":      outcome,
		"pr_number":    sub.Number,
		"commit_oid":   sub.CommitOID,
		"head_oid":     sub.CommitOID,
		"verification": verification,
	}
	if reviewID > 0 {
		remote["review_id"] = reviewID
	}
	if iterationID > 0 {
		remote["iteration_id"] = iterationID
	}
	if state == StateSucceeded || state == StateAlreadyIssued {
		remote["verified_head_oid"] = true
	} else {
		remote["verified_head_oid"] = false
	}
	if detail != "" {
		remote["detail"] = detail
	}
	return map[string]any{
		"schema_version":     "symmetry.v2.gdd_publication_result",
		"action_key":         sub.ActionKey,
		"task_id":            sub.TaskID,
		"stage":              "review",
		"subject_commit_oid": sub.CommitOID,
		"state":              state,
		"remote_receipt":     remote,
	}
}
