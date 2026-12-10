package gdd

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	maxProviderResponse = 4 << 20
	maxProviderPages    = 50
)

// GitHubProvider implements Provider against the GitHub REST API. Tests point
// BaseURL at a loopback httptest server; production uses https://api.github.com.
type GitHubProvider struct {
	BaseURL string
	Token   string
	Client  *http.Client
	// VerifyPrincipal enables pre-write `GET /user` identity verification against the
	// attested/expected principal before issuing any git push or PR creation (P1-04).
	VerifyPrincipal bool
}

// AzureProvider implements Provider against the Azure DevOps REST API. Tests point
// BaseURL at a loopback httptest server; production uses https://dev.azure.com.
type AzureProvider struct {
	BaseURL        string
	Token          string
	Organization   string
	DefaultProject string
	Client         *http.Client
	// VerifyPrincipal enables pre-write `connectionData` identity verification against the
	// attested/expected principal before issuing any git push or PR creation (P1-04).
	VerifyPrincipal bool
}

type githubPull struct {
	Number   int     `json:"number"`
	State    string  `json:"state"`
	MergedAt *string `json:"merged_at"`
	Body     string  `json:"body"`
	User     struct {
		Login string `json:"login"`
	} `json:"user"`
	Head struct {
		SHA  string `json:"sha"`
		Ref  string `json:"ref"`
		Repo *struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref  string `json:"ref"`
		Repo *struct {
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"base"`
}

type azurePull struct {
	PullRequestID int    `json:"pullRequestId"`
	Status        string `json:"status"`
	Description   string `json:"description"`
	SourceRefName string `json:"sourceRefName"`
	TargetRefName string `json:"targetRefName"`
	CreatedBy     struct {
		ID         string `json:"id"`
		UniqueName string `json:"uniqueName"`
	} `json:"createdBy"`
	Repository struct {
		ID string `json:"id"`
	} `json:"repository"`
	ForkSource *struct {
		Repository *struct {
			ID      string `json:"id"`
			Project *struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"project"`
		} `json:"repository"`
	} `json:"forkSource"`
}

// ListBySourceRef lists every pull request state for a source branch, paginating
// across all pages up to maxProviderPages and reporting Complete=false if truncated.
func (g *GitHubProvider) ListBySourceRef(ctx context.Context, scope Scope, sourceRef string) (ListResult, error) {
	branch := strings.TrimPrefix(sourceRef, "refs/heads/")
	var all []PullRequest
	for page := 1; page <= maxProviderPages; page++ {
		path := fmt.Sprintf("/repos/%s/%s/pulls?state=all&per_page=100&page=%d&head=%s:%s",
			url.PathEscape(scope.Owner), url.PathEscape(scope.Repo), page,
			url.PathEscape(scope.Owner), url.PathEscape(branch))

		var payload []githubPull
		headers, err := g.doWithHeaders(ctx, http.MethodGet, path, nil, &payload)
		if err != nil {
			return ListResult{Pulls: all, Complete: false}, err
		}
		for _, item := range payload {
			all = append(all, githubPullToPullRequest(item))
		}
		link := headers.Get("Link")
		hasNext := strings.Contains(link, `rel="next"`)
		if !hasNext && len(payload) < 100 {
			return ListResult{Pulls: all, Complete: true}, nil
		}
		if page == maxProviderPages {
			return ListResult{Pulls: all, Complete: false}, nil
		}
		if !hasNext && len(payload) == 0 {
			return ListResult{Pulls: all, Complete: true}, nil
		}
	}
	return ListResult{Pulls: all, Complete: false}, nil
}

// CreatePullRequest creates one deterministic pull request.
func (g *GitHubProvider) CreatePullRequest(ctx context.Context, scope Scope, input CreatePullRequest) (PullRequest, error) {
	path := fmt.Sprintf("/repos/%s/%s/pulls", url.PathEscape(scope.Owner), url.PathEscape(scope.Repo))
	body := map[string]string{
		"title": input.Title,
		"body":  input.Body,
		"head":  strings.TrimPrefix(input.SourceRef, "refs/heads/"),
		"base":  strings.TrimPrefix(input.TargetRef, "refs/heads/"),
	}
	var pull githubPull
	if err := g.do(ctx, http.MethodPost, path, body, &pull); err != nil {
		return PullRequest{}, err
	}
	return githubPullToPullRequest(pull), nil
}

