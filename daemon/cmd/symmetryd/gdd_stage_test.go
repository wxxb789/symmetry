package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Every admitted stage Run that fails is settled exactly once, and a failure
// after intent admission also leaves a failed effect receipt without raw output.
func TestFailedStageSettlesItsRunExactlyOnce(t *testing.T) {
	t.Parallel()
	type failure struct {
		stage   string
		breakIt func(f *gddFixture, deps *automationDeps)
		// code is the failed receipt's failure_code; empty means the failure
		// precedes intent admission.
		code string
	}
	ran := func(t *testing.T) stageExec {
		return func(context.Context, gddReadOnlyExec, string, gddStageBinding) (map[string]any, error) {
			t.Error("executor ran despite an unverified binding")
			return nil, nil
		}
	}
	cases := map[string]failure{
		"review without an executor": {stage: "review", breakIt: func(_ *gddFixture, d *automationDeps) { d.reviewExec = nil }},
		"gates without an executor":  {stage: "gates", breakIt: func(_ *gddFixture, d *automationDeps) { d.gateExec = nil }},
		"local policy differs from the frozen digest": {stage: "gates", breakIt: func(_ *gddFixture, d *automationDeps) {
			d.checkPolicyBytes, d.gateExec = []byte("{}"), ran(t)
		}},
		"frozen bundle revision is unavailable": {stage: "review", breakIt: func(_ *gddFixture, d *automationDeps) {
			d.activeBundleRevID, d.reviewExec = "", ran(t)
		}},
		"source checkout is dirty": {stage: "gates", code: "gates_command_failed", breakIt: func(f *gddFixture, _ *automationDeps) {
			f.repo.Write(t, "drift.txt", "x")
		}},
		"executor error": {stage: "gates", code: "gates_command_failed", breakIt: func(_ *gddFixture, d *automationDeps) {
			d.gateExec = verdictExec(nil, errors.New("exit status 2: RAW-STDERR-TEXT"))
		}},
		"gate not passed": {stage: "gates", code: "gates_rejected_by_verdict", breakIt: func(_ *gddFixture, d *automationDeps) {
			d.gateExec = verdictExec(map[string]any{"passed": false}, nil)
		}},
		"review not approved": {stage: "review", code: "review_rejected_by_verdict", breakIt: func(_ *gddFixture, d *automationDeps) {
			d.reviewExec = verdictExec(map[string]any{"verdict": "changes_requested"}, nil)
		}},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newGddFixture(t)
			sr, spec := f.request(test.stage, map[string]any{"subject_commit_oid": f.repo.Head(t)})
			deps := f.deps()
			test.breakIt(f, &deps)
			if err := executeGddStageRequest(testContext(t), f.rt, deps, sr); err == nil {
				t.Fatal("stage succeeded")
			}
			if got := f.terminalsOf(spec.runID); len(got) != 1 || got[0].State != "failed" {
				t.Fatalf("terminals = %+v", got)
			}
			receipts := f.effects(t, test.stage)
			if test.code == "" {
				if len(receipts) != 0 {
					t.Fatalf("receipt before intent admission: %+v", receipts)
				}
				return
			}
			if len(receipts) != 1 || receipts[0].State != "failed" || receipts[0].Remote["failure_code"] != test.code {
				t.Fatalf("receipts = %+v, want failure_code %s", receipts, test.code)
			}
			if body := string(f.Calls("/receipts/effects/")[0].Body); strings.Contains(body, "RAW-STDERR-TEXT") {
				t.Fatalf("raw command output left the host: %s", body)
			}
		})
	}
}

func TestUnconfiguredWriterStageSettlesAsNeverLaunched(t *testing.T) {
	t.Parallel()
	f := newGddFixture(t)
	sr, spec := f.request("implement", nil)
	ctx := testContext(t)
	if err := executeGddStageRequest(ctx, f.rt, f.deps(), sr); err == nil || !strings.Contains(err.Error(), "not configured") {
		t.Fatalf("err = %v", err)
	}
	if got := f.terminalsOf(spec.runID); len(got) != 1 || got[0].State != "failed" {
		t.Fatalf("terminals = %+v", got)
	}
	locks, err := f.rt.store.WorktreeLocks(ctx)
	if err != nil || len(locks) != 0 || len(f.Calls("/no-launch-stop")) != 1 || len(f.Calls("/worktree-claims/release")) != 0 {
		t.Fatalf("locks = %+v (%v), calls = %v", locks, err, f.Calls("/worktree-claims/"))
	}
}

func TestWriterStageNeverRunsOutsideAWriterAdmission(t *testing.T) {
	t.Parallel()
	t.Run("no registered worktree", func(t *testing.T) {
		t.Parallel()
		f := newGddFixture(t)
		sr, _ := f.request("implement", nil)
		sr.LocalWorktreeID = nil
		if err := executeGddStageRequest(testContext(t), f.rt, f.deps(), sr); err == nil {
			t.Fatal("stage ran without a worktree")
		}
		if calls := f.Calls(); len(calls) != 0 {
			t.Fatalf("Control was called: %v", calls)
		}
	})
	t.Run("read-only admission", func(t *testing.T) {
		t.Parallel()
		f := newGddFixture(t)
		sr, spec := f.request("implement", nil)
		spec.claimAccess = "readonly"
		marker := filepath.Join(t.TempDir(), "ran")
		deps := f.deps()
		deps.implementCmd = agent{"write " + marker + " yes"}.argv(t)
		err := executeGddStageRequest(testContext(t), f.rt, deps, sr)
		if err == nil || !strings.Contains(err.Error(), "no writer admission") {
			t.Fatalf("err = %v", err)
		}
		if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
			t.Fatal("writer command ran")
		}
	})
}

