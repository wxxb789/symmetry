package main

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/contractfake"
	"github.com/wxxb789/symmetry/daemon/internal/outbox"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/controltest"
)

func (p *plane) serveHeartbeat(reconcile ...map[string]any) {
	ack := map[string]any{
		"schema_version": "symmetry.v2.worktree_heartbeat_ack", "instance_id": p.instance,
		"accepted_at": "2026-12-09T10:00:01Z", "registered_worktrees": 1, "bundle": nil,
	}
	if len(reconcile) > 0 {
		ack["reconcile"] = reconcile
	}
	p.HandleJSON("POST", "/api/v2/instances/"+p.instance+"/heartbeat", "worktree-heartbeat", 200, ack)
}

// A member that configures no automation calls no automation route, yet its
// background pass still replays the outbox.
func TestSyncLoopWithoutAutomationReplaysTheOutboxOnly(t *testing.T) {
	t.Parallel()
	p := newPlane(t)
	p.serveHeartbeat()
	runID := newUUID()
	p.onTerminal(acceptTerminal)
	rt := p.newRuntime("member")
	if _, err := rt.outbox().Journal(testContext(t), terminalReceipt(t, runID)); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runSyncLoop(ctx, rt, 5*time.Millisecond, io.Discard) }()
	eventually(t, "the journaled terminal to replay", func() bool {
		return len(p.Calls("/runs/"+runID+"/terminal/")) == 1 && len(p.Calls("/heartbeat")) >= 3
	})
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, route := range []string{"/gdd/", "/pr-reviews/"} {
		if calls := p.Calls(route); len(calls) != 0 {
			t.Errorf("unconfigured member called %s %d times", route, len(calls))
		}
	}
}

func TestBlockedAutomationStageDoesNotStopHeartbeats(t *testing.T) {
	t.Setenv("SYMMETRY_GDD_IMPLEMENT_CMD", "implement")
	p := newPlane(t)
	p.serveHeartbeat()
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)
	p.Handle("GET", "/api/v2/gdd/stage-requests/pending", "", func(contractfake.Request) (int, []byte) {
		<-release
		return reply(map[string]any{"requests": []any{}})
	})
	p.HandleJSON("GET", "/api/v2/gdd/intents/pending", "", 200, map[string]any{"intents": []any{}})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	rt := p.newRuntime("member")
	go func() { done <- runSyncLoop(ctx, rt, 5*time.Millisecond, io.Discard) }()
	eventually(t, "heartbeats past a blocked automation pass", func() bool {
		return len(p.Calls("/stage-requests/pending")) == 1 && len(p.Calls("/heartbeat")) >= 4
	})
	if got := len(p.Calls("/stage-requests/pending")); got != 1 {
		t.Errorf("automation passes while blocked = %d, want ticks to coalesce", got)
	}
	cancel()
	unblock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestOneSyncTickReplaysReleasesOnce(t *testing.T) {
	t.Parallel()
	f := newStoppedWriter(t)
	f.serveHeartbeat()
	f.failRelease(500)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runSyncLoop(ctx, f.rt, time.Hour, io.Discard) }()
	eventually(t, "the startup pass", func() bool { return len(f.Calls("/worktree-claims/release")) == 1 })
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := len(f.Calls("/worktree-claims/release")); got != 1 {
		t.Fatalf("release attempts in one tick = %d, want 1", got)
	}
}

func TestSyncTickDeliversPastAnUnresolvedReceipt(t *testing.T) {
	t.Parallel()
	p := newPlane(t)
	unavailable, runID := newUUID(), newUUID()
	p.onTerminal(func(request contractfake.Request) controltest.Reply {
		if strings.Contains(request.Path, unavailable) {
			return controltest.Reply{Status: 503}
		}
		return acceptTerminal(request)
	})
	rt := p.newRuntime("member")
	if _, err := rt.outbox().Journal(testContext(t), terminalReceipt(t, unavailable), terminalReceipt(t, runID)); err != nil {
		t.Fatal(err)
	}

	backgroundTick(testContext(t), rt)

	if got := len(p.Calls("/runs/" + runID + "/terminal/")); got != 1 {
		t.Fatalf("later receipt deliveries = %d, want 1", got)
	}
}

// terminalReceipt is a contract-valid successful terminal of runID.
func terminalReceipt(t testing.TB, runID string) outbox.Message {
	t.Helper()
	transitionID := "transition-" + runID
	body, err := json.Marshal(map[string]any{
		"schema_version": "symmetry.v2.terminal_transition", "claim_id": newUUID(),
		"transition_id": transitionID, "state": "succeeded",
	})
	if err != nil {
		t.Fatal(err)
	}
	return outbox.Terminal(runID, transitionID, body)
}
