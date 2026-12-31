package providers_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/copilot"
)

func TestReassemblingATranscriptYieldsIdenticalContiguousTurns(t *testing.T) {
	t.Parallel()
	transcript, err := os.ReadFile(filepath.Join("..", "..", "harness", "adapters", "copilot", "testdata", "events-session.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	path := filepath.Join(root, copilotSession, "events.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, transcript, 0o600); err != nil {
		t.Fatal(err)
	}
	var runs [2][]string
	for i := range runs {
		e := newEnv(t, root)
		e.auth.origin = "symmetry_run"
		e.sync(only(copilot.Collector()))
		for n, turn := range e.wire.turns {
			if turn.TurnSeq != n+1 {
				t.Fatalf("turn_seq %d at %d", turn.TurnSeq, n)
			}
		}
		runs[i] = e.wire.attempts
	}
	if len(runs[0]) == 0 || !slices.Equal(runs[0], runs[1]) {
		t.Fatal("reassembly changed the upload")
	}
}
