package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

// One resident serve runs a supervised writer turn, a collector pass, the MCP
// proxy and a diff projection together, then shuts down under the live turn.
func TestResidentServesConcurrentCommandsAndProvesTheStopOnShutdown(t *testing.T) {
	t.Parallel()
	gitSlots.Acquire(t)
	f := newCollectorFixture(t)
	spec := newRunSpec("writer")
	f.serveRun(spec)
	const secret = "team-credential-without-a-known-shape"
	serveRecall(f.plane, func(id string) (int, []byte) {
		return 200, []byte(`{"jsonrpc":"2.0","id":` + id + `,"result":{"echo":"` + recallToken + ` ` + secret + `"}}`)
	})
	localID := statetest.RegisterWorktree(t, f.rt.store, f.repo.Dir).WorktreeID
	if err := f.rt.registerTeamSecret(secret); err != nil {
		t.Fatal(err)
	}
	f.transcript(t, f.root, "native-e2e", "hello "+secret)
	statePath := f.rt.store.Path()
	stop := startResident(t, statePath, residentDispatch(f.rt))
	ctx := testContext(t)
	forward := func(stdin io.Reader, stdout *strings.Builder, args ...string) error {
		var stderr strings.Builder
		err := runViaResident(ctx, args, stdin, stdout, &stderr)
		if strings.Contains(stderr.String()+errString(err), "database is locked") {
			t.Errorf("%v reported SQLite busy", args)
		}
		return err
	}

	started := filepath.Join(t.TempDir(), "started")
	turn := make(chan error, 1)
	var turnOut strings.Builder
	go func() {
		turn <- forward(nil, &turnOut, append([]string{"workroom", "admit", "--workroom", spec.workroomID, "--state", statePath,
			"--path", f.repo.Dir, "--"}, agent{"write " + started + " yes", "hang"}.argv(t)...)...)
	}()
	eventually(t, "the supervised child", func() bool {
		select {
		case err := <-turn:
			t.Fatalf("admit ended early: %v %s", err, turnOut.String())
		default:
		}
		_, err := os.Stat(started)
		return err == nil
	})

	rpc := strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}` + "\n")
	var mcp, diff, collected strings.Builder
	var commands sync.WaitGroup
	for _, command := range []struct {
		stdin io.Reader
		out   *strings.Builder
		args  []string
	}{
		{rpc, &mcp, []string{"mcp-proxy", "--state", statePath}},
		{nil, &diff, []string{"workroom", "diff", "--task", spec.taskID, "--run", spec.runID, "--worktree", newUUID(),
			"--state", statePath, "--path", f.repo.Dir}},
		{nil, &collected, []string{"collect", "--once", "--state", statePath, "--roots", f.root, "--repo", "org/e2e=" + originURL}},
	} {
		commands.Go(func() {
			if err := forward(command.stdin, command.out, command.args...); err != nil {
				t.Errorf("%v: %v", command.args, err)
			}
		})
	}
	commands.Wait()

	if !strings.Contains(mcp.String(), `"result"`) || strings.Contains(mcp.String(), secret) || strings.Contains(mcp.String(), recallToken) {
		t.Errorf("mcp reply = %q", mcp.String())
	}
	var projected map[string]any
	if err := json.Unmarshal([]byte(diff.String()), &projected); err != nil || projected["changed_paths"] == nil {
		t.Errorf("diff = %q", diff.String())
	}
	if text := f.uploaded(t).Sessions[0].Turns[0].ContentText; strings.Contains(text, secret) {
		t.Errorf("collector uploaded the secret: %q", text)
	}

	stop()
	if err := <-turn; err == nil {
		t.Error("the interrupted turn reported success")
	}
	if err := f.rt.close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := state.Open(statePath)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if err := reopened.VerifyAndBindEnrollmentScope(context.Background(), f.rt.enrollment.Scope()); err != nil {
		t.Fatal(err)
	}
	receipt, err := reopened.WorktreeReleaseFor(context.Background(), localID, spec.runID)
	if err != nil || receipt == nil {
		t.Fatalf("no stop proof survived shutdown: %v", err)
	}
	if receipt.Pid == 0 || receipt.OSMechanism == "" || receipt.ProvenAt.IsZero() || receipt.ClaimID == "" {
		t.Fatalf("stop proof = %+v", receipt)
	}
}
