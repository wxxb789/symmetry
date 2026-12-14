package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// An `approval_request` that arrives before StartTurn commits waits for the
// turn-ready handshake. That work belongs to the child's output stream: once the
// stream ends, a later handshake must not pre-register a prompt for a finished
// turn, and the waiting goroutine must be released instead of leaking.
func TestDrainAbandonsApprovalWorkAfterStreamEnd(t *testing.T) {
	sink := newWorkroomTimelineSink(io.Discard)
	rt := newTestRuntime(t, httptest.NewServer(http.NotFoundHandler()), "sym_inst_approval_lifecycle")
	bridge, err := newSupervisedTurnBridge(
		"run-approval-lifecycle", "turn-approval-1", "0193ad10-0000-7000-8000-0000000000f2",
		"sym_run_tok", "codex", true, true, true, sink, rt, rt.boundary, nil,
	)
	if err != nil {
		t.Fatalf("newSupervisedTurnBridge: %v", err)
	}
	stream := `{"symmetry_event":"approval_request","run_id":"run-approval-lifecycle","turn_id":"turn-approval-1","approval_request_id":"prompt-1","tool":"edit"}` + "\n"
	if drainErr := bridge.Drain(context.Background(), strings.NewReader(stream)); drainErr != nil {
		t.Fatalf("drain: %v", drainErr)
	}
	// The stream is gone, yet a late StartTurn could still signal readiness.
	bridge.SignalTurnReady()
	// Leaked approval work would now attempt a pre-registration and record that
	// failure; no approval error may ever appear after the stream ended.
	for deadline := time.Now().Add(200 * time.Millisecond); time.Now().Before(deadline); {
		if approvalErr := bridge.ApprovalErrors(); approvalErr != nil {
			t.Fatalf("approval work outlived its stream: %v", approvalErr)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
