package main

import (
	"encoding/json"
	"os"
	"testing"
)

func TestPreviewDigestMatchesTheSharedContractCases(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("../../../contracts/fixtures/preview/cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Cases []struct {
			Name   string            `json:"name"`
			Fields map[string]string `json:"fields"`
			Want   string            `json:"preview_sha256"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &fixture); err != nil || len(fixture.Cases) == 0 {
		t.Fatalf("cases: %v", err)
	}
	for _, test := range fixture.Cases {
		var fields []string
		for _, key := range []string{"artifact_id", "target_path", "content_sha256", "base_content_sha256", "unified_diff", "managed_patch"} {
			fields = append(fields, test.Fields[key])
		}
		if got := previewSHA256(fields); got != test.Want {
			t.Errorf("%s: %s, want %s", test.Name, got, test.Want)
		}
	}
}
