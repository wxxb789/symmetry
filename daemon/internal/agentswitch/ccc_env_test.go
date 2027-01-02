package agentswitch

import (
	"context"
	"strings"
	"testing"
)

// It is not parallel because the tokens must be ambient in the process
// environment. A git shell alias stands in for the CLI that ccc loads.
func TestCCCChildrenNeverSeePublicationCredentials(t *testing.T) {
	keys := []string{"SYMMETRY_GDD_AZURE_TOKEN", "SYMMETRY_GDD_ISOLATED_GIT_CONFIG", "GITHUB_TOKEN"}
	for _, key := range keys {
		t.Setenv(key, "secret-"+key)
	}
	t.Setenv("SYMMETRY_CCC_MARKER", "kept")
	out, err := ExecRunner{}.Run(context.Background(), t.TempDir(), "git", []string{"-c", "alias.dump=!env", "dump"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "SYMMETRY_CCC_MARKER=kept") {
		t.Fatalf("the child did not report its environment: %q", out)
	}
	for _, key := range keys {
		if strings.Contains(string(out), "secret-"+key) {
			t.Errorf("the child received %s", key)
		}
	}
}
