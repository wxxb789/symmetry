package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/gdd"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/controltest"
)

type readOnlyRunner struct{ t *testing.T }

func (r readOnlyRunner) Run(_ context.Context, _, name string, args ...string) ([]byte, error) {
	r.t.Errorf("recovery ran a command: %s %v", name, args)
	return nil, fmt.Errorf("unexpected")
}

func TestPendingPublicationsAreReconciledByReadbackOnly(t *testing.T) {
	t.Parallel()
	p := newPlane(t)
	rt := p.newRuntime("member")
	subject, taskID, intentID := strings.Repeat("a", 40), newUUID(), newUUID()
	intent := map[string]any{
		"id": intentID, "schema_version": "symmetry.v2.gdd_stage_intent", "task_id": taskID, "mode_generation": 1,
		"stage": "publish", "subject_commit_oid": subject, "contract_rev": 1,
		"check_policy_sha256": sha256Hex([]byte(gddPolicy)), "bundle_revision_id": newUUID(),
		"action_key": actionKeyFor("publish"), "state": "potentially_issued",
		"destination": map[string]any{"provider": "github", "repository": "acme/core", "source_branch": "feature",
			"target_branch": "main", "expected_author": "bot"},
	}
	p.HandleJSON("GET", "/api/v2/gdd/intents/pending", "", 200, map[string]any{"intents": []any{intent}})
	p.Handle("POST", "/api/v2/gdd/intents/"+intentID+"/reconcile", "", controltest.Script(controltest.JSON(200, reconciledView(intent))))
	// The configured author differs from the persisted one: recovery trusts only
	// what was frozen with the intent.
	deps := automationDeps{runner: readOnlyRunner{t}, expectedAuthor: "someone-else", githubToken: "token",
		githubBaseURL: githubWithPull(t, subject, "feature", "main", "<!-- symmetry-action-key: "+actionKeyFor("publish")+" -->")}

	reconciled, err := pollAndReconcileGddIntents(testContext(t), rt, deps, 10)
	if err != nil || reconciled != 1 {
		t.Fatalf("reconciled %d: %v", reconciled, err)
	}
	var sent struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal(p.Calls("/reconcile")[0].Body, &sent); err != nil || sent.State != gdd.StateAlreadyIssued {
		t.Fatalf("reconcile state = %q %v", sent.State, err)
	}
}

func TestIsolatedCredentialsRequireControlAttestedCustody(t *testing.T) {
	t.Parallel()
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("isolated-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	provider, principal, fingerprint := "github", "bot", sha256Hex([]byte("isolated-token"))
	other := "intruder"
	cases := map[string]struct {
		verified               bool
		principal, fingerprint *string
		want                   gdd.CredentialProfile
	}{
		"attested":            {true, &principal, &fingerprint, gdd.CredentialIsolated},
		"local config only":   {false, &principal, &fingerprint, gdd.CredentialSharedPersonal},
		"missing fingerprint": {true, &principal, nil, gdd.CredentialSharedPersonal},
		"wrong principal":     {true, &other, &fingerprint, gdd.CredentialSharedPersonal},
		"other token":         {true, &principal, &other, gdd.CredentialSharedPersonal},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			deps := automationDeps{githubToken: "shared", isolatedConfig: &gdd.IsolatedCredentialConfig{
				EnrolledAutomationInstance: true, Provider: gdd.ProviderGitHub, Principal: principal,
				RemoteURL: "https://github.com/acme/core.git", TokenFilePath: tokenFile,
			}}
			repository, source, target := "acme/core", "feature", "main"
			intent := control.GddIntentProjection{
				TaskID: newUUID(), ActionKey: "gdd-action-publish", SubjectCommitOID: strings.Repeat("a", 40),
				Destination: &control.GddIntentDestination{Provider: provider, Repository: &repository,
					SourceBranch: &source, TargetBranch: &target, ExpectedAuthor: &principal},
				IsolatedVCSCustodyVerified: test.verified, IsolatedVCSProvider: &provider,
				IsolatedVCSPrincipal: test.principal, IsolatedVCSCredentialFingerprint: test.fingerprint,
			}
			request, client, ok := buildPublishRequest(context.Background(), nil, intent, "", deps)
			if !ok || request.CredentialProfile != test.want {
				t.Fatalf("profile = %q ok=%v, want %q", request.CredentialProfile, ok, test.want)
			}
			token := client.(*gdd.GitHubProvider).Token
			if isolated := test.want == gdd.CredentialIsolated; (token == "isolated-token") != isolated {
				t.Fatalf("provider token = %q", token)
			}
		})
	}
}

func reconciledView(intent map[string]any) map[string]any {
	view := map[string]any{"state": "succeeded", "outcome": "accepted"}
	for key, value := range intent {
		if _, set := view[key]; !set && key != "destination" {
			view[key] = value
		}
	}
	return view
}
