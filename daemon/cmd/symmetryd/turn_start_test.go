package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/controltest"
)

func TestStartTurnReceiptMustBindTheRequestedTurnAndSeed(t *testing.T) {
	t.Parallel()
	const seed = `{"a":1}`
	valid := control.StartTurnReceipt{
		RunID: "run", TurnID: "turn", RedactionVersion: 2, CanonicalSeedJSON: seed, SeedSHA256: sha256Hex([]byte(seed)),
	}
	if err := validateStartTurnReceipt(&valid, "run", "turn", 2); err != nil {
		t.Fatalf("valid receipt refused: %v", err)
	}
	if err := validateStartTurnReceipt(nil, "run", "turn", 2); err == nil {
		t.Error("missing receipt accepted")
	}
	for name, mutate := range map[string]func(*control.StartTurnReceipt){
		"other run":             func(r *control.StartTurnReceipt) { r.RunID = "x" },
		"other turn":            func(r *control.StartTurnReceipt) { r.TurnID = "x" },
		"other redaction":       func(r *control.StartTurnReceipt) { r.RedactionVersion = 3 },
		"missing seed":          func(r *control.StartTurnReceipt) { r.CanonicalSeedJSON = "" },
		"missing digest":        func(r *control.StartTurnReceipt) { r.SeedSHA256 = "" },
		"digest of other bytes": func(r *control.StartTurnReceipt) { r.SeedSHA256 = sha256Hex([]byte("{}")) },
	} {
		receipt := valid
		mutate(&receipt)
		if err := validateStartTurnReceipt(&receipt, "run", "turn", 2); err == nil {
			t.Errorf("%s: receipt accepted", name)
		}
	}
}

// Every refusal before the child exists ends the writer through NoLaunchStop,
// with no OS evidence.
func TestRefusedTurnStartNeverLaunchesTheChild(t *testing.T) {
	t.Parallel()
	const secretSeed = `{"note":"ghp_123456789012345678901234567890123456"}`
	cases := []struct {
		name  string
		setup func(f *writerFixture)
		// starts is the number of StartTurn deliveries: an unreadable 2xx is
		// ambiguous and replayed once under the instance credential.
		starts int
		// cli and refusal describe a trusted CLI that is refused before
		// StartTurn; it would run the same script.
		cli     string
		refusal error
	}{
		{"unreadable receipt", func(f *writerFixture) {
			f.Handle("POST", "/api/v2/runs/"+f.spec.runID+"/turns", "",
				controltest.Script(controltest.JSON(200, map[string]any{})))
		}, 2, "", nil},
		{"redaction raced the admission", func(f *writerFixture) {
			f.Handle("POST", "/api/v2/runs/"+f.spec.runID+"/turns", "",
				controltest.Script(controltest.Error(409, gen.ErrorStaleRedactionVersion)))
		}, 1, "", nil},
		{"canonical seed would be altered by the scrubber", func(f *writerFixture) { f.spec.seed = secretSeed }, 1, "", nil},
		{"CLI that cannot take the seed", func(*writerFixture) {}, 0, "omp", harness.ErrSeedUnverified},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			f := newRunFixture(t, "writer")
			test.setup(f)
			marker := filepath.Join(t.TempDir(), "launched")
			script := agent{"write " + marker + " yes"}
			var argv []string
			if test.cli == "" {
				argv = script.argv(t)
			} else {
				argv = []string{test.cli, "--model", script.encode()}
			}
			_, err := f.runTurn(t, argv, nil)
			if err == nil || (test.refusal != nil && !errors.Is(err, test.refusal)) {
				t.Fatalf("err = %v", err)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("child was launched: %v", err)
			}
			starts := f.Calls("/turns")
			if len(starts) != test.starts {
				t.Fatalf("StartTurn deliveries = %d, want %d", len(starts), test.starts)
			}
			for i := 1; i < len(starts); i++ {
				replay := starts[i]
				if string(replay.Body) != string(starts[0].Body) || replay.Header.Get("Authorization") != "Bearer "+f.rt.token {
					t.Fatal("replay is not the identical request under the instance credential")
				}
			}
			end := f.end(t)
			if end.State != "failed" || !strings.HasPrefix(end.TransitionID, "prelaunch-") {
				t.Fatalf("end = %+v, want a failed prelaunch terminal", end)
			}
			var order []string
			for _, call := range f.Calls() {
				switch {
				case call.Path == end.Path:
					order = append(order, "end")
				case strings.HasSuffix(call.Path, "/no-launch-stop"):
					order = append(order, "no-launch-stop")
				case strings.HasSuffix(call.Path, "/release"):
					order = append(order, "release")
				}
			}
			if strings.Join(order, ",") != "end,no-launch-stop" || len(f.locks(t)) != 0 {
				t.Fatalf("settlement = %v, locks = %+v", order, f.locks(t))
			}
		})
	}
}

func TestChildReceivesOnlyTheSeedStartTurnReturned(t *testing.T) {
	t.Parallel()
	f := newRunFixture(t, "writer")
	f.spec.redaction, f.spec.seedRoomSeq = 4, 17
	// Stock Codex reads stdin to EOF before it dispatches, so a seed-bound launch
	// must not hold a pipe open.
	script := append(agent{"eof"}, codexTurn(`{"type":"item.completed","item":{"type":"agent_message","text":$SEED}}`)...)
	if _, err := f.runTurn(t, script.codex(), nil); err != nil {
		t.Fatal(err)
	}
	if body := f.published(t).Body; body != f.spec.seed {
		t.Fatalf("child read %q, want the canonical %q", body, f.spec.seed)
	}
	starts := f.Calls("/turns")
	if len(starts) != 1 {
		t.Fatalf("StartTurn calls = %d, want 1", len(starts))
	}
	var start control.StartTurnRequest
	if err := json.Unmarshal(starts[0].Body, &start); err != nil {
		t.Fatal(err)
	}
	admitted := f.published(t).ClaimID
	if start.SeedRoomSeq == nil || *start.SeedRoomSeq != 17 || start.RedactionVersion == nil || *start.RedactionVersion != 4 ||
		start.ClaimID != admitted || start.SteerMode != "unsupported" {
		t.Fatalf("StartTurn = %s", starts[0].Body)
	}
}
