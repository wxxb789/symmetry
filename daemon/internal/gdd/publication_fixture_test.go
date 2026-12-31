package gdd

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/contracts"
)

const (
	subjectOID   = "1111111111111111111111111111111111111111"
	movedOID     = "2222222222222222222222222222222222222222"
	githubRemote = "https://github.com/acme/widgets.git"
	azureRemote  = "https://dev.azure.com/acme/platform/_git/repo-1"
	botLogin     = "symmetry-bot"
	frozenToken  = "frozen-publication-token"
	actionKey    = "publish:task-1:attempt-1"
	taskID       = "0193ad10-0000-7000-8000-0000000000aa"
)

// commandCall is one command observed by a fake runner.
type commandCall struct {
	name  string
	args  []string
	env   []string
	stdin string
}

func (c commandCall) envValue(key string) (string, bool) {
	for i := len(c.env) - 1; i >= 0; i-- {
		if name, value, ok := strings.Cut(c.env[i], "="); ok && name == key {
			return value, true
		}
	}
	return "", false
}

// fakeGit answers the git commands of a publication. It echoes the URL it is
// asked to resolve unless resolved is set.
type fakeGit struct {
	calls    []commandCall
	resolved *string
	pushErr  error
	origin   string
	observe  func(commandCall)
}

func (g *fakeGit) Run(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
	return g.RunWithEnv(ctx, dir, nil, nil, name, args...)
}

func (g *fakeGit) RunWithEnv(_ context.Context, _ string, env []string, _ io.Reader, name string, args ...string) ([]byte, error) {
	call := commandCall{name: name, args: slices.Clone(args), env: slices.Clone(env)}
	g.calls = append(g.calls, call)
	if g.observe != nil {
		g.observe(call)
	}
	switch {
	case slices.Contains(args, "--get-url"):
		if g.resolved != nil {
			return []byte(*g.resolved), nil
		}
		return []byte(args[len(args)-1] + "\n"), nil
	case slices.Contains(args, "push"):
		return nil, g.pushErr
	case slices.Contains(args, "config"):
		return []byte(g.origin + "\n"), nil
	}
	return nil, errors.New("unexpected command")
}

func (g *fakeGit) pushes() []commandCall {
	var pushes []commandCall
	for _, call := range g.calls {
		if slices.Contains(call.args, "push") {
			pushes = append(pushes, call)
		}
	}
	return pushes
}

type roundTrip func(*http.Request) (int, any)

func (f roundTrip) RoundTrip(request *http.Request) (*http.Response, error) {
	status, payload := f(request)
	if status == 0 {
		return nil, errors.New("connection reset")
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: status, Header: http.Header{}, Request: request, Body: io.NopCloser(strings.NewReader(string(raw)))}, nil
}

// fakePull is the provider-neutral content of one pull request.
type fakePull struct {
	head, base, repo, body, author, authorID string
	sha, state                               string
	merged, fork                             bool
}

func requestedPull() fakePull {
	return fakePull{
		head: "symmetry/task-1", base: "main", repo: "acme/widgets", body: "<!-- symmetry-action-key: " + actionKey + " -->",
		author: botLogin, sha: subjectOID, state: "open",
	}
}

// fakeGitHub serves the provider endpoints of one repository in memory.
type fakeGitHub struct {
	login        string
	existing     []fakePull
	created      fakePull // answer to the create call
	live         fakePull // answer to the live pull request read
	branchSHA    string
	createStatus int
	posts        int
	requests     int
	tokens       []string
}

func newFakeGitHub() *fakeGitHub {
	return &fakeGitHub{login: botLogin, created: requestedPull(), live: requestedPull(), branchSHA: subjectOID, createStatus: http.StatusCreated}
}

func (f *fakeGitHub) provider() *GitHubProvider {
	return &GitHubProvider{Token: "ambient-token", Client: &http.Client{Transport: roundTrip(f.serve)}}
}

func (p fakePull) github() map[string]any {
	pull := map[string]any{
		"number": 7, "state": p.state, "body": p.body,
		"user": map[string]any{"login": p.author},
		"head": map[string]any{"sha": p.sha, "ref": p.head, "repo": map[string]any{"full_name": p.repo}},
		"base": map[string]any{"ref": p.base, "repo": map[string]any{"full_name": p.repo}},
	}
	if p.merged {
		pull["merged_at"] = "2026-01-01T00:00:00Z"
	}
	return pull
}

func (f *fakeGitHub) serve(request *http.Request) (int, any) {
	f.requests++
	f.tokens = append(f.tokens, request.Header.Get("authorization"))
	path := request.URL.Path
	switch {
	case path == "/user":
		return 200, map[string]any{"login": f.login}
	case request.Method == http.MethodPost:
		f.posts++
		return f.createStatus, f.created.github()
	case strings.HasSuffix(path, "/pulls"):
		pulls := []any{}
		for _, pull := range f.existing {
			pulls = append(pulls, pull.github())
		}
		return 200, pulls
	case strings.Contains(path, "/pulls/"):
		return 200, f.live.github()
	case strings.Contains(path, "/git/ref/"):
		return 200, map[string]any{"ref": "refs/heads/symmetry/task-1", "object": map[string]any{"sha": f.branchSHA}}
	}
	return 404, nil
}

