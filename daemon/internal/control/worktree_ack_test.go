package control_test

import (
	"strings"
	"testing"
)

func TestWorktreeAckRequiresItsSchemaVersion(t *testing.T) {
	t.Parallel()
	ack := `{"schema_version":"symmetry.v2.worktree_ack","instance_id":"` + instanceID + `","local_worktree_id":"` + localID +
		`","owner_run_id":null,"state":"unclaimed","lock_version":1,"outcome":"released"}`
	body := []byte(`{"schema_version":"symmetry.v2.no_launch_stop","local_worktree_id":"` + localID +
		`","run_id":"` + runID + `","claim_id":"` + claimID + `"}`)
	stop := func(response string) error {
		_, err := replying(t, 200, response).StopUnlaunchedWorktree(ctx, instanceToken, instanceID, localID, body)
		return err
	}

	must(t, stop(ack))
	if err := stop(strings.Replace(ack, `"schema_version":"symmetry.v2.worktree_ack",`, "", 1)); err == nil {
		t.Fatal("unversioned worktree ack was accepted")
	}
}
