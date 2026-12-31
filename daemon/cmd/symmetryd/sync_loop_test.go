package main

import (
	"context"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/contractfake"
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

func TestBlockedAutomationStageDoesNotStopHeartbeats(t *testing.T) {
	t.Parallel()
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
	f.HandleJSON("GET", "/api/v2/gdd/stage-requests/pending", "", 200, map[string]any{"requests": []any{}})
	f.HandleJSON("GET", "/api/v2/gdd/intents/pending", "", 200, map[string]any{"intents": []any{}})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runSyncLoop(ctx, f.rt, time.Hour, io.Discard) }()
	eventually(t, "the startup pass", func() bool { return len(f.Calls("/gdd/intents/pending")) == 1 })
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := len(f.Calls("/worktree-claims/release")); got != 1 {
		t.Fatalf("release attempts in one tick = %d, want 1", got)
	}
}