// fakeAzure serves the Azure DevOps endpoints of one repository in memory.
type fakeAzure struct {
	existing   []fakePull
	created    fakePull
	live       fakePull
	principal  string // unique name or id of the authenticated token
	refFilters []string
}

func (p fakePull) azure() map[string]any {
	createdBy := map[string]any{}
	if p.author != "" {
		createdBy["uniqueName"] = p.author
	}
	if p.authorID != "" {
		createdBy["id"] = p.authorID
	}
	pull := map[string]any{
		"pullRequestId": 7, "status": p.state, "description": p.body,
		"sourceRefName": "refs/heads/" + p.head, "targetRefName": "refs/heads/" + p.base,
		"createdBy": createdBy, "repository": map[string]any{"id": p.repo},
	}
	if p.fork {
		pull["forkSource"] = map[string]any{"repository": map[string]any{"id": "fork-repo", "project": map[string]any{"id": "fork-project"}}}
	}
	return pull
}

func (f *fakeAzure) provider() *AzureProvider {
	return &AzureProvider{Client: &http.Client{Transport: roundTrip(f.serve)}}
}

func (f *fakeAzure) serve(request *http.Request) (int, any) {
	path := request.URL.Path
	switch {
	case strings.HasSuffix(path, "/connectionData"):
		return 200, map[string]any{"authenticatedUser": map[string]any{"uniqueName": f.principal, "id": f.principal}}
	case request.Method == http.MethodPost:
		return 201, f.created.azure()
	case strings.HasSuffix(path, "/refs"):
		f.refFilters = append(f.refFilters, request.URL.Query().Get("filter"))
		return 200, map[string]any{"value": []any{map[string]any{"name": "refs/heads/symmetry/task-1", "objectId": subjectOID}}}
	case strings.HasSuffix(path, "/pullrequests"):
		pulls := []any{}
		for _, pull := range f.existing {
			pulls = append(pulls, pull.azure())
		}
		return 200, map[string]any{"value": pulls}
	case strings.HasSuffix(path, "/pullrequests/"+strconv.Itoa(7)):
		return 200, f.live.azure()
	}
	return 404, nil
}

func isolatedCredentials(remote string) *IsolatedCredentialConfig {
	return &IsolatedCredentialConfig{
		EnrolledAutomationInstance: true, ControlVerifiedCustody: true,
		Principal: botLogin, RemoteURL: remote, FrozenToken: frozenToken,
	}
}

// publicationRequest is a GitHub publication with verified isolated credentials.
func publicationRequest(t *testing.T) PublicationRequest {
	t.Helper()
	return PublicationRequest{
		TaskID: taskID, ActionKey: actionKey, Provider: ProviderGitHub,
		Scope:   Scope{Owner: "acme", Repo: "widgets"},
		WorkDir: t.TempDir(), Branch: "symmetry/task-1", BaseBranch: "main", SubjectOID: subjectOID,
		Title: "Task 1", Body: "Body", ExpectedAuthor: botLogin,
		CredentialProfile: CredentialIsolated, IsolatedCredentials: isolatedCredentials(githubRemote),
	}
}

func azurePublicationRequest(t *testing.T) PublicationRequest {
	t.Helper()
	req := publicationRequest(t)
	req.Provider = ProviderAzureDevOps
	req.Scope = Scope{Organization: "acme", Project: "platform", RepositoryID: "repo-1"}
	req.IsolatedCredentials = isolatedCredentials(azureRemote)
	return req
}

// publish runs one publication and holds its envelope to the wire contract.
func publish(t *testing.T, publisher Publisher, req PublicationRequest) (PublicationResult, error) {
	t.Helper()
	result, err := publisher.Publish(context.Background(), req)
	requireContractEnvelope(t, result.Envelope(req.TaskID, req.ActionKey, "publish", req.SubjectOID))
	return result, err
}

// requireContractEnvelope validates an envelope as it would appear on the wire.
func requireContractEnvelope(t *testing.T, envelope map[string]any) {
	t.Helper()
	raw, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	value, err := contracts.DecodeWireValue(raw)
	if err != nil {
		t.Fatal(err)
	}
	validator, err := contracts.Shared()
	if err != nil {
		t.Fatal(err)
	}
	if err := validator.Validate("gdd-publication-result", value); err != nil {
		t.Fatalf("envelope %s: %v", raw, err)
	}
}

func requireOutcome(t *testing.T, result PublicationResult, state, outcome string) {
	t.Helper()
	if result.State != state || result.Receipt["outcome"] != outcome {
		t.Fatalf("result = %s %v, want %s %s", result.State, result.Receipt, state, outcome)
	}
}
