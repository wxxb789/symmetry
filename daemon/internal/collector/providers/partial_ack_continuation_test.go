package providers_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

func TestPendingToolCallSurvivesAPartialAckReadmission(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	write(t, root, "a.go")
	read := func(id string) obj { return toolUse(id, "Read", obj{"file_path": "a.go"}) }
	var records []obj
	for i := range 98 {
		records = append(records, claude("s", root, "user", fmt.Sprint("m", i)))
	}
	records = append(records,
		claude("s", root, "assistant", []obj{read("t99"), read("t100")}), // closes batch 1
		claude("s", root, "user", []obj{toolResult("t100", "VERIFIED")}),
		claude("s", root, "assistant", []obj{read("t102"), {"type": "text", "text": "after"}}))
	write(t, root, "s/claude.jsonl", records...)

	e := newEnv(t, root)
	e.wire.fail = func(n int) error {
		if n == 2 {
			return errors.New("lost")
		}
		return nil
	}
	if err := e.engine().Sync(context.Background()); err == nil {
		t.Fatal("second batch must fail")
	}
	// The unknown outcome is resolved by a definitive rejection, then the
	// binding changes and the source is readmitted.
	e.wire.fail = nil
	stages, err := e.store.ListOutbox(context.Background())
	if err != nil || len(stages) != 1 || stages[0].Acked != 1 {
		t.Fatalf("stages: %d %v", len(stages), err)
	}
	if err := e.store.ClearOutboxInFlight(context.Background(), stages[0].SourceID, stages[0].StageID); err != nil {
		t.Fatal(err)
	}
	e.auth.rebind("team/new")
	if err := e.engine().Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.auth.revoked = false
	e.sync()

	if len(e.wire.turns) != 103 {
		t.Fatalf("turns = %d, want 103", len(e.wire.turns))
	}
	if got := e.wire.turns[100].ContentText; got != "VERIFIED" {
		t.Fatalf("result after readmission = %q", got)
	}
	calls := 0
	for _, turn := range e.wire.turns {
		if strings.HasPrefix(turn.NativeEntryID, "t102") {
			calls++
		}
	}
	if calls != 1 {
		t.Fatalf("tool call of the atomic record sent %d times", calls)
	}
}

// Deferred fallbacks and snapshot rows have their own partial watermarks.
func TestDeferredAndSnapshotSourcesResumeAfterAPartialAck(t *testing.T) {
	t.Parallel()
	for name, seed := range map[string]func(t *testing.T, root string){
		"deferred fallbacks": func(t *testing.T, root string) {
			records := []obj{codexMeta("s", root), codexTurn("t1")}
			for i := range 150 {
				records = append(records, codexEvent(fmt.Sprint("m", i), ""))
			}
			write(t, root, "s/codex.jsonl", records...)
		},
		"snapshot rows": func(t *testing.T, root string) {
			var records []obj
			for i := range 150 {
				row := openCodeRow(fmt.Sprintf("r%03d", i), "user", obj{"text": fmt.Sprint("m", i)})
				row["directory"] = root
				records = append(records, row)
			}
			write(t, root, "opencode/o.jsonl", records...)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			seed(t, root)
			e := newEnv(t, root)
			e.wire.fail = func(n int) error {
				if n == 2 {
					return &collector.PermanentRejectError{Reason: "rejected"}
				}
				return nil
			}
			if err := e.engine().Sync(context.Background()); !collector.IsTerminalReject(err) {
				t.Fatalf("Sync: %v", err)
			}
			e.wire.fail = nil
			e.auth.rebind("team/new")
			if err := e.engine().Flush(context.Background()); err != nil {
				t.Fatal(err)
			}
			e.auth.revoked = false
			e.sync()
			sent := map[string]int{}
			for i, turn := range e.wire.turns {
				sent[turn.ContentText]++
				if turn.TurnSeq != i+1 {
					t.Fatalf("turn_seq %d at %d", turn.TurnSeq, i)
				}
			}
			if len(e.wire.turns) != 150 || len(sent) != 150 {
				t.Fatalf("sent %d turns, %d distinct", len(e.wire.turns), len(sent))
			}
		})
	}
}
