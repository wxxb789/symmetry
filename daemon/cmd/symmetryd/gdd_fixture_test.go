package main

import (
	"context"
	"encoding/json"
	"maps"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/contractfake"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/gdd"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/controltest"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/gitrepo"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

const gddPolicy = `{"required_checks":["unit"]}`

// gddFixture is a daemon with one registered worktree and the Control routes a
// GDD stage Run can reach.
type gddFixture struct {
	*plane
	rt       *daemonRuntime
	repo     gitrepo.Repo
	localID  string
	bundleID string
	taskID   string
	// admits overrides the replies to a stage's intent admission; a nil slice
	// loses the first response and accepts the second.
	admits map[string][]controltest.Reply
}

func (f *gddFixture) scriptIntentAdmit(stage string, replies []controltest.Reply) {
	f.admits = map[string][]controltest.Reply{stage: replies}
}

func isIntentAdmit(path string) bool { return strings.HasPrefix(path, "/api/v2/gdd/intents/") }

func newGddFixture(t testing.TB) *gddFixture {
	t.Helper()
	gitSlots.Acquire(t)
	p := newPlane(t)
	f := &gddFixture{plane: p, rt: p.newRuntime("member"), repo: gitrepo.New(t), bundleID: newUUID(), taskID: newUUID()}
	f.localID = statetest.RegisterWorktree(t, f.rt.store, f.repo.Dir).WorktreeID
	return f
}

func actionKeyFor(stage string) string { return "gdd-action-" + stage }

func (f *gddFixture) intentView(create control.CreateGddIntentRequest, stage string) map[string]any {
	view := map[string]any{
		"id": newUUID(), "schema_version": "symmetry.v2.gdd_stage_intent", "task_id": f.taskID, "mode_generation": 1,
		"stage": stage, "subject_commit_oid": create.SubjectCommitOID, "contract_rev": 1,
		"check_policy_sha256": sha256Hex([]byte(gddPolicy)), "bundle_revision_id": f.bundleID,
		"action_key": actionKeyFor(stage), "state": "pending",
	}
	if create.Destination != nil {
		view["destination"] = create.Destination
	}
	return view
}

// request queues one stage Run on Control and returns what the daemon would
// have listed for it.
func (f *gddFixture) request(stage string, seed map[string]any) (control.PendingGddStageRequest, *runSpec) {
	access := "readonly"
	if stage == "implement" || stage == "simplify" {
		access = "writer"
	}
	spec := newRunSpec(access)
	spec.taskID, spec.stage = f.taskID, stage
	f.serveRun(spec)

	f.Handle("POST", "/api/v2/gdd/runs/"+spec.runID+"/freeze-subject", "gdd-freeze-subject-request", func(request contractfake.Request) (int, []byte) {
		var body struct {
			OID string `json:"subject_commit_oid"`
		}
		_ = json.Unmarshal(request.Body, &body)
		return reply(map[string]any{"run_id": spec.runID, "subject_commit_oid": body.OID})
	})
	var created control.CreateGddIntentRequest
	var intent map[string]any
	f.Handle("POST", "/api/v2/gdd/intents", "gdd-intent-create", func(request contractfake.Request) (int, []byte) {
		_ = json.Unmarshal(request.Body, &created)
		intent = f.intentView(created, stage)
		admitted := maps.Clone(intent)
		admitted["state"], admitted["admission_disposition"] = "dispatch_admitted", "fresh"
		if stage == "publish" {
			admitted["admission_disposition"] = "replay_readback_only"
		}
		accept := controltest.JSON(200, admitted)
		script := []controltest.Reply{accept}
		if override, ok := f.admits[stage]; ok {
			script = override
			if script == nil {
				script = []controltest.Reply{{Status: 503}, accept}
			}
		}
		f.Handle("POST", "/api/v2/gdd/intents/"+intent["id"].(string)+"/admit", "gdd-intent-admit", controltest.Script(script...))
		view := maps.Clone(intent)
		view["outcome"] = "created"
		return reply(view)
	})
	f.serveEffects(stage, controltest.JSON(200, effectAck(stage)))

	sr := control.PendingGddStageRequest{
		ExecutionRequestID: newUUID(), WorkroomID: spec.workroomID, TaskID: f.taskID, Kind: "gdd", Stage: stage,
		AccessMode: access, ModeGeneration: 1, ContractRev: 1, CheckPolicySHA256: sha256Hex([]byte(gddPolicy)),
		BundleRevisionID: &f.bundleID, LocalWorktreeID: &f.localID, SeedPayload: seed,
	}
	return sr, spec
}

func effectAck(stage string) map[string]any {
	return map[string]any{"kind": "external_effect", "id": actionKeyFor(stage), "replayed": false, "outcome": "accepted"}
}

func (f *gddFixture) serveEffects(stage string, replies ...controltest.Reply) {
	f.Handle("PUT", "/api/v2/receipts/effects/"+actionKeyFor(stage), "", controltest.Script(replies...))
}

type effectReceipt struct {
	State   string         `json:"state"`
	Subject string         `json:"subject_commit_oid"`
	Remote  map[string]any `json:"remote_receipt"`
}

func (f *gddFixture) effects(t testing.TB, stage string) []effectReceipt {
	t.Helper()
	var out []effectReceipt
	for _, call := range f.Calls("/receipts/effects/" + actionKeyFor(stage)) {
		var receipt effectReceipt
		if err := json.Unmarshal(call.Body, &receipt); err != nil {
			t.Fatal(err)
		}
		out = append(out, receipt)
	}
	return out
}

func (f *gddFixture) terminalsOf(runID string) []terminalCall {
	var out []terminalCall
	for _, terminal := range f.terminals() {
		if strings.Contains(terminal.Path, runID) {
			out = append(out, terminal)
		}
	}
	return out
}

// deps are deterministic stage executors: approving review and gates, and a
// frozen policy and bundle that match the request.
func (f *gddFixture) deps() automationDeps {
	return automationDeps{
		runner:            gdd.ExecRunner{},
		stageWorkDir:      f.repo.Dir,
		checkPolicyBytes:  []byte(gddPolicy),
		activeBundleRevID: f.bundleID,
		reviewExec:        verdictExec(map[string]any{"verdict": "approved"}, nil),
		gateExec:          verdictExec(map[string]any{"passed": true, "outcome": "passed"}, nil),
	}
}

type stageExec = func(ctx context.Context, runRO gddReadOnlyExec, roPath string, binding gddStageBinding) (map[string]any, error)

func verdictExec(result map[string]any, err error) stageExec {
	return func(context.Context, gddReadOnlyExec, string, gddStageBinding) (map[string]any, error) {
		return result, err
	}
}
