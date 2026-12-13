package agentswitch

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// The stock ccc ContinueResult uses nested states and an array of loss categories.
const stockCCCReport = `{
  "upstream_revision":"fixture",
  "target":"codex",
  "conversion":{"state":"converted","format":"codex","dry_run":false,
    "losses":[{"category":"reasoning_text","count":1,"disposition":"omitted"}]},
  "target_session":{"provider":"codex","session_id":"native-target"},
  "installation":{"state":"installed"},
  "verification":{"structure":{"state":"verified"},"load":{"state":"verified","thread_id":"native-target"},
    "resume":{"state":"not-requested"}}
}`

func TestCCCStockReport(t *testing.T) {
	processErr := errors.New("ccc exited with status 1")
	withoutLoad := strings.Replace(stockCCCReport, `"load":{"state":"verified"`, `"load":{"state":"not-verified"`, 1)
	for _, tc := range []struct {
		name   string
		output string
		runErr error
		want   Conversion
		err    error
	}{
		{"loaded", stockCCCReport, nil, Conversion{
			Converted: true, Installed: true, Loaded: true, SeededTargetSession: "native-target",
		}, nil},
		{"exit zero without load", withoutLoad, nil, Conversion{
			Converted: true, Installed: true, SeededTargetSession: "native-target",
		}, nil},
		{"structured refusal", `{"state":"no-transferable-conversation","detail":"no dialogue"}`,
			processErr, Conversion{}, ErrNoTransferableConversation},
		{"late failure retains partial evidence", withoutLoad, processErr, Conversion{
			Converted: true, Installed: true, SeededTargetSession: "native-target",
		}, processErr},
		{"invalid output preserves process error", "not JSON", processErr, Conversion{}, processErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := Client{Runner: &fakeRunner{output: []byte(tc.output), runErr: tc.runErr},
				Binary: "ccc", Timeout: time.Second}
			got, err := client.Continue(context.Background(), t.TempDir(), Source{Provider: "claude_code", ID: "source"}, "codex", "/staging")
			if !errors.Is(err, tc.err) || got != tc.want {
				t.Fatalf("Continue = %+v, %v; want %+v, %v", got, err, tc.want, tc.err)
			}
		})
	}
}

func TestCCCEvidencedRejectsLegacyClaudeAlias(t *testing.T) {
	client := Client{Runner: &fakeRunner{}, Binary: "ccc", Timeout: time.Second}
	if client.Available("claude") {
		t.Fatal("legacy claude alias must not be accepted as a canonical ccc target")
	}
	if client.SupportsPair("claude", "codex") || client.SupportsPair("codex", "claude") {
		t.Fatal("legacy claude alias must not be accepted in ccc direction pairs")
	}
	if !client.Available("claude_code") || !client.SupportsPair("claude_code", "codex") {
		t.Fatal("canonical claude_code must remain an evidenced ccc target")
	}
}
