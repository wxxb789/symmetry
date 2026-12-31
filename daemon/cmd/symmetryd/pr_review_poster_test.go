package main

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/gdd"
)

// fakeGh answers the `gh api` calls of the review poster in process.
type fakeGh struct {
	login, commit string
	posted        []string
}

func (g *fakeGh) Run(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
	return g.RunWithEnv(ctx, dir, nil, nil, name, args...)
}

func (g *fakeGh) RunWithEnv(_ context.Context, _ string, _ []string, stdin io.Reader, _ string, args ...string) ([]byte, error) {
	if strings.Contains(strings.Join(args, " "), " user ") {
		return []byte(g.login), nil
	}
	body, _ := io.ReadAll(stdin)
	g.posted = append(g.posted, string(body))
	return []byte(`{"id":5,"commit_id":"` + g.commit + `","user":{"login":"` + g.login + `"}}`), nil
}

func TestPosterAdmitsPostsAsTheExpectedActorAndReportsAReceipt(t *testing.T) {
	t.Parallel()
	const secret = "ghp_123456789012345678901234567890123456"
	p := newPlane(t)
	rt := p.newRuntime("automation")
	requestID, taskID, commit := newUUID(), newUUID(), strings.Repeat("2", 40)
	const actionKey = "prreview:submit:0f4c2a91"
	p.HandleJSON("GET", "/api/v2/pr-reviews/pending", "", 200, map[string]any{"requests": []any{map[string]any{
		"id": requestID, "task_id": taskID, "action_key": actionKey, "provider": "github",
		"repository": "acme/core", "pr_number": 19, "state": "pending",
	}}})
	p.HandleJSON("POST", "/api/v2/pr-reviews/"+requestID+"/admit", "pr-review-admit-request", 200, map[string]any{
		"schema_version": "symmetry.v2.pr_review_submission", "task_id": taskID, "request_id": requestID,
		"action_key": actionKey, "admission_disposition": "fresh", "provider": "github", "repository": "acme/core",
		"expected_actor": "poster-bot", "pr_number": 19, "commit_oid": commit, "event": "COMMENT",
		"body_markdown": "one finding",
	})
	p.HandleJSON("PUT", "/api/v2/receipts/pr-reviews/"+actionKey, "gdd-publication-result", 200,
		map[string]any{"id": actionKey, "kind": "pr_review_poster", "outcome": "accepted", "state": "succeeded"})

	// A registered secret that reaches the receipt must not leave the host.
	if err := rt.boundary.Register([]string{secret}); err != nil {
		t.Fatal(err)
	}
	gh := &fakeGh{login: "poster-bot", commit: commit}
	processed, err := pollAndPostPrReviews(testContext(t), rt, automationDeps{runner: gh, githubToken: secret}, 10)
	if err != nil || processed != 1 {
		t.Fatalf("processed %d: %v", processed, err)
	}
	if len(gh.posted) != 1 || !strings.Contains(gh.posted[0], "symmetry-action-key: "+actionKey) {
		t.Fatalf("posted = %v", gh.posted)
	}
	receipts := p.Calls("/receipts/pr-reviews/")
	if len(receipts) != 1 || !strings.Contains(string(receipts[0].Body), `"succeeded"`) ||
		strings.Contains(string(receipts[0].Body), secret) {
		t.Fatalf("receipts = %v", receipts)
	}
}

func TestOnlyAnAutomationInstancePostsReviews(t *testing.T) {
	t.Parallel()
	p := newPlane(t)
	_, err := pollAndPostPrReviews(testContext(t), p.newRuntime("member"), automationDeps{runner: gdd.ExecRunner{}}, 10)
	if err == nil || len(p.Calls()) != 0 {
		t.Fatalf("member instance polled Control: err=%v calls=%v", err, p.Calls())
	}
}

func TestSingleItemPollsAlternateQueuePreferenceAcrossProcesses(t *testing.T) {
	t.Parallel()
	p := newPlane(t)
	rt := p.newRuntime("automation")
	p.HandleJSON("GET", "/api/v2/pr-reviews/pending", "", 200, map[string]any{"requests": []any{}})
	poll := func(rt *daemonRuntime) {
		t.Helper()
		if _, err := pollAndPostPrReviews(testContext(t), rt, automationDeps{}, 1); err != nil {
			t.Fatal(err)
		}
	}
	poll(rt)
	poll(rt)
	// A later one-shot process has only state.db to go by.
	poll(bindRuntime(t, rt.store, rt.enrollment, rt.token))
	var got []string
	for _, call := range p.Calls("/pr-reviews/pending") {
		_, prefer, _ := strings.Cut(call.Header.Get(queryHeader), "prefer=")
		got = append(got, prefer)
	}
	if strings.Join(got, ",") != "fresh,readback,fresh" {
		t.Fatalf("prefer = %v", got)
	}
}

// envDumpGh runs a child that reports its environment through the production
// runner, with the env the Poster pinned for `gh`.
type envDumpGh struct {
	fakeGh
	argv    []string
	listing []byte
}

func (g *envDumpGh) RunWithEnv(ctx context.Context, dir string, env []string, _ io.Reader, _ string, _ ...string) ([]byte, error) {
	out, err := treeExecRunner{}.RunWithEnv(ctx, dir, env, nil, g.argv[0], g.argv[1:]...)
	g.listing = out
	return []byte("[]"), err
}

// It is not parallel because the tokens must be ambient in the daemon.
func TestPosterCommandReceivesOnlyItsPinnedToken(t *testing.T) {
	for _, key := range vcsTokenKeys {
		t.Setenv(key, "ambient")
	}
	gh := &envDumpGh{argv: agent{"env"}.argv(t)}
	// A replayed admission only reads back, so one `gh` call runs.
	_, err := gdd.Poster{Runner: gh, GitHubToken: "pinned"}.Submit(testContext(t), gdd.PosterSubmission{
		ActionKey: "prreview:submit:0f4c2a91", Provider: gdd.ProviderGitHub, Repository: "acme/core", Number: 19,
		CommitOID: strings.Repeat("2", 40), Body: "finding", AdmissionDisposition: gdd.DispositionReplayReadbackOnly,
	})
	keys := envKeys(gh.listing)
	if keys["GH_TOKEN"] != "pinned" {
		t.Fatalf("GH_TOKEN = %q (submit: %v)", keys["GH_TOKEN"], err)
	}
	for _, key := range vcsTokenKeys {
		if _, present := keys[key]; present && key != "GH_TOKEN" {
			t.Errorf("gh received %s", key)
		}
	}
}