// Pause & Take Over (an abort over the live relay) and daemon shutdown both kill
// the writer's tree; neither may freeze or report the interrupted work.
func TestInterruptedWriterStageIsKilledAndFails(t *testing.T) {
	t.Parallel()
	cases := map[string]func(t *testing.T, f *gddFixture, runID string, cancel context.CancelFunc, done <-chan struct{}){
		"abort command": func(t *testing.T, f *gddFixture, runID string, _ context.CancelFunc, done <-chan struct{}) {
			socket := <-f.joined
			// The relay ignores a command until the writer is registered.
			eventually(t, "the abort to take effect", func() bool {
				socket.push(t, "run:command", map[string]any{
					"id": newUUID(), "run_id": runID, "command_seq": 1, "kind": "abort", "payload": map[string]any{"reason": "pause_takeover"},
				})
				select {
				case <-done:
					return true
				case <-time.After(50 * time.Millisecond):
					return false
				}
			})
		},
		"context cancellation": func(_ *testing.T, _ *gddFixture, _ string, cancel context.CancelFunc, _ <-chan struct{}) {
			cancel()
		},
	}
	for name, interrupt := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newGddFixture(t)
			sr, spec := f.request("implement", nil)
			started := filepath.Join(t.TempDir(), "started")
			deps := f.deps()
			deps.implementCmd = agent{"write " + started + " yes", "hang"}.argv(t)
			ctx, cancel := context.WithCancel(testContext(t))
			defer cancel()
			done := make(chan struct{})
			var stageErr error
			go func() {
				defer close(done)
				stageErr = executeGddStageRequest(ctx, f.rt, deps, sr)
			}()
			eventually(t, "the writer to start", func() bool { _, err := os.Stat(started); return err == nil })
			interrupt(t, f, spec.runID, cancel, done)
			<-done
			if stageErr == nil {
				t.Fatal("interrupted stage reported success")
			}
			if frozen := f.Calls("/freeze-subject"); len(frozen) != 0 {
				t.Fatalf("interrupted output was frozen: %s", frozen[0].Body)
			}
			if got := f.terminalsOf(spec.runID); len(got) != 1 || got[0].State != "failed" {
				t.Fatalf("terminals = %+v", got)
			}
			if locks, err := f.rt.store.WorktreeLocks(context.Background()); err != nil || len(locks) != 0 {
				t.Fatalf("writer lock retained: %+v %v", locks, err)
			}
		})
	}
}

// vcsTokenKeys are the variables that carry VCS publication authority.
var vcsTokenKeys = []string{
	"SYMMETRY_GDD_GITHUB_TOKEN", "SYMMETRY_GDD_AZURE_TOKEN", "GH_TOKEN", "GITHUB_TOKEN",
	"GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN", "AZURE_DEVOPS_EXT_PAT",
	"SYMMETRY_GDD_ISOLATED_TOKEN_FILE", "SYMMETRY_GDD_ISOLATED_GIT_CONFIG", "SYMMETRY_GDD_ISOLATED_CREDENTIAL_HELPER",
}

// envKeys are the upper-cased variable names of a KEY=value listing.
func envKeys(listing []byte) map[string]string {
	keys := map[string]string{}
	for _, line := range strings.Split(string(listing), "\n") {
		if key, value, ok := strings.Cut(strings.TrimRight(line, "\r"), "="); ok {
			keys[strings.ToUpper(key)] = value
		}
	}
	return keys
}

// Review and gate commands run agent-written code. It is not parallel because
// the tokens must be ambient in the daemon's own environment.
func TestReviewAndGateCommandsNeverSeeVCSTokens(t *testing.T) {
	for _, key := range vcsTokenKeys {
		t.Setenv(key, "secret-"+key)
	}
	for _, stage := range []string{"review", "gates"} {
		f := newGddFixture(t)
		sr, _ := f.request(stage, map[string]any{"subject_commit_oid": f.repo.Head(t)})
		argv := agent{"env"}.argv(t)
		var listing []byte
		dump := func(ctx context.Context, runRO gddReadOnlyExec, _ string, binding gddStageBinding) (map[string]any, error) {
			out, err := runRO(ctx, binding.Env(), argv[0], argv[1:]...)
			listing = out
			return map[string]any{"verdict": "approved", "passed": true, "outcome": "passed"}, err
		}
		deps := f.deps()
		deps.runner, deps.reviewExec, deps.gateExec = treeExecRunner{}, dump, dump
		if err := executeGddStageRequest(testContext(t), f.rt, deps, sr); err != nil {
			t.Fatalf("%s: %v", stage, err)
		}
		keys := envKeys(listing)
		if keys["SYMMETRY_READONLY_CHECKOUT"] != "1" {
			t.Fatalf("%s: the command did not report its environment: %q", stage, listing)
		}
		for _, key := range vcsTokenKeys {
			if _, present := keys[key]; present {
				t.Errorf("%s command received %s", stage, key)
			}
		}
	}
}

func TestOnlyThePublicationRunnerKeepsSuppliedCredentials(t *testing.T) {
	t.Parallel()
	supplied := []string{"GH_TOKEN=pinned", "SYMMETRY_GDD_GITHUB_TOKEN=custody"}
	argv := agent{"env"}.argv(t)
	for publication, want := range map[bool]string{true: "pinned", false: ""} {
		command, err := stageCommand(t.TempDir(), supplied, nil, publication, argv[0], argv[1:])
		if err != nil {
			t.Fatal(err)
		}
		keys := envKeys([]byte(strings.Join(command.Env, "\n")))
		if keys["GH_TOKEN"] != want || keys["SYMMETRY_GDD_GITHUB_TOKEN"] != "" {
			t.Errorf("publication=%t: env = %q", publication, command.Env)
		}
	}
}
