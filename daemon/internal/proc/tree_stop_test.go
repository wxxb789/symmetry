package proc_test

import (
	"bufio"
	"context"
	"io"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/proc"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/childproc"
)

// guard bounds waits that must succeed, so a regression fails instead of hanging.
const guard = 10 * time.Second

// startFamily starts script and returns once its first stdout line arrived. The
// returned channel closes when every process holding stdout, the root and all
// of its descendants, is gone.
func startFamily(t *testing.T, script childproc.Script) (*proc.Tree, <-chan struct{}) {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	argv := childproc.Argv(t, script)
	tree, err := proc.StartTree(proc.Spec{Path: argv[0], Args: argv[1:], Stdout: writer})
	_ = writer.Close()
	if err != nil {
		t.Fatalf("start tree: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), guard)
		defer cancel()
		_ = tree.Stop(ctx, time.Second)
		_ = reader.Close()
	})
	buffered := bufio.NewReader(reader)
	if _, err := buffered.ReadString('\n'); err != nil {
		t.Fatalf("child readiness line: %v", err)
	}
	gone := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, buffered)
		close(gone)
	}()
	return tree, gone
}

func requireGone(t *testing.T, gone <-chan struct{}) {
	t.Helper()
	select {
	case <-gone:
	case <-time.After(guard):
		t.Fatal("a member of the process tree is still running")
	}
}

func stop(t *testing.T, tree *proc.Tree) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), guard)
	defer cancel()
	if err := tree.Stop(ctx, time.Second); err != nil {
		t.Errorf("stop: %v", err)
	}
}

func family(rootHangs bool) childproc.Script {
	return childproc.Script{Grandchild: &childproc.Script{Hang: true}, Hang: rootHangs}
}

func TestStopKillsRootAndDescendants(t *testing.T) {
	t.Parallel()
	tree, gone := startFamily(t, family(true))
	stop(t, tree)
	requireGone(t, gone)
}

func TestDescendantOfAnExitedRootIsStillContained(t *testing.T) {
	t.Parallel()
	tree, gone := startFamily(t, family(false))
	if err := tree.Wait(); err != nil {
		t.Fatalf("wait for root: %v", err)
	}
	var calls sync.WaitGroup
	calls.Go(func() { _ = tree.Wait() })
	calls.Go(func() { stop(t, tree) })
	calls.Wait()
	requireGone(t, gone)
}

func TestConcurrentStopsAllSucceed(t *testing.T) {
	t.Parallel()
	tree, gone := startFamily(t, family(true))
	var calls sync.WaitGroup
	for range 4 {
		calls.Go(func() { stop(t, tree) })
	}
	calls.Wait()
	requireGone(t, gone)
}

func TestOnlyAStartedTreeCanBeProvenStopped(t *testing.T) {
	t.Parallel()
	proof, err := proc.ProveStopped(context.Background(), nil, time.Second)
	if err == nil || proof != (proc.StopProof{}) {
		t.Fatalf("ProveStopped(nil) = %+v, %v; want no proof and an error", proof, err)
	}
	// Control accepts only these mechanisms; anything else must yield no proof.
	switch mechanism := proc.Mechanism(); mechanism {
	case "windows_job_object", "linux_process_group", "":
	default:
		t.Fatalf("Mechanism() = %q", mechanism)
	}
}
