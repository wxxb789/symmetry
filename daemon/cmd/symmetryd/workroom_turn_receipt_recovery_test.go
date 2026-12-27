package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/replay"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

func journalTurnJSON(t *testing.T, ctx context.Context, rt *daemonRuntime, id, kind string, raw []byte) []byte {
	t.Helper()
	payload, err := rt.scrubStructured(raw)
	if err != nil {
		t.Fatalf("scrub %s: %v", kind, err)
	}
	if err := rt.journalPreScrubbedOutbox(ctx, id, kind, payload); err != nil {
		t.Fatalf("journal %s: %v", kind, err)
	}
	return payload
}

func runRefusedStartAndLaterHold(t *testing.T, code, retry string) (replay.Result, error, turnServerAudit) {
	t.Helper()
	ctx := context.Background()
	server, httpServer := newTurnReceiptServer(t, false)
	server.startRefusalCode = code
	server.startRefusalRetry = retry
	rt := newTestRuntime(t, httpServer, testInstanceIDToken())
	server.useStore(rt.store)
	secretStore := saveTerminalTestEnrollment(t, ctx, rt.store, httpServer.URL, testInstanceIDToken())

	startReq := control.StartTurnRequest{
		TurnID: "turn-refused", SteerMode: "unsupported", RedactionVersion: new(int64(0)),
		ClaimID: "0193ad50-0000-7000-8000-000000000005"}
	rawStart, _ := json.Marshal(startReq)
	journalTurnJSON(t, ctx, rt, "turn_start:"+server.runID+":"+startReq.TurnID,
		replay.TurnStartKind(server.runID, startReq.TurnID), rawStart)

	holdReq := control.HeldDraftRequest{
		WorkroomID: server.workroomID, TurnID: "turn-later", Body: "later row must drain",
		ClaimID: "0193ad50-0000-7000-8000-000000000005"}
	rawHold, _ := json.Marshal(holdReq)
	journalTurnJSON(t, ctx, rt, "turn_hold:"+server.runID+":"+holdReq.TurnID,
		replay.TurnHoldKind(server.runID, holdReq.TurnID), rawHold)

	statePath := rt.store.Path()
	if err := rt.store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	reopened, err := state.Open(statePath)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	server.useStore(reopened)

	client, err := control.New(httpServer.URL)
	if err != nil {
		t.Fatalf("control client: %v", err)
	}
	result, runErr := (&replay.Runner{Store: reopened, Secrets: secretStore, Client: client}).Run(ctx)
	return result, runErr, server.audit()
}

func TestTurnOutboxReplayRetiresPermanentRefusalAndRetainsRefreshable(t *testing.T) {
	t.Run("run_not_active_start_retires_without_blocking", func(t *testing.T) {
		result, err, audit := runRefusedStartAndLaterHold(t, "run_not_active", "never")
		if err != nil {
			t.Fatalf("replay.Runner: %v", err)
		}
		if result.Acknowledged != 2 || result.Pending != 0 || result.Deferred != 0 {
			t.Fatalf("replay result = %+v, want acknowledged=2 pending=0 deferred=0", result)
		}
		if audit.startCalls != 1 || audit.startCommits != 0 || audit.holdCalls != 1 || audit.holdCommits != 1 {
			t.Fatalf("calls/commits = start %d/%d hold %d/%d, want start 1/0 hold 1/1",
				audit.startCalls, audit.startCommits, audit.holdCalls, audit.holdCommits)
		}
	})

	t.Run("immutable_conflict_retires_without_blocking", func(t *testing.T) {
		result, err, audit := runRefusedStartAndLaterHold(t, "idempotency_conflict", "reconcile")
		if err != nil || result.Acknowledged != 2 || result.Pending != 0 || audit.startCalls != 1 || audit.holdCommits != 1 {
			t.Fatalf("permanent refusal did not retire: result=%+v audit=%+v err=%v", result, audit, err)
		}
	})

	t.Run("deferred_refusal_does_not_block_later_row", func(t *testing.T) {
		result, err, audit := runRefusedStartAndLaterHold(t, "stale_redaction_version", "after_refresh")
		if err == nil || !strings.Contains(err.Error(), "stale_redaction_version") {
			t.Fatalf("replay error = %v, want deferred stale_redaction_version", err)
		}
		if result.Acknowledged != 1 || result.Pending != 1 || result.Deferred != 1 {
			t.Fatalf("replay result = %+v, want acknowledged=1 pending=1 deferred=1", result)
		}
		if audit.startCalls != 1 || audit.startCommits != 0 || audit.holdCalls != 1 || audit.holdCommits != 1 {
			t.Fatalf("calls/commits = start %d/%d hold %d/%d, want start 1/0 hold 1/1",
				audit.startCalls, audit.startCommits, audit.holdCalls, audit.holdCommits)
		}
	})
}

func TestServeTickReplaysPendingPublishBeforeTerminal(t *testing.T) {
	ctx := context.Background()
	server, httpServer := newTurnReceiptServer(t, false)
	server.requirePublishBeforeTerminal = true
	server.dropPublishACKs = 1
	rt := newTestRuntime(t, httpServer, testInstanceIDToken())
	server.useStore(rt.store)

	pubReq := control.RoomMessageRequest{
		WorkroomID: server.workroomID, TurnID: "turn-tick", Body: "pending publish",
		ClaimID: "0193ad50-0000-7000-8000-000000000005"}
	rawPublish, _ := json.Marshal(pubReq)
	journalTurnJSON(t, ctx, rt, "turn_publish:"+server.runID+":"+pubReq.TurnID,
		replay.TurnPublishKind(server.runID, pubReq.TurnID), rawPublish)

	terminal := gen.TerminalTransition{
		SchemaVersion: "symmetry.v2.terminal_transition", ClaimId: "0193ad50-0000-7000-8000-000000000005", TransitionId: "end-tick",
		State: "succeeded"}
	rawTerminal, _ := json.Marshal(terminal)
	journalTurnJSON(t, ctx, rt, "run_terminal:"+server.runID+":"+terminal.TransitionId,
		replay.TerminalKind(server.runID, terminal.TransitionId), rawTerminal)

	pollAutomationTick(ctx, rt, automationDeps{})
	first := server.audit()
	if first.publishCalls != 1 || first.publishCommits != 1 || first.terminalCalls != 0 {
		t.Fatalf("ambiguous Publish ACK did not protect replay order: %+v", first)
	}
	pending, err := rt.store.PendingOutbox(ctx, 20)
	if err != nil || len(pending) != 2 || pending[0].Kind != replay.TurnPublishKind(server.runID, pubReq.TurnID) {
		t.Fatalf("ambiguous Publish and later End were not retained in order: %+v %v", pending, err)
	}

	pollAutomationTick(ctx, rt, automationDeps{})

	audit := server.audit()
	if len(audit.unexpected) != 0 || len(audit.violations) != 0 {
		t.Fatalf("unexpected=%v violations=%v", audit.unexpected, audit.violations)
	}
	if got := strings.Join(audit.eventOrder, ","); got != "publish,publish,terminal" {
		t.Fatalf("replay order = %q, want publish,publish,terminal", got)
	}
	if audit.publishCalls != 2 || audit.publishCommits != 1 || audit.terminalCalls != 1 {
		t.Fatalf("publish calls/commits=%d/%d terminal calls=%d, want 2/1 and 1",
			audit.publishCalls, audit.publishCommits, audit.terminalCalls)
	}
	pending, err = rt.store.PendingOutbox(ctx, 20)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending outbox after tick = %d, err=%v; want 0", len(pending), err)
	}
}
