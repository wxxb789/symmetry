package main

import (
	"context"
	"errors"
	"io"
	"os"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/workroom"
)

const gddWriterHelperEnv = "SYMMETRY_TEST_GDD_WRITER_HELPER"

// gddWriterHelperProcess is a re-exec target: it never returns on its own, so only an
// owner-initiated tree stop (abort or cancellation) can end runWriterStageTree.
func gddWriterHelperProcess() {
	if os.Getenv(gddWriterHelperEnv) != "1" {
		return
	}
	time.Sleep(2 * time.Minute)
	os.Exit(0)
}

func TestGddWriterStageTreeStopsHungWriterOnAbortAndCancellation(t *testing.T) {
	gddWriterHelperProcess()
	if testing.Short() {
		t.Skip("re-execs the test binary")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve test binary: %v", err)
	}
	t.Setenv(gddWriterHelperEnv, "1")
	writerCmd := []string{exe, "-test.run=TestGddWriterStageTreeStopsHungWriterOnAbortAndCancellation"}

	t.Run("abort_command_stops_writer", func(t *testing.T) {
		sink := newWorkroomTimelineSink(io.Discard)
		done := make(chan error, 1)
		go func() {
			_, _, runErr := runWriterStageTree(context.Background(), "implement", t.TempDir(), writerCmd, sink, "run-abort")
			done <- runErr
		}()

		waitForLiveConsumer(t, sink, "run-abort")
		if _, err := sink.DeliverCommand(context.Background(), workroom.Command{
			RunID: "run-abort",
			ID:    "cmd-abort-1",
			Kind:  "abort",
		}); err != nil {
			t.Fatalf("deliver abort command: %v", err)
		}
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Fatal("abort command did not stop the hung GDD writer tree")
		}
	})

	t.Run("cancellation_stops_writer", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, _, runErr := runWriterStageTree(ctx, "simplify", t.TempDir(), writerCmd, nil, "run-cancel")
			done <- runErr
		}()
		time.Sleep(500 * time.Millisecond)
		cancel()
		select {
		case runErr := <-done:
			if runErr == nil {
				t.Fatal("cancelled writer wait must report the cancellation error")
			}
			if !errors.Is(runErr, context.Canceled) {
				t.Fatalf("expected context.Canceled in %v", runErr)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("cancellation did not stop the hung GDD writer tree")
		}
	})
}

func waitForLiveConsumer(t *testing.T, sink *workroomTimelineSink, runID string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if sink.OwnsLiveRun(runID) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("GDD writer run %s was never registered as a live command consumer", runID)
}
