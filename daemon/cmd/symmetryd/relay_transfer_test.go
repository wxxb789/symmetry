package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/agentswitch"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/controltest"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/gitrepo"
	"github.com/wxxb789/symmetry/daemon/internal/worktreeid"
)

// relayFixture is one instance holding a source checkout with uncommitted work
// and a destination checkout, plus the Control side of one transfer.
type relayFixture struct {
	*plane
	rt                         *daemonRuntime
	source, dest               gitrepo.Repo
	destLocalID, destControlID string
	transferID, bundle         string
	grant                      map[string]any
}

const relayed = "work in progress\n"

func newRelayFixture(t *testing.T) *relayFixture {
	t.Helper()
	p := newPlane(t)
	f := &relayFixture{plane: p, rt: p.newRuntime("member"), source: gitrepo.New(t), dest: gitrepo.New(t),
		destControlID: newUUID(), transferID: newUUID(), bundle: filepath.Join(t.TempDir(), "candidate.bundle")}
	f.source.Write(t, "README.md", relayed)

	var staged strings.Builder
	if err := runWorkroomStageRelay(testContext(t), []string{"--path", f.source.Dir}, &staged); err != nil {
		t.Fatal(err)
	}
	var candidate agentswitch.RelayCandidate
	if err := json.Unmarshal([]byte(staged.String()), &candidate); err != nil {
		t.Fatal(err)
	}
	sourceIdentity, err := worktreeid.Resolve(testContext(t), f.source.Dir)
	if err != nil {
		t.Fatal(err)
	}
	destIdentity, err := worktreeid.Resolve(testContext(t), f.dest.Dir)
	if err != nil {
		t.Fatal(err)
	}
	f.destLocalID = destIdentity.WorktreeID
	f.grant = map[string]any{
		"transfer_id": f.transferID, "source_instance_id": p.instance, "source_worktree_id": newUUID(),
		"source_local_worktree_id": sourceIdentity.WorktreeID, "target_instance_id": p.instance,
		"candidate_oid": candidate.CandidateOID, "file_manifest_sha256": candidate.ManifestSHA256,
		"manifest":       map[string]any{"entries": candidate.Entries, "total_bytes": candidate.TotalBytes},
		"excluded_paths": []string{}, "state": "consented", "consented": true,
	}
	f.serveGrant()

	ack := p.worktreeAck(f.destLocalID, "unclaimed", "created")
	ack["worktree_id"] = f.destControlID
	p.HandleJSON("PUT", "/api/v2/instances/"+p.instance+"/worktrees/"+f.destLocalID, "worktree-registration", 200, ack)
	route := "/api/v2/relay-transfers/" + f.transferID
	p.HandleJSON("POST", route+"/reserve", "relay-reserve-request", 200, map[string]any{"transfer_id": f.transferID,
		"state": "reserved", "replayed": false, "target_worktree_id": f.destControlID})
	p.HandleJSON("POST", route+"/complete", "relay-complete-request", 200, map[string]any{"transfer_id": f.transferID,
		"state": "transferred", "candidate_oid": candidate.CandidateOID})
	return f
}

func (f *relayFixture) serveGrant() {
	f.HandleJSON("GET", "/api/v2/relay-transfers/"+f.transferID, "", 200, f.grant)
}

func (f *relayFixture) export(t *testing.T, args ...string) error {
	t.Helper()
	return runWorkroomStageRelay(withRuntime(testContext(t), f.rt),
		append([]string{"--path", f.source.Dir, "--bundle-out", f.bundle}, args...), io.Discard)
}

func (f *relayFixture) importRelay(t *testing.T, args ...string) error {
	t.Helper()
	return runWorkroomImportRelay(withRuntime(testContext(t), f.rt),
		append([]string{"--path", f.dest.Dir, "--bundle", f.bundle}, args...), io.Discard)
}

func (f *relayFixture) destContent(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.dest.Dir, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(raw), "\r\n", "\n")
}

