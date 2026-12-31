package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func commandOutput(out string) gddReadOnlyExec {
	return func(context.Context, []string, string, ...string) ([]byte, error) { return []byte(out), nil }
}

func TestConfiguredExecutorsPassOnlyOnAPositiveVerdict(t *testing.T) {
	t.Parallel()
	gate := buildConfiguredGateExec([]string{"gate"})
	review := buildConfiguredReviewExec([]string{"review"})
	cases := []struct {
		name   string
		exec   stageExec
		output string
		pass   bool
	}{
		{"gate passed", gate, `{"passed":true}`, true},
		{"gate exit code only", gate, "all good", true},
		{"gate passed false without outcome", gate, `{"passed":false}`, false},
		{"gate failed outcome", gate, `{"passed":true,"outcome":"failed"}`, false},
		{"review approved", review, `{"verdict":"approved"}`, true},
		{"review rejected", review, `{"verdict":"changes_requested"}`, false},
		{"review without verdict", review, `{}`, false},
		{"review not JSON", review, "LGTM", false},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			result, err := test.exec(context.Background(), commandOutput(test.output), "", gddStageBinding{})
			if (err == nil) != test.pass {
				t.Fatalf("pass = %v, result %v, err %v", err == nil, result, err)
			}
			if !test.pass && result["passed"] == true && result["outcome"] == "passed" {
				t.Fatalf("failing result claims success: %v", result)
			}
		})
	}
}

func TestExecutorOutputIsReducedToACompactSchemaValidReceipt(t *testing.T) {
	t.Parallel()
	output := map[string]any{"verdict": "approved", "summary": strings.Repeat("s", 4096), "findings": []any{1, 2}}
	for i := range 100 {
		output[fmt.Sprint("extra_", i)] = i
	}
	raw, _ := json.Marshal(output)
	binding := gddStageBinding{SubjectOID: strings.Repeat("a", 40), CheckPolicySHA256: "p", BundleRevisionID: "b"}
	compact, err := buildConfiguredReviewExec([]string{"review"})(context.Background(), commandOutput(string(raw)), "", binding)
	if err != nil {
		t.Fatal(err)
	}
	if compact["findings_count"] != 2 || len(compact["summary"].(string)) != 1024 || compact["extra_0"] != nil {
		t.Fatalf("compact receipt = %v", compact)
	}
	envelope, _ := json.Marshal(map[string]any{
		"schema_version": "symmetry.v2.gdd_stage_receipt", "action_key": actionKeyFor("review"), "task_id": newUUID(),
		"stage": "review", "subject_commit_oid": binding.SubjectOID, "state": "succeeded", "remote_receipt": compact,
	})
	if err := validateStageReceiptSchema(envelope); err != nil {
		t.Fatal(err)
	}
}
