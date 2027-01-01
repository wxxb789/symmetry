package control_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/control"
)

const (
	authConfigBody = `{"schema_version":"symmetry.v2.auth_config",` +
		`"authority_url":"https://login.microsoftonline.com/0193ad10-0000-7000-8000-000000000001/v2.0",` +
		`"client_id":"0193ad10-0000-7000-8000-000000000001","tenant_id":"0193ad10-0000-7000-8000-000000000001",` +
		`"browser_scopes":["openid"],"enroll_scope":"api://0193ad10-0000-7000-8000-000000000001/Instance.Enroll"}`
	terminalReceiptBody = `{"run_id":"` + runID + `","transition_id":"transition-1","state":"succeeded","replayed":false,"outcome":"accepted"}`
)

// A 2xx body outside its response schema is never used.
func TestResponsesAreValidatedStrictly(t *testing.T) {
	t.Parallel()
	calls := map[string]struct {
		valid string
		call  func(*control.Client) error
	}{
		"auth config": {authConfigBody, func(c *control.Client) error { _, err := c.AuthConfig(ctx); return err }},
		"terminal receipt": {terminalReceiptBody, func(c *control.Client) error {
			_, err := c.SubmitTerminal(ctx, "run-token", runID, "transition-1", terminalBody("transition-1"))
			return err
		}},
	}
	for name, endpoint := range calls {
		must(t, endpoint.call(replying(t, 200, endpoint.valid)))
		first := endpoint.valid[:strings.Index(endpoint.valid, ",")+1]
		for defect, body := range map[string]string{
			"trailing data":  endpoint.valid + `{}`,
			"duplicate key":  first + endpoint.valid[1:],
			"missing field":  "{" + strings.TrimPrefix(endpoint.valid, first),
			"null field":     "{" + first[1:strings.Index(first, ":")+1] + "null," + strings.TrimPrefix(endpoint.valid, first),
			"unknown field":  `{"surprise":1,` + endpoint.valid[1:],
			"empty document": ``,
		} {
			err := endpoint.call(replying(t, 200, body))
			var failure *control.ProtocolError
			if !errors.As(err, &failure) || !failure.AmbiguousResponse {
				t.Errorf("%s with %s: err = %v, want an ambiguous response", name, defect, err)
			}
		}
	}
}

// Control replays create for an intent that has already settled, receipt included.
func TestSettledIntentReplayDecodesWithItsReceipt(t *testing.T) {
	t.Parallel()
	body := `{"id":"` + runID + `","schema_version":"symmetry.v2.gdd_stage_intent","task_id":"` + runID + `",` +
		`"mode_generation":1,"stage":"publish","subject_commit_oid":"` + strings.Repeat("a", 40) + `",` +
		`"contract_rev":1,"check_policy_sha256":"` + strings.Repeat("b", 64) + `","bundle_revision_id":"` + runID + `",` +
		`"action_key":"gdd:stage:publish:1","state":"succeeded","outcome":"replayed",` +
		`"remote_receipt":{"provider":"github","pr_number":7}}`
	intent, err := replying(t, 200, body).CreateGddIntent(ctx, "instance-token", control.CreateGddIntentRequest{
		TaskID: runID, ModeGeneration: 1, Stage: "review", SubjectCommitOID: strings.Repeat("a", 40),
		ContractRev: 1, CheckPolicySHA256: strings.Repeat("b", 64), BundleRevisionID: &[]string{runID}[0],
	})
	must(t, err)
	if intent.State != "succeeded" || intent.RemoteReceipt["provider"] != "github" {
		t.Fatalf("intent = %+v", intent)
	}
}
