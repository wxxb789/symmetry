package gdd

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

const (
	posterActor = "poster-bot"
	posterToken = "poster-token"
)

// fakeCLI answers the gh and az commands of the poster.
type fakeCLI struct {
	login    string
	review   map[string]any // answer to the review POST
	loseAck  bool
	reviews  []map[string]any // reviews the provider holds
	calls    []commandCall
	posts    int
	azTokens int
}

func (f *fakeCLI) Run(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
	return f.RunWithEnv(ctx, dir, nil, nil, name, args...)
}

func (f *fakeCLI) RunWithEnv(_ context.Context, _ string, env []string, stdin io.Reader, name string, args ...string) ([]byte, error) {
	call := commandCall{name: name, args: slices.Clone(args), env: slices.Clone(env)}
	if stdin != nil {
		raw, err := io.ReadAll(stdin)
		if err != nil {
			return nil, err
		}
		call.stdin = string(raw)
	}
	f.calls = append(f.calls, call)
	switch {
	case name == "az":
		f.azTokens++
		return []byte("azure-bearer\n"), nil
	case slices.Contains(args, "user"):
		return []byte(f.login + "\n"), nil
	case slices.Contains(args, "POST"):
		f.posts++
		var sent map[string]any
		if err := json.Unmarshal([]byte(call.stdin), &sent); err != nil {
			return nil, err
		}
		f.reviews = append(f.reviews, map[string]any{
			"id": 11, "body": sent["body"], "commit_id": sent["commit_id"], "user": map[string]any{"login": f.login},
		})
		if f.loseAck {
			return nil, errors.New("connection reset")
		}
		return json.Marshal(f.review)
	case slices.Contains(args, "GET"):
		return json.Marshal(f.reviews)
	}
	return nil, errors.New("unexpected command")
}

func newFakeCLI() *fakeCLI {
	return &fakeCLI{login: posterActor, review: map[string]any{
		"id": 11, "commit_id": subjectOID, "user": map[string]any{"login": posterActor},
	}}
}

// fakeAzureThreads serves the connectionData and PR thread endpoints.
type fakeAzureThreads struct {
	principal map[string]any
	thread    map[string]any // answer to the thread POST
	posted    []*http.Request
	bodies    []string
	requests  int
}

func azureThread(author map[string]any, iteration int) map[string]any {
	thread := map[string]any{"id": 21, "comments": []any{map[string]any{"author": author}}}
	if iteration > 0 {
		thread["pullRequestThreadContext"] = map[string]any{"iterationContext": map[string]any{
			"firstComparingIteration": iteration, "secondComparingIteration": iteration,
		}}
	}
	return thread
}

func newFakeAzureThreads() *fakeAzureThreads {
	author := map[string]any{"uniqueName": posterActor}
	return &fakeAzureThreads{principal: author, thread: azureThread(author, 3)}
}

func (f *fakeAzureThreads) serve(request *http.Request) (int, any) {
	f.requests++
	switch {
	case strings.HasSuffix(request.URL.Path, "/connectionData"):
		return 200, map[string]any{"authenticatedUser": f.principal}
	case request.Method == http.MethodPost:
		raw, _ := io.ReadAll(request.Body)
		f.posted, f.bodies = append(f.posted, request), append(f.bodies, string(raw))
		return 200, f.thread
	}
	return 404, nil
}

func githubSubmission() PosterSubmission {
	return PosterSubmission{
		TaskID: taskID, ActionKey: actionKey, Provider: ProviderGitHub, Repository: "acme/widgets",
		ExpectedActor: posterActor, Number: 7, CommitOID: subjectOID, Body: "Looks good.",
	}
}

func azureSubmission() PosterSubmission {
	sub := githubSubmission()
	sub.Provider, sub.Repository = ProviderAzureDevOps, ""
	sub.Organization, sub.Project, sub.RepositoryID, sub.IterationID = "acme", "platform", "repo-1", 3
	return sub
}

func newPoster(t *testing.T, cli *fakeCLI, azure *fakeAzureThreads) Poster {
	t.Helper()
	poster := Poster{Runner: cli, Journal: statetest.Open(t), GitHubToken: posterToken}
	if azure != nil {
		poster.HTTPClient = &http.Client{Transport: roundTrip(azure.serve)}
	}
	return poster
}

// submit posts and holds the envelope to the wire contract.
func submit(t *testing.T, poster Poster, sub PosterSubmission) (map[string]any, map[string]any, error) {
	t.Helper()
	envelope, err := poster.Submit(context.Background(), sub)
	if envelope == nil {
		t.Fatalf("no envelope: %v", err)
	}
	requireContractEnvelope(t, envelope)
	return envelope, envelope["remote_receipt"].(map[string]any), err
}