// GetPullRequest fetches the live pull request projection.
func (g *GitHubProvider) GetPullRequest(ctx context.Context, scope Scope, number int) (PullRequest, error) {
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d", url.PathEscape(scope.Owner), url.PathEscape(scope.Repo), number)
	var pull githubPull
	if err := g.do(ctx, http.MethodGet, path, nil, &pull); err != nil {
		return PullRequest{}, err
	}
	return githubPullToPullRequest(pull), nil
}

// VerifyActivePrincipal checks `GET /user` using this provider's exact configured token
// and verifies the returned `.login` matches expectedPrincipal BEFORE the first write (P1-04).
func (g *GitHubProvider) VerifyActivePrincipal(ctx context.Context, _ Scope, expectedPrincipal string) error {
	if !g.VerifyPrincipal {
		return nil
	}
	want := strings.TrimSpace(expectedPrincipal)
	if want == "" {
		return errors.New("gdd: expected github principal is required before isolated write")
	}
	var user struct {
		Login string `json:"login"`
	}
	if err := g.do(ctx, http.MethodGet, "/user", nil, &user); err != nil {
		return fmt.Errorf("gdd: verify active github principal: %w", err)
	}
	if strings.TrimSpace(user.Login) == "" || !strings.EqualFold(strings.TrimSpace(user.Login), want) {
		return fmt.Errorf("gdd: active github token principal %q does not match attested principal %q", user.Login, want)
	}
	return nil
}

