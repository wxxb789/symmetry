package main

import (
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/outbox"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/controltest"
)

// implement runs one successful writer stage whose effect receipt is answered
// by replies.
func implement(t *testing.T, replies ...controltest.Reply) (*gddFixture, string, error) {
	t.Helper()
	f := newGddFixture(t)
	sr, spec := f.request("implement", nil)
	f.serveEffects("implement", replies...)
	deps := f.deps()
	deps.implementCmd = agent{}.argv(t)
	return f, spec.runID, executeGddStageRequest(testContext(t), f.rt, deps, sr)
}

func (f *gddFixture) drain(t *testing.T) {
	t.Helper()
	if _, err := f.rt.outbox().Drain(testContext(t), outbox.SkipOnFailure); err != nil {
		t.Fatal(err)
	}
}

func TestUndeliveredEffectReceiptHandsTheTerminalToTheOutbox(t *testing.T) {
	t.Parallel()
	f, runID, err := implement(t, controltest.Reply{Status: 503}, controltest.JSON(200, effectAck("implement")))
	if err == nil {
		t.Fatal("undelivered receipt reported success")
	}
	if got := f.terminalsOf(runID); len(got) != 0 {
		t.Fatalf("terminal sent before Control accepted the receipt: %+v", got)
	}
	if len(f.Calls("/worktree-claims/release")) != 1 {
		t.Fatal("writer not released")
	}
	f.drain(t)
	got := f.terminalsOf(runID)
	wantID := outbox.EffectTerminalID(actionKeyFor("implement"), runID, "succeeded")
	if len(got) != 1 || got[0].State != "succeeded" || got[0].TransitionID != wantID {
		t.Fatalf("replayed terminals = %+v", got)
	}
}

func TestRejectedEffectReceiptSettlesTheRunFailedOnce(t *testing.T) {
	t.Parallel()
	f, runID, err := implement(t, controltest.Error(400, gen.ErrorInvalidRequest))
	if err == nil {
		t.Fatal("rejected receipt reported success")
	}
	f.drain(t)
	got := f.terminalsOf(runID)
	wantID := outbox.EffectTerminalID(actionKeyFor("implement"), runID, "failed")
	if len(got) != 1 || got[0].State != "failed" || got[0].TransitionID != wantID {
		t.Fatalf("terminals = %+v, want one failed %s", got, wantID)
	}
}

func TestReplayedFailureReceiptSendsNoSecondTerminal(t *testing.T) {
	t.Parallel()
	f := newGddFixture(t)
	sr, spec := f.request("gates", map[string]any{"subject_commit_oid": f.repo.Head(t)})
	f.serveEffects("gates", controltest.Reply{Status: 503}, controltest.JSON(200, effectAck("gates")))
	deps := f.deps()
	deps.gateExec = verdictExec(map[string]any{"passed": false}, nil)
	if err := executeGddStageRequest(testContext(t), f.rt, deps, sr); err == nil {
		t.Fatal("failed gate succeeded")
	}
	f.drain(t)
	if receipts, terminals := f.effects(t, "gates"), f.terminalsOf(spec.runID); len(receipts) != 2 || len(terminals) != 1 {
		t.Fatalf("receipt sends = %d, terminals = %+v", len(receipts), terminals)
	}
}

func TestIntentAdmissionRetriesOnlyAnUncertainOutcome(t *testing.T) {
	t.Parallel()
	refusal := func(status int) controltest.Reply { return controltest.Error(status, gen.ErrorOwnershipLost) }
	truncated := func(status int) controltest.Reply {
		return controltest.Reply{Status: status, Body: []byte(`{"err`)}
	}
	cases := map[string]struct {
		// replies nil admits on the second attempt.
		replies  []controltest.Reply
		admits   int
		receipts int
		state    string
	}{
		"lost response, then admitted":  {nil, 2, 1, "succeeded"},
		"stays uncertain, then refused": {[]controltest.Reply{{Status: 502}, refusal(409)}, 2, 1, "failed"},
		"401":                           {[]controltest.Reply{refusal(401)}, 1, 0, "failed"},
		"401 with a truncated body":     {[]controltest.Reply{truncated(401)}, 1, 0, "failed"},
		"403":                           {[]controltest.Reply{refusal(403)}, 1, 0, "failed"},
		"403 with a truncated body":     {[]controltest.Reply{truncated(403)}, 1, 0, "failed"},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newGddFixture(t)
			sr, spec := f.request("gates", map[string]any{"subject_commit_oid": f.repo.Head(t)})
			f.scriptIntentAdmit("gates", test.replies)
			err := executeGddStageRequest(testContext(t), f.rt, f.deps(), sr)
			if (err == nil) != (test.state == "succeeded") {
				t.Fatalf("err = %v", err)
			}
			admits := f.Calls("/admit")
			intentAdmits := 0
			for _, call := range admits {
				if isIntentAdmit(call.Path) {
					intentAdmits++
				}
			}
			if intentAdmits != test.admits || len(f.effects(t, "gates")) != test.receipts {
				t.Fatalf("admissions = %d, receipts = %+v", intentAdmits, f.effects(t, "gates"))
			}
			if got := f.terminalsOf(spec.runID); len(got) != 1 || got[0].State != test.state {
				t.Fatalf("terminals = %+v", got)
			}
		})
	}
}
