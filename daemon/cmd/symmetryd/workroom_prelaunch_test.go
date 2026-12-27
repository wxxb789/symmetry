package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/worktreeid"
)

func TestStartTurnSeedScrubFailureSettlesBeforeChildLaunch(t *testing.T) {
	ctx := context.Background()
	repo := initWorkroomTestRepo(t)
	id, err := worktreeid.Resolve(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	codexWrapper := writeTestCodexWrapper(t, exe)
	marker := filepath.Join(t.TempDir(), "child-started")
	t.Setenv("SYMMETRY_CHILD_STARTED_FILE", marker)
	t.Setenv("SYMMETRY_TEST_HELPER_MODE", "consume_seed")

	const (
		runID      = "0193ad20-0000-7000-8000-0000000000d1"
		workroomID = "0193ad20-0000-7000-8000-0000000000d3"
		ctrlWT     = "0193ad20-0000-7000-8000-0000000000d4"
		claimID    = "0193ad20-0000-7000-8000-0000000000d5"
		instTok    = "sym_inst_r12_prelaunch_scrub_token_123456"
		runToken   = "sym_run_r12_prelaunch"
		runPath    = "/api/v2/runs/" + runID
	)
	const seed = `{"seeded_target_session_id":"` + instTok + `","redaction_version":0,"seed_room_seq":1}`
	var terminalCalls, noLaunchCalls atomic.Int32
	terminalIDs := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("content-type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == runPath+"/turns":
			var req control.StartTurnRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode StartTurn request: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(control.StartTurnReceipt{
				RunID: runID, TurnID: req.TurnID, RoomSeq: 1, StateVersion: 1,
				CanonicalSeedJSON: seed, SeedSHA256: sha256Hex([]byte(seed)),
			})
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, runPath+"/terminal/"):
			transitionID := strings.TrimPrefix(r.URL.Path, runPath+"/terminal/")
			if terminalCalls.Add(1) == 1 {
				terminalIDs <- transitionID
			}
			var body gen.TerminalTransition
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode terminal transition: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if body.State != "failed" || body.ClaimId != claimID || body.TransitionId != transitionID {
				t.Errorf("incorrect failed terminal transition: %+v", body)
			}
			if r.Header.Get("Authorization") != "Bearer "+runToken || r.Header.Get("Idempotency-Key") != transitionID {
				t.Error("terminal request did not use the run credential and transition idempotency key")
			}
			_ = json.NewEncoder(w).Encode(control.TerminalReceipt{
				RunID: runID, TransitionID: transitionID, State: "failed", Outcome: "accepted",
			})
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/worktree-claims/no-launch-stop"):
			noLaunchCalls.Add(1)
			if terminalCalls.Load() != 1 {
				t.Error("NoLaunchStop preceded prelaunch End")
			}
			_, _ = occupancyReadBody(t, w, r, "no-launch-stop")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"schema_version": "symmetry.v2.worktree_ack", "instance_id": testInstanceID,
				"worktree_id": ctrlWT, "local_worktree_id": id.WorktreeID,
				"state": "unclaimed", "lock_version": 2, "outcome": "released",
			})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	rt := newTestRuntime(t, srv, instTok)
	admitted := &control.AdmittedRun{
		RunID: runID, WorkroomID: workroomID, WorktreeID: ctrlWT, LocalWorktreeID: id.WorktreeID,
		TargetAgentProfile: "codex", AccessMode: "writer", ClaimID: claimID, RunToken: runToken, SeedRoomSeq: 1,
	}
	prepareAdmittedWriter(t, rt, admitted, repo)
	_, err = executeAdmittedTurn(ctx, rt, admitted, repo, "", "", []string{codexWrapper}, nil, nil, io.Discard)
	if err == nil || err.Error() != "start-turn canonical seed failed egress scrubbing" {
		t.Fatalf("expected original seed scrub failure, got %v", err)
	}
	if calls := terminalCalls.Load(); calls != 1 {
		t.Fatalf("terminal PUT calls = %d, want 1", calls)
	}
	if noLaunchCalls.Load() != 1 {
		t.Fatalf("NoLaunchStop calls = %d, want 1", noLaunchCalls.Load())
	}
	if got, want := <-terminalIDs, prelaunchTransitionID(runID); got != want {
		t.Fatalf("terminal transition ID = %q, want %q", got, want)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("child-start marker must be absent after seed scrub failure, stat error: %v", err)
	}
}