func (f *relayFixture) destLocks(t *testing.T) int {
	t.Helper()
	locks, err := f.rt.store.WorktreeLocks(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return len(locks)
}

func TestRelayMovesExactlyTheConsentedCandidate(t *testing.T) {
	t.Parallel()
	f := newRelayFixture(t)
	original := f.destContent(t)

	for name, attempt := range map[string]func() error{
		"export without transfer": func() error { return f.export(t) },
		"import without transfer": func() error { return f.importRelay(t) },
	} {
		if err := attempt(); err == nil || !strings.Contains(err.Error(), "requires --transfer") {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if len(f.Calls()) != 0 {
		t.Fatalf("calls without a transfer: %v", f.Calls())
	}
	f.grant["consented"], f.grant["state"] = false, "staged"
	f.serveGrant()
	if err := f.export(t, "--transfer", f.transferID); err == nil {
		t.Fatal("exported an unconsented transfer")
	}
	f.grant["consented"], f.grant["state"] = true, "consented"
	f.serveGrant()
	if err := f.export(t, "--transfer", f.transferID); err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{"--candidate-oid", "--manifest-sha256"} {
		if err := f.importRelay(t, "--transfer", f.transferID, flag, strings.Repeat("0", 40)); err == nil {
			t.Fatalf("imported with a mismatching %s", flag)
		}
	}
	consented := f.grant["file_manifest_sha256"]
	f.grant["file_manifest_sha256"] = strings.Repeat("0", 64)
	f.serveGrant()
	if err := f.importRelay(t, "--transfer", f.transferID); err == nil || f.destContent(t) != original {
		t.Fatalf("manifest digest mismatch: %v, content %q", err, f.destContent(t))
	}
	f.grant["file_manifest_sha256"] = consented
	f.serveGrant()
	f.HandleJSON("POST", "/api/v2/relay-transfers/"+f.transferID+"/reconcile", "relay-reconcile-request", 200,
		map[string]any{"transfer_id": f.transferID, "state": "aborted", "candidate_oid": f.grant["candidate_oid"]})

	if err := f.importRelay(t, "--transfer", f.transferID); err != nil {
		t.Fatal(err)
	}
	if got := f.destContent(t); got != relayed {
		t.Fatalf("destination = %q", got)
	}
	completes := f.Calls("/complete")
	if len(completes) != 1 || !strings.Contains(string(completes[0].Body), f.grant["candidate_oid"].(string)) || f.destLocks(t) != 0 {
		t.Fatalf("completions = %d, locks = %d", len(completes), f.destLocks(t))
	}
}

func TestUnpersistedRollbackMarkerKeepsRecoveryAndFences(t *testing.T) {
	t.Parallel()
	f := newRelayFixture(t)
	if err := f.export(t, "--transfer", f.transferID); err != nil {
		t.Fatal(err)
	}
	original := f.destContent(t)
	route := "/api/v2/relay-transfers/" + f.transferID
	f.Handle("POST", route+"/complete", "relay-complete-request", controltest.Script(controltest.Reply{Status: 500}))
	f.HandleJSON("POST", route+"/reconcile", "relay-reconcile-request", 200,
		map[string]any{"transfer_id": f.transferID, "state": "rolling_back", "candidate_oid": f.grant["candidate_oid"]})
	write, _ := f.rt.store.Pools()
	if _, err := write.Exec(`CREATE TRIGGER fail_rollback_marker BEFORE UPDATE ON relay_recovery_journals
WHEN CAST(NEW.payload AS TEXT) LIKE '%"rollback_completed":true%' BEGIN SELECT RAISE(FAIL, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}

	err := f.importRelay(t, "--transfer", f.transferID)

	if err == nil || !strings.Contains(err.Error(), "rollback_completed marker") {
		t.Fatalf("err = %v", err)
	}
	journal, err := agentswitch.LoadRelayRecoveryJournal(context.Background(), f.rt.store, f.transferID)
	if err != nil || journal == nil || journal.RollbackCompleted {
		t.Fatalf("journal = %+v %v", journal, err)
	}
	if _, err := os.Stat(journal.BackupDir); err != nil {
		t.Fatalf("backup: %v", err)
	}
	for _, call := range f.Calls("/reconcile") {
		if strings.Contains(string(call.Body), "true") {
			t.Fatalf("Control abort confirmed: %s", call.Body)
		}
	}
	if f.destLocks(t) != 1 || f.destContent(t) != original {
		t.Fatalf("locks = %d, content = %q", f.destLocks(t), f.destContent(t))
	}
}

func TestInterruptedReservationWithoutJournalIsSettledOnlyByItsOwnCheckout(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		state      string
		ownsTarget bool
		want       string
		locks      int
	}{
		"another checkout's reservation": {"rolling_back", false, "refusing to reconcile", 1},
		"already aborted on the target":  {"aborted", true, "has been aborted", 0},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRelayFixture(t)
			// The fence a crashed import left behind.
			fence := "relay-import:" + f.transferID
			if claimed, err := f.rt.store.ReclaimLocalWorktreeSwitchLock(testContext(t), f.destLocalID, fence, "relay-import", fence); err != nil || !claimed {
				t.Fatal(claimed, err)
			}
			target := newUUID()
			if test.ownsTarget {
				target = f.destControlID
			}
			f.grant["state"], f.grant["verified_target_worktree_id"] = test.state, target
			f.serveGrant()

			err := f.importRelay(t, "--transfer", f.transferID)

			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("err = %v", err)
			}
			if len(f.Calls("/reconcile")) != 0 || f.destLocks(t) != test.locks {
				t.Fatalf("reconciles = %d, locks = %d", len(f.Calls("/reconcile")), f.destLocks(t))
			}
		})
	}
}