// VerifySourceRef independently fetches BOTH the live pull request metadata AND
// the live source branch ref (`git/ref/heads/<branch>`), verifies required non-empty
// base.repo & head.repo against the requested destination repository, verifies source/base
// identities, and checks exact `headRefOid == subjectOID`.
func (g *GitHubProvider) VerifySourceRef(ctx context.Context, scope Scope, pr PullRequest, subjectOID string) (bool, string, error) {
	live, err := g.GetPullRequest(ctx, scope, pr.Number)
	if err != nil {
		return false, "", err
	}
	expectedRepo := scope.Owner + "/" + scope.Repo
	if expectedRepo == "/" || live.DestinationRepository == "" || live.SourceRepository == "" {
		return false, live.HeadOID, ErrHeadMismatch
	}
	if !strings.EqualFold(live.DestinationRepository, expectedRepo) {
		return false, live.HeadOID, ErrHeadMismatch
	}
	if !strings.EqualFold(live.SourceRepository, expectedRepo) {
		return false, live.HeadOID, ErrForkPRUnsupported
	}
	if pr.SourceRef == "" || live.SourceRef != pr.SourceRef {
		return false, live.HeadOID, ErrHeadMismatch
	}
	if pr.TargetRef == "" || live.TargetRef != pr.TargetRef {
		return false, live.HeadOID, ErrHeadMismatch
	}
	if live.HeadOID != subjectOID {
		return false, live.HeadOID, ErrHeadMismatch
	}

	// Independently verify the live source branch ref on the repository so a cached
	// or stale PR head projection cannot mask a branch that moved to commit B.
	branch := strings.TrimPrefix(live.SourceRef, "refs/heads/")
	refPath := fmt.Sprintf("/repos/%s/%s/git/ref/heads/%s",
		url.PathEscape(scope.Owner), url.PathEscape(scope.Repo), escapeRefPath(branch))

	var refPayload struct {
		Ref    string `json:"ref"`
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if err := g.do(ctx, http.MethodGet, refPath, nil, &refPayload); err != nil {
		return false, live.HeadOID, err
	}
	if refPayload.Ref != "" && refPayload.Ref != live.SourceRef {
		return false, refPayload.Object.SHA, ErrHeadMismatch
	}
	if refPayload.Object.SHA != subjectOID {
		return false, refPayload.Object.SHA, ErrHeadMismatch
	}
	return true, refPayload.Object.SHA, nil
}

func githubPullToPullRequest(item githubPull) PullRequest {
	state := item.State
	if strings.EqualFold(state, "closed") && item.MergedAt != nil && strings.TrimSpace(*item.MergedAt) != "" {
		state = "merged"
	}
	sourceRepo := ""
	if item.Head.Repo != nil {
		sourceRepo = item.Head.Repo.FullName
	}
	destRepo := ""
	if item.Base.Repo != nil {
		destRepo = item.Base.Repo.FullName
	}
	return PullRequest{
		Number:                item.Number,
		State:                 state,
		Body:                  item.Body,
		HeadOID:               item.Head.SHA,
		SourceRef:             "refs/heads/" + item.Head.Ref,
		TargetRef:             "refs/heads/" + item.Base.Ref,
		SourceRepository:      sourceRepo,
		DestinationRepository: destRepo,
		Author:                item.User.Login,
	}
}

// ListBySourceRef lists every Azure DevOps pull request state for a source ref,
// paginating with $top/$skip until completion.
func (a *AzureProvider) ListBySourceRef(ctx context.Context, scope Scope, sourceRef string) (ListResult, error) {
	const pageSize = 100
	var all []PullRequest
	for page := range maxProviderPages {
		skip := page * pageSize
		path := fmt.Sprintf("/%s/%s/_apis/git/repositories/%s/pullrequests?searchCriteria.sourceRefName=%s&searchCriteria.status=all&$top=%d&$skip=%d&api-version=7.1",
			url.PathEscape(a.organization(scope)), url.PathEscape(a.project(scope)),
			url.PathEscape(scope.RepositoryID), url.QueryEscape(sourceRef), pageSize, skip)

		var payload struct {
			Value []azurePull `json:"value"`
		}
		if err := a.do(ctx, http.MethodGet, path, nil, &payload); err != nil {
			return ListResult{Pulls: all, Complete: false}, err
		}
		for _, item := range payload.Value {
			all = append(all, azurePullToPullRequest(item))
		}
		if len(payload.Value) < pageSize {
			return ListResult{Pulls: all, Complete: true}, nil
		}
	}
	return ListResult{Pulls: all, Complete: false}, nil
}

// CreatePullRequest creates one Azure DevOps pull request with the action marker body.
func (a *AzureProvider) CreatePullRequest(ctx context.Context, scope Scope, input CreatePullRequest) (PullRequest, error) {
	path := fmt.Sprintf("/%s/%s/_apis/git/repositories/%s/pullrequests?api-version=7.1",
		url.PathEscape(a.organization(scope)), url.PathEscape(a.project(scope)), url.PathEscape(scope.RepositoryID))

	body := map[string]string{
		"sourceRefName": input.SourceRef,
		"targetRefName": input.TargetRef,
		"title":         input.Title,
		"description":   input.Body,
	}
	var pull azurePull
	if err := a.do(ctx, http.MethodPost, path, body, &pull); err != nil {
		return PullRequest{}, err
	}
	return azurePullToPullRequest(pull), nil
}

// GetPullRequest fetches the live Azure DevOps pull request projection.
func (a *AzureProvider) GetPullRequest(ctx context.Context, scope Scope, number int) (PullRequest, error) {
	path := fmt.Sprintf("/%s/%s/_apis/git/repositories/%s/pullrequests/%d?api-version=7.1",
		url.PathEscape(a.organization(scope)), url.PathEscape(a.project(scope)), url.PathEscape(scope.RepositoryID), number)

	var pull azurePull
	if err := a.do(ctx, http.MethodGet, path, nil, &pull); err != nil {
		return PullRequest{}, err
	}
	return azurePullToPullRequest(pull), nil
}

// VerifyActivePrincipal checks Azure DevOps `connectionData` authenticatedUser
// (`uniqueName` or `id`, NEVER `displayName`) using this provider's exact token BEFORE
// issuing the first write (P1-04).
func (a *AzureProvider) VerifyActivePrincipal(ctx context.Context, scope Scope, expectedPrincipal string) error {
	if !a.VerifyPrincipal {
		return nil
	}
	want := strings.TrimSpace(expectedPrincipal)
	if want == "" {
		return errors.New("gdd: expected azure principal is required before isolated write")
	}
	path := fmt.Sprintf("/%s/_apis/connectionData?api-version=7.1-preview", url.PathEscape(a.organization(scope)))
	var data struct {
		AuthenticatedUser struct {
			ID         string `json:"id"`
			UniqueName string `json:"uniqueName"`
		} `json:"authenticatedUser"`
	}
	if err := a.do(ctx, http.MethodGet, path, nil, &data); err != nil {
		return fmt.Errorf("gdd: verify active azure principal: %w", err)
	}
	if _, matched := azureActorMatches(data.AuthenticatedUser.UniqueName, data.AuthenticatedUser.ID, want); matched {
		return nil
	}
	return fmt.Errorf("gdd: active azure token principal does not match attested principal %q", want)
}

// VerifySourceRef independently re-fetches live PR metadata, validates source/target
// refs, enforces fork policy (rejecting fork PRs when AllowFork is false, or requiring
// both fork project + repository IDs when AllowFork is true — never silently falling
// back to same-repo when forkSource is present), and queries the documented Azure Refs
// API with `filter=heads/<branch>` (without `refs/` prefix), then exact-matches the
// returned ref name and live objectId against subjectOID.
func (a *AzureProvider) VerifySourceRef(ctx context.Context, scope Scope, pr PullRequest, subjectOID string) (bool, string, error) {
	live, err := a.GetPullRequest(ctx, scope, pr.Number)
	if err != nil {
		return false, "", err
	}
	live.AllowFork = pr.AllowFork

	// P1-06: Exact destination repository_id, source ref, and target ref match required!
	if scope.RepositoryID == "" || live.DestinationRepository == "" || !strings.EqualFold(live.DestinationRepository, scope.RepositoryID) {
		return false, "", ErrHeadMismatch
	}
	if pr.SourceRef == "" || live.SourceRef != pr.SourceRef {
		return false, "", ErrHeadMismatch
	}
	if pr.TargetRef == "" || live.TargetRef != pr.TargetRef {
		return false, "", ErrHeadMismatch
	}

	projectName := a.project(scope)
	repositoryID := scope.RepositoryID
	if live.HasForkSource {
		if !live.AllowFork {
			return false, "", ErrForkPRUnsupported
		}
		if strings.TrimSpace(live.ForkRepositoryID) == "" || strings.TrimSpace(live.ForkProjectID) == "" {
			return false, "", ErrForkPRUnsupported
		}
		projectName = live.ForkProjectID
		repositoryID = live.ForkRepositoryID
	}
	if repositoryID == "" {
		return false, "", errors.New("gdd: missing repository id for Azure DevOps source ref verification")
	}

	// Documented Azure DevOps Git Refs API takes filter WITHOUT the `refs/` prefix
	// (e.g. `filter=heads/<branch>`), then we exact-match `ref.Name == live.SourceRef`.
	refFilter := strings.TrimPrefix(live.SourceRef, "refs/")
	path := fmt.Sprintf("/%s/%s/_apis/git/repositories/%s/refs?filter=%s&api-version=7.1",
		url.PathEscape(a.organization(scope)), url.PathEscape(projectName),
		url.PathEscape(repositoryID), url.QueryEscape(refFilter))

	var payload struct {
		Value []struct {
			Name     string `json:"name"`
			ObjectID string `json:"objectId"`
		} `json:"value"`
	}
	if err := a.do(ctx, http.MethodGet, path, nil, &payload); err != nil {
		return false, "", err
	}
	for _, ref := range payload.Value {
		if ref.Name == live.SourceRef {
			if ref.ObjectID != subjectOID {
				return false, ref.ObjectID, ErrHeadMismatch
			}
			return true, ref.ObjectID, nil
		}
	}
	return false, "", ErrHeadMismatch
}

func azurePullToPullRequest(item azurePull) PullRequest {
	pr := PullRequest{
		Number:                item.PullRequestID,
		State:                 item.Status,
		Body:                  item.Description,
		SourceRef:             item.SourceRefName,
		TargetRef:             item.TargetRefName,
		SourceRepository:      item.Repository.ID,
		DestinationRepository: item.Repository.ID,
		Author:                strings.TrimSpace(item.CreatedBy.UniqueName),
		AuthorID:              strings.TrimSpace(item.CreatedBy.ID),
	}
	// P1-07: NEVER fall back to mutable/non-unique `displayName`; use `uniqueName` or `id` only!
	if pr.Author == "" {
		pr.Author = pr.AuthorID
	}
	if item.ForkSource != nil {
		pr.HasForkSource = true
		if item.ForkSource.Repository != nil {
			pr.ForkRepositoryID = item.ForkSource.Repository.ID
			if item.ForkSource.Repository.Project != nil {
				if item.ForkSource.Repository.Project.ID != "" {
					pr.ForkProjectID = item.ForkSource.Repository.Project.ID
				} else {
					pr.ForkProjectID = item.ForkSource.Repository.Project.Name
				}
			}
		}
	}
	return pr
}

func (a *AzureProvider) organization(scope Scope) string {
	if scope.Organization != "" {
		return scope.Organization
	}
	return a.Organization
}

func (a *AzureProvider) project(scope Scope) string {
	if scope.Project != "" {
		return scope.Project
	}
	return a.DefaultProject
}

func (g *GitHubProvider) do(ctx context.Context, method, path string, body any, target any) error {
	_, err := g.doWithHeaders(ctx, method, path, body, target)
	return err
}

func (g *GitHubProvider) doWithHeaders(ctx context.Context, method, path string, body any, target any) (http.Header, error) {
	client := g.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	base := strings.TrimRight(g.BaseURL, "/")
	if base == "" {
		base = "https://api.github.com"
	}
	return requestJSON(ctx, client, method, base+path, g.Token, "Bearer", body, target)
}

func (a *AzureProvider) do(ctx context.Context, method, path string, body any, target any) error {
	client := a.Client
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	base := strings.TrimRight(a.BaseURL, "/")
	if base == "" {
		base = "https://dev.azure.com"
	}
	_, err := requestJSON(ctx, client, method, base+path, a.Token, "Basic", body, target)
	return err
}

func requestJSON(ctx context.Context, client *http.Client, method, endpoint, token, scheme string, body any, target any) (http.Header, error) {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("gdd: encode provider request: %w", err)
		}
		reader = bytes.NewReader(encoded)
	}

	request, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return nil, err
	}
	request.Header.Set("accept", "application/json")
	if body != nil {
		request.Header.Set("content-type", "application/json")
	}
	if token != "" {
		if scheme == "Basic" {
			request.Header.Set("authorization", "Basic "+encodeBasicToken(token))
		} else {
			request.Header.Set("authorization", scheme+" "+token)
		}
	}

	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("gdd: provider request %s: %w", method, err)
	}
	defer response.Body.Close()

	payload, err := io.ReadAll(io.LimitReader(response.Body, maxProviderResponse+1))
	if err != nil {
		return response.Header, fmt.Errorf("gdd: read provider response: %w", err)
	}
	if len(payload) > maxProviderResponse {
		return response.Header, errors.New("gdd: provider response exceeds bound")
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return response.Header, &ProviderStatusError{Status: response.StatusCode, Body: truncate(string(payload), 512)}
	}
	if target == nil {
		return response.Header, nil
	}
	if err := json.Unmarshal(payload, target); err != nil {
		return response.Header, fmt.Errorf("gdd: decode provider response: %w", err)
	}
	return response.Header, nil
}

func encodeBasicToken(token string) string {
	return base64.StdEncoding.EncodeToString([]byte(":" + token))
}

func escapeRefPath(branch string) string {
	parts := strings.Split(branch, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

// ProviderStatusError reports one non-2xx provider response.
type ProviderStatusError struct {
	Status int
	Body   string
}

func (e *ProviderStatusError) Error() string {
	return fmt.Sprintf("gdd: provider responded %s: %s", strconv.Itoa(e.Status), e.Body)
}

func truncate(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	return value[:limit]
}
