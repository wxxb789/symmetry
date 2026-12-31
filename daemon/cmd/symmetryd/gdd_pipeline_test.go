package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/outbox"
)

// githubWithPull serves one already published pull request for subject.
func githubWithPull(t *testing.T, subject, source, target, body string) string {
	t.Helper()
	pull := map[string]any{
		"number": 1, "state": "open", "body": body, "user": map[string]any{"login": "bot"},
		"html_url": "https://github.invalid/acme/core/pull/1",
		"head":     map[string]any{"ref": source, "sha": subject, "repo": map[string]any{"full_name": "acme/core"}},
		"base":     map[string]any{"ref": target, "repo": map[string]any{"full_name": "acme/core"}},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var response any = pull
		switch {
		case r.Method != http.MethodGet:
			t.Errorf("readback issued a write: %s %s", r.Method, r.URL.Path)
		case strings.HasSuffix(r.URL.Path, "/pulls"):
			response = []any{pull}
		case strings.Contains(r.URL.Path, "/git/ref/"):
			response = map[string]any{"ref": "refs/heads/" + source, "object": map[string]any{"sha": subject}}
		}
		_ = json.NewEncoder(w).Encode(response)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func TestStagePipelineCarriesTheWritersCommitAndBaseBranchForward(t *testing.T) {
	t.Parallel()
	f := newGddFixture(t)
	ctx := testContext(t)
	deps := f.deps()
	deps.consentedPaths = []string{"feature.txt"}
	deps.implementCmd = agent{"write feature.txt one"}.argv(t)
	deps.simplifyCmd = agent{}.argv(t)
	seeded := f.repo.Head(t)

	// Writers: each freezes the HEAD it left behind, settles and releases, so the
	// next writer can be admitted on the same worktree.
	var subject string
	for _, stage := range []string{"implement", "simplify"} {
		sr, spec := f.request(stage, map[string]any{"subject_commit_oid": seeded})
		if err := executeGddStageRequest(ctx, f.rt, deps, sr); err != nil {
			t.Fatalf("%s: %v", stage, err)
		}
		head := f.repo.Head(t)
		if head == seeded {
			t.Fatalf("%s: writer output was not checkpointed", stage)
		}
		freeze := f.Calls("/gdd/runs/" + spec.runID + "/freeze-subject")
		if len(freeze) != 1 || !strings.Contains(string(freeze[0].Body), head) {
			t.Fatalf("%s: freeze-subject = %v, want HEAD %s", stage, freeze, head)
		}
		if got := f.effects(t, stage); len(got) != 1 || got[0].State != "succeeded" || got[0].Subject != head {
			t.Fatalf("%s: effect receipts = %+v", stage, got)
		}
		terminals := f.terminalsOf(spec.runID)
		wantID := outbox.EffectTerminalID(actionKeyFor(stage), spec.runID, "succeeded")
		if len(terminals) != 1 || terminals[0].State != "succeeded" || terminals[0].TransitionID != wantID {
			t.Fatalf("%s: terminals = %+v, want one succeeded %s", stage, terminals, wantID)
		}
		if locks, err := f.rt.store.WorktreeLocks(ctx); err != nil || len(locks) != 0 {
			t.Fatalf("%s: writer lock retained: %+v %v", stage, locks, err)
		}
		subject = head
	}
	var order []string
	for _, call := range f.Calls() {
		switch {
		case strings.HasSuffix(call.Path, "/admit") && strings.Contains(call.Path, "/workrooms/"):
			order = append(order, "admit")
		case strings.HasSuffix(call.Path, "/diff"):
			order = append(order, "diff")
		case strings.Contains(call.Path, "/terminal/"):
			order = append(order, "end")
		case strings.HasSuffix(call.Path, "/release"):
			order = append(order, "release")
		}
	}
	if want := "admit,diff,end,release"; strings.Join(order, ",") != want+","+want {
		t.Fatalf("writer call order = %v", order)
	}

	// Read-only stages and publication work on that commit.
	seed := map[string]any{"subject_commit_oid": subject, "base_branch": "release", "source_branch": "feature"}
	var seen []string
	record := func(name string, result map[string]any) stageExec {
		return func(_ context.Context, _ gddReadOnlyExec, _ string, binding gddStageBinding) (map[string]any, error) {
			seen = append(seen, name+" "+binding.SubjectOID)
			return result, nil
		}
	}
	deps.reviewExec = record("review", map[string]any{"verdict": "approved"})
	deps.gateExec = record("gates", map[string]any{"passed": true, "outcome": "passed"})
	deps.providerKind, deps.expectedAuthor, deps.githubToken = "github", "bot", "token"
	seed["repository"] = "acme/core"
	deps.githubBaseURL = githubWithPull(t, subject, "feature", "release",
		fmt.Sprintf("<!-- symmetry-action-key: %s -->", actionKeyFor("publish")))
	for _, stage := range []string{"review", "gates", "publish"} {
		sr, spec := f.request(stage, seed)
		if err := executeGddStageRequest(ctx, f.rt, deps, sr); err != nil {
			t.Fatalf("%s: %v", stage, err)
		}
		if got := f.effects(t, stage); len(got) != 1 || got[0].Subject != subject {
			t.Fatalf("%s: effect receipts = %+v", stage, got)
		}
		if got := f.terminalsOf(spec.runID); len(got) != 1 || got[0].State != "succeeded" {
			t.Fatalf("%s: terminals = %+v", stage, got)
		}
	}
	if want := "review " + subject + ",gates " + subject; strings.Join(seen, ",") != want {
		t.Fatalf("executors saw %v", seen)
	}
	intents := f.Calls("/api/v2/gdd/intents")
	var publish control.CreateGddIntentRequest
	for _, call := range intents {
		var create control.CreateGddIntentRequest
		if call.Path == "/api/v2/gdd/intents" && json.Unmarshal(call.Body, &create) == nil && create.Stage == "publish" {
			publish = create
		}
	}
	if publish.SubjectCommitOID != subject || publish.Destination == nil || derefString(publish.Destination.TargetBranch) != "release" {
		t.Fatalf("publish intent = %+v", publish)
	}
}
