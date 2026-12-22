package cutover

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/oslock"
	"github.com/wxxb789/symmetry/daemon/internal/sqlitecfg"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

const (
	testDrainID1    = "0193bd00-0000-7000-8000-000000000001"
	testDrainID2    = "0193bd00-0000-7000-8000-000000000002"
	testInstance1   = "0193bd00-0000-7000-8000-000000000101"
	testInstance2   = "0193bd00-0000-7000-8000-000000000102"
	testInstance3   = "0193bd00-0000-7000-8000-000000000103"
	testInstanceBad = "0193bd00-0000-7000-8000-000000000199"
	testTeamID      = "0193bd00-0000-7000-8000-000000000201"
	testControlURL  = "http://127.0.0.1:4000"
	testRunID       = "0193bd00-0000-7000-8000-000000000301"
	testWorktreeID  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

func seedCleanStateDB(t *testing.T, dir, instanceID, controlURL string) string {
	t.Helper()
	dbPath := filepath.Join(dir, "state.db")
	store, err := state.Open(dbPath)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	digest := sha256.Sum256([]byte("sym_inst_" + instanceID))
	if err := store.SaveEnrollment(context.Background(), state.Enrollment{
		InstanceID:   instanceID,
		SecretRef:    "symmetryd/" + instanceID,
		TokenSHA256:  digest[:],
		ExpiresAt:    time.Now().UTC().Add(24 * time.Hour),
		ControlURL:   controlURL,
		InstanceKind: "member",
		EnrolledAt:   time.Now().UTC(),
	}); err != nil {
		t.Fatalf("save enrollment: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	return dbPath
}

type fileSnapshot struct {
	stateBytes []byte
	walExists  bool
	walBytes   []byte
}

func snapshotDBFiles(t *testing.T, dbPath string) fileSnapshot {
	t.Helper()
	stateBytes, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read %s: %v", dbPath, err)
	}
	snap := fileSnapshot{stateBytes: stateBytes}
	if walBytes, err := os.ReadFile(dbPath + "-wal"); err == nil {
		snap.walExists = true
		snap.walBytes = walBytes
	}
	return snap
}

func assertDBUnmodified(t *testing.T, dbPath string, before fileSnapshot) {
	t.Helper()
	after := snapshotDBFiles(t, dbPath)
	if !bytes.Equal(before.stateBytes, after.stateBytes) {
		t.Fatalf("read-only attestation mutated main state.db bytes (len %d -> %d)", len(before.stateBytes), len(after.stateBytes))
	}
	if before.walExists != after.walExists || !bytes.Equal(before.walBytes, after.walBytes) {
		t.Fatalf("read-only attestation mutated state.db-wal (existed %v->%v, len %d->%d)",
			before.walExists, after.walExists, len(before.walBytes), len(after.walBytes))
	}
}

func hasBlocker(blockers []Blocker, code string) bool {
	for _, b := range blockers {
		if b.Code == code {
			return true
		}
	}
	return false
}

func TestAttestCleanStateAndDigestVerification(t *testing.T) {
	dbPath := seedCleanStateDB(t, t.TempDir(), testInstance1, testControlURL)
	before := snapshotDBFiles(t, dbPath)

	att, err := Attest(context.Background(), AttestOptions{
		StatePath:          dbPath,
		DrainID:            testDrainID1,
		ExpectedControlURL: testControlURL,
	})
	if err != nil {
		t.Fatalf("attest: %v", err)
	}
	assertDBUnmodified(t, dbPath, before)

	if !att.Passed {
		t.Fatalf("expected clean attestation to pass, blockers=%+v", att.Blockers)
	}
	if !att.ScopeVerified || !att.ResidentStopped {
		t.Fatalf("expected scope verified & resident stopped: %+v", att)
	}
	if att.InstanceID != testInstance1 || att.ControlURL != testControlURL || att.DrainID != testDrainID1 {
		t.Fatalf("unexpected identity fields: %+v", att)
	}
	if att.StoredScope != state.EnrollmentScope(testControlURL, testInstance1) {
		t.Fatalf("unexpected stored scope %q", att.StoredScope)
	}
	if !VerifyAttestationDigest(*att) {
		t.Fatal("attestation digest verification failed")
	}

	tampered := *att
	tampered.DrainID = testDrainID2
	if VerifyAttestationDigest(tampered) {
		t.Fatal("tampered attestation must fail digest verification")
	}
}

// Proves that a committed-but-uncheckpointed SQLite WAL write (verified NOT in main state.db)
// is observed by the read-only attestor, causes fail-closed rejection, and leaves WAL & DB untouched.
func TestAttestObservesCommittedUncheckpointedWALWithoutMutating(t *testing.T) {
	dbPath := seedCleanStateDB(t, t.TempDir(), testInstance1, testControlURL)

	// Hold a read-only transaction open while committing a pending release so SQLite cannot
	// auto-checkpoint the committed frame into state.db, then close connections without checkpointing.
	mainBytesBefore, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read main db before: %v", err)
	}

	reader, err := sql.Open("sqlite", sqlitecfg.ReadDSN(dbPath))
	if err != nil {
		t.Fatalf("open reader: %v", err)
	}
	readTx, err := reader.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("begin reader tx: %v", err)
	}
	var cnt int
	if err := readTx.QueryRow(`SELECT count(*) FROM enrollment`).Scan(&cnt); err != nil {
		t.Fatalf("pin wal snapshot: %v", err)
	}

	writer, err := sql.Open("sqlite", sqlitecfg.DSN(dbPath))
	if err != nil {
		t.Fatalf("open writer: %v", err)
	}
	if _, err := writer.Exec(`PRAGMA wal_autocheckpoint = 0`); err != nil {
		t.Fatalf("disable autocheckpoint: %v", err)
	}
	const walMarkerRun = "0193bd00-0000-7000-8000-000000009999"
	if _, err := writer.Exec(`
INSERT INTO worktree_releases
  (worktree_id, owner_run_id, owner_session_id, launch_id, receipt_id, claim_id, generation, runtime_epoch, os_mechanism, pid, proven_at, acknowledged_at, ready_for_release)
VALUES (?, ?, 'sess-wal', 'launch-wal', 'rcpt-wal', ?, 1, 0, 'windows_job_object', 42, '2026-12-21T00:00:00Z', NULL, 1)`,
		testWorktreeID, walMarkerRun, testInstance1); err != nil {
		t.Fatalf("insert wal release: %v", err)
	}

	// Copy the live state.db + state.db-wal + state.db-shm into a fresh directory while the
	// reader pins the WAL so the snapshot preserves an authentic uncheckpointed -wal file
	// on disk even after closing our handles.
	snapDir := t.TempDir()
	snapDB := filepath.Join(snapDir, "state.db")
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if raw, readErr := os.ReadFile(dbPath + suffix); readErr == nil {
			if err := os.WriteFile(snapDB+suffix, raw, 0o600); err != nil {
				t.Fatalf("copy %s: %v", suffix, err)
			}
		}
	}
	_ = readTx.Rollback()
	_ = reader.Close()
	_ = writer.Close()

	// Verify the row is strictly in state.db-wal and NOT checkpointed into main state.db.
	snapMain, err := os.ReadFile(snapDB)
	if err != nil {
		t.Fatalf("read snap main: %v", err)
	}
	if !bytes.Equal(mainBytesBefore, snapMain) {
		t.Fatal("test setup failed: write leaked into main state.db instead of staying uncheckpointed in WAL")
	}
	snapWAL, err := os.ReadFile(snapDB + "-wal")
	if err != nil || len(snapWAL) == 0 {
		t.Fatalf("test setup failed: expected non-empty uncheckpointed -wal file, err=%v len=%d", err, len(snapWAL))
	}
	if !bytes.Contains(snapWAL, []byte(walMarkerRun)) {
		t.Fatal("test setup failed: committed release row not found inside uncheckpointed -wal")
	}
	if bytes.Contains(snapMain, []byte(walMarkerRun)) {
		t.Fatal("test setup failed: release row must not exist in main state.db")
	}

	beforeSnap := snapshotDBFiles(t, snapDB)
	att, err := Attest(context.Background(), AttestOptions{
		StatePath:          snapDB,
		DrainID:            testDrainID1,
		ExpectedControlURL: testControlURL,
	})
	if err != nil {
		t.Fatalf("attest uncheckpointed wal: %v", err)
	}
	assertDBUnmodified(t, snapDB, beforeSnap)

	if att.Passed {
		t.Fatal("expected uncheckpointed WAL pending release to fail attestation")
	}
	if !att.DBMetadata.WALPresent || att.DBMetadata.WALSizeBytes == 0 {
		t.Fatalf("expected WAL metadata recorded: %+v", att.DBMetadata)
	}
	if att.Counts.UnacknowledgedReleases != 1 || !hasBlocker(att.Blockers, "pending_worktree_releases") {
		t.Fatalf("expected pending_worktree_releases count=1, got counts=%+v blockers=%+v", att.Counts, att.Blockers)
	}

	// Also verify WAL-without-SHM (e.g. crash/backup copy) and corrupt/stale-SHM:
	// Attest MUST still observe committed WAL frames without mutating real files.
	_ = os.Remove(snapDB + "-shm")
	beforeNoShm := snapshotDBFiles(t, snapDB)
	attNoShm, err := Attest(context.Background(), AttestOptions{
		StatePath:          snapDB,
		DrainID:            testDrainID1,
		ExpectedControlURL: testControlURL,
	})
	if err != nil {
		t.Fatalf("attest WAL without shm: %v", err)
	}
	assertDBUnmodified(t, snapDB, beforeNoShm)
	if _, err := os.Stat(snapDB + "-shm"); !os.IsNotExist(err) {
		t.Fatalf("read-only attestation created -shm file in real daemon directory")
	}
	if attNoShm.Passed || attNoShm.Counts.UnacknowledgedReleases != 1 || !hasBlocker(attNoShm.Blockers, "pending_worktree_releases") {
		t.Fatalf("WAL without -shm must still detect pending_worktree_releases, got counts=%+v blockers=%+v", attNoShm.Counts, attNoShm.Blockers)
	}

	// Plant a stale/truncated -shm on disk and confirm snapshot rebuild still reads -wal cleanly.
	if err := os.WriteFile(snapDB+"-shm", make([]byte, 32), 0o600); err != nil {
		t.Fatalf("write stale shm: %v", err)
	}
	attStaleShm, err := Attest(context.Background(), AttestOptions{
		StatePath:          snapDB,
		DrainID:            testDrainID1,
		ExpectedControlURL: testControlURL,
	})
	if err != nil {
		t.Fatalf("attest WAL with stale shm: %v", err)
	}
	if attStaleShm.Passed || attStaleShm.Counts.UnacknowledgedReleases != 1 || !hasBlocker(attStaleShm.Blockers, "pending_worktree_releases") {
		t.Fatalf("WAL with stale -shm must still detect pending_worktree_releases, got counts=%+v blockers=%+v", attStaleShm.Counts, attStaleShm.Blockers)
	}
}

func TestAttestNegativeControlsPreserveEvidenceWithoutMutation(t *testing.T) {
	ctx := context.Background()

	t.Run("unacknowledged_worktree_release", func(t *testing.T) {
		dbPath := seedCleanStateDB(t, t.TempDir(), testInstance1, testControlURL)
		execSQL(t, dbPath, `
INSERT INTO worktree_releases
  (worktree_id, owner_run_id, owner_session_id, launch_id, receipt_id, os_mechanism, pid, proven_at, acknowledged_at, ready_for_release)
VALUES ('`+testWorktreeID+`', '`+testRunID+`', 'sess-1', 'launch-1', 'rcpt-1', 'linux_process_group', 11, '2026-12-21T00:00:00Z', NULL, 1)`)
		before := snapshotDBFiles(t, dbPath)
		att, err := Attest(ctx, AttestOptions{StatePath: dbPath, DrainID: testDrainID1})
		if err != nil {
			t.Fatalf("attest: %v", err)
		}
		assertDBUnmodified(t, dbPath, before)
		if att.Passed || att.Counts.UnacknowledgedReleases != 1 || !hasBlocker(att.Blockers, "pending_worktree_releases") {
			t.Fatalf("unexpected result: passed=%v counts=%+v blockers=%+v", att.Passed, att.Counts, att.Blockers)
		}
	})

	t.Run("evidence_pending_worktree_release", func(t *testing.T) {
		dbPath := seedCleanStateDB(t, t.TempDir(), testInstance1, testControlURL)
		execSQL(t, dbPath, `
INSERT INTO worktree_releases
  (worktree_id, owner_run_id, owner_session_id, launch_id, receipt_id, os_mechanism, pid, proven_at, acknowledged_at, ready_for_release)
VALUES ('`+testWorktreeID+`', '`+testRunID+`', 'sess-1', 'launch-1', 'rcpt-1', 'linux_process_group', 11, '2026-12-21T00:00:00Z', '2026-12-21T00:01:00Z', 0)`)
		before := snapshotDBFiles(t, dbPath)
		att, err := Attest(ctx, AttestOptions{StatePath: dbPath, DrainID: testDrainID1})
		if err != nil {
			t.Fatalf("attest: %v", err)
		}
		assertDBUnmodified(t, dbPath, before)
		if att.Passed || att.Counts.EvidencePendingReleases != 1 || !hasBlocker(att.Blockers, "evidence_pending_worktree_releases") {
			t.Fatalf("unexpected result: passed=%v counts=%+v blockers=%+v", att.Passed, att.Counts, att.Blockers)
		}
	})

	t.Run("lock_only_reports_launch_state_and_state", func(t *testing.T) {
		dbPath := seedCleanStateDB(t, t.TempDir(), testInstance1, testControlURL)
		execSQL(t, dbPath, `
INSERT INTO local_worktree_locks
  (worktree_id, owner_run_id, owner_session_id, launch_id, receipt_id, launch_state, state, claimed_at, updated_at)
VALUES ('`+testWorktreeID+`', '`+testRunID+`', 'sess-lock', 'launch-lock', 'rcpt-lock', 'starting', 'claimed', '2026-12-21T00:00:00Z', '2026-12-21T00:00:00Z')`)
		before := snapshotDBFiles(t, dbPath)
		att, err := Attest(ctx, AttestOptions{StatePath: dbPath, DrainID: testDrainID1})
		if err != nil {
			t.Fatalf("attest: %v", err)
		}
		assertDBUnmodified(t, dbPath, before)
		if att.Passed || att.Counts.LocalWorktreeLocks != 1 || !hasBlocker(att.Blockers, "local_worktree_locks_present") {
			t.Fatalf("unexpected result: passed=%v counts=%+v blockers=%+v", att.Passed, att.Counts, att.Blockers)
		}
		if len(att.LocalWorktreeLocks) != 1 ||
			att.LocalWorktreeLocks[0].LaunchState != "starting" ||
			att.LocalWorktreeLocks[0].State != "claimed" {
			t.Fatalf("lock diagnostics missing launch_state/state: %+v", att.LocalWorktreeLocks)
		}
		if !strings.Contains(att.Blockers[0].Detail, "launch_state=starting") || !strings.Contains(att.Blockers[0].Detail, "state=claimed") {
			t.Fatalf("blocker detail must include launch_state and state: %q", att.Blockers[0].Detail)
		}
	})

	t.Run("unacknowledged_outbox_row", func(t *testing.T) {
		dbPath := seedCleanStateDB(t, t.TempDir(), testInstance1, testControlURL)
		execSQL(t, dbPath, `
INSERT INTO outbox (id, kind, payload, created_at, attempts, acked_at)
VALUES ('switch-1', 'switch_completion', X'7B7D', '2026-12-21T00:00:00Z', 1, NULL)`)
		before := snapshotDBFiles(t, dbPath)
		att, err := Attest(ctx, AttestOptions{StatePath: dbPath, DrainID: testDrainID1})
		if err != nil {
			t.Fatalf("attest: %v", err)
		}
		assertDBUnmodified(t, dbPath, before)
		if att.Passed || att.Counts.UnacknowledgedOutbox != 1 || !hasBlocker(att.Blockers, "pending_outbox_effects") {
			t.Fatalf("unexpected result: passed=%v counts=%+v blockers=%+v", att.Passed, att.Counts, att.Blockers)
		}
	})

	t.Run("empty_string_acknowledged_at_and_acked_at_fail_closed", func(t *testing.T) {
		dbPath := seedCleanStateDB(t, t.TempDir(), testInstance1, testControlURL)
		execSQL(t, dbPath, `
INSERT INTO worktree_releases
  (worktree_id, owner_run_id, owner_session_id, launch_id, receipt_id, os_mechanism, pid, proven_at, acknowledged_at, ready_for_release)
VALUES ('`+testWorktreeID+`', '`+testRunID+`', 'sess-1', 'launch-1', 'rcpt-1', 'linux_process_group', 11, '2026-12-21T00:00:00Z', '', 1);
INSERT INTO outbox (id, kind, payload, created_at, attempts, acked_at)
VALUES ('switch-empty-ack', 'switch_completion', X'7B7D', '2026-12-21T00:00:00Z', 1, '');`)
		before := snapshotDBFiles(t, dbPath)
		att, err := Attest(ctx, AttestOptions{StatePath: dbPath, DrainID: testDrainID1})
		if err != nil {
			t.Fatalf("attest: %v", err)
		}
		assertDBUnmodified(t, dbPath, before)
		if att.Passed || att.Counts.UnacknowledgedReleases != 1 || att.Counts.UnacknowledgedOutbox != 1 {
			t.Fatalf("empty-string ack timestamps must fail closed: counts=%+v blockers=%+v", att.Counts, att.Blockers)
		}
	})

	t.Run("legacy_minimal_schema_without_scope_or_optional_columns", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "legacy-state.db")
		db, err := sql.Open("sqlite", sqlitecfg.DSN(dbPath))
		if err != nil {
			t.Fatalf("open legacy db: %v", err)
		}
		if _, err := db.Exec(`
CREATE TABLE enrollment (
  id INTEGER PRIMARY KEY CHECK (id = 1),
  instance_id TEXT NOT NULL,
  control_url TEXT NOT NULL
);
INSERT INTO enrollment (id, instance_id, control_url) VALUES (1, '` + testInstance1 + `', '` + testControlURL + `');
CREATE TABLE worktree_releases (
  worktree_id TEXT NOT NULL,
  owner_run_id TEXT NOT NULL,
  acknowledged_at TEXT
);
INSERT INTO worktree_releases (worktree_id, owner_run_id, acknowledged_at) VALUES ('` + testWorktreeID + `', '` + testRunID + `', NULL);
CREATE TABLE local_worktree_locks (
  worktree_id TEXT NOT NULL,
  owner_run_id TEXT NOT NULL,
  owner_session_id TEXT NOT NULL
);
INSERT INTO local_worktree_locks (worktree_id, owner_run_id, owner_session_id) VALUES ('` + testWorktreeID + `', '` + testRunID + `', 'legacy-sess');
PRAGMA wal_checkpoint(TRUNCATE);`); err != nil {
			t.Fatalf("seed legacy schema: %v", err)
		}
		_ = db.Close()

		before := snapshotDBFiles(t, dbPath)
		att, err := Attest(ctx, AttestOptions{StatePath: dbPath, DrainID: testDrainID1})
		if err != nil {
			t.Fatalf("attest legacy schema: %v", err)
		}
		assertDBUnmodified(t, dbPath, before)
		if att.Passed ||
			!hasBlocker(att.Blockers, "enrollment_scope_empty") ||
			!hasBlocker(att.Blockers, "pending_worktree_releases") ||
			!hasBlocker(att.Blockers, "local_worktree_locks_present") ||
			!hasBlocker(att.Blockers, "state_db_schema_incomplete") {
			t.Fatalf("legacy schema must fail closed with scope+release+lock blockers without migration: %+v", att.Blockers)
		}
	})

	t.Run("missing_required_residual_table_fails_closed", func(t *testing.T) {
		dbPath := seedCleanStateDB(t, t.TempDir(), testInstance1, testControlURL)
		execSQL(t, dbPath, `DROP TABLE outbox`)
		before := snapshotDBFiles(t, dbPath)
		att, err := Attest(ctx, AttestOptions{StatePath: dbPath, DrainID: testDrainID1})
		if err != nil {
			t.Fatalf("attest: %v", err)
		}
		assertDBUnmodified(t, dbPath, before)
		if att.Passed || !hasBlocker(att.Blockers, "state_db_schema_incomplete") {
			t.Fatalf("missing outbox table must fail closed with state_db_schema_incomplete, got %+v", att.Blockers)
		}
	})

	t.Run("trailing_whitespace_in_scope_fails_closed_matching_adopt_scope", func(t *testing.T) {
		dbPath := seedCleanStateDB(t, t.TempDir(), testInstance1, testControlURL)
		execSQL(t, dbPath, `UPDATE enrollment SET scope = scope || ' ' WHERE id = 1`)
		before := snapshotDBFiles(t, dbPath)
		att, err := Attest(ctx, AttestOptions{StatePath: dbPath, DrainID: testDrainID1})
		if err != nil {
			t.Fatalf("attest: %v", err)
		}
		assertDBUnmodified(t, dbPath, before)
		if att.Passed || att.ScopeVerified || !hasBlocker(att.Blockers, "enrollment_scope_mismatch") {
			t.Fatalf("trailing whitespace in enrollment.scope must fail closed, got passed=%v scopeVerified=%v blockers=%+v", att.Passed, att.ScopeVerified, att.Blockers)
		}
	})

	t.Run("empty_enrollment_scope_not_mutated_or_adopted", func(t *testing.T) {
		dbPath := seedCleanStateDB(t, t.TempDir(), testInstance1, testControlURL)
		execSQL(t, dbPath, `UPDATE enrollment SET scope = '' WHERE id = 1`)
		execSQL(t, dbPath, `
INSERT INTO worktree_releases
  (worktree_id, owner_run_id, owner_session_id, launch_id, receipt_id, os_mechanism, pid, proven_at, acknowledged_at, ready_for_release)
VALUES ('`+testWorktreeID+`', '`+testRunID+`', 'sess-1', 'launch-1', 'rcpt-1', 'linux_process_group', 11, '2026-12-21T00:00:00Z', NULL, 1)`)
		before := snapshotDBFiles(t, dbPath)
		att, err := Attest(ctx, AttestOptions{StatePath: dbPath, DrainID: testDrainID1})
		if err != nil {
			t.Fatalf("attest: %v", err)
		}
		assertDBUnmodified(t, dbPath, before)
		if att.Passed || att.ScopeVerified || !hasBlocker(att.Blockers, "enrollment_scope_empty") || !hasBlocker(att.Blockers, "pending_worktree_releases") {
			t.Fatalf("expected enrollment_scope_empty + preserved release, got %+v", att.Blockers)
		}
	})

	t.Run("mismatched_enrollment_scope", func(t *testing.T) {
		dbPath := seedCleanStateDB(t, t.TempDir(), testInstance1, testControlURL)
		execSQL(t, dbPath, `UPDATE enrollment SET scope = 'deadbeefdeadbeefdeadbeefdeadbeef' WHERE id = 1`)
		before := snapshotDBFiles(t, dbPath)
		att, err := Attest(ctx, AttestOptions{StatePath: dbPath, DrainID: testDrainID1})
		if err != nil {
			t.Fatalf("attest: %v", err)
		}
		assertDBUnmodified(t, dbPath, before)
		if att.Passed || att.ScopeVerified || !hasBlocker(att.Blockers, "enrollment_scope_mismatch") {
			t.Fatalf("expected enrollment_scope_mismatch, got %+v", att.Blockers)
		}
	})

	t.Run("missing_state_db", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "does-not-exist", "state.db")
		att, err := Attest(ctx, AttestOptions{StatePath: missing, DrainID: testDrainID1})
		if err != nil {
			t.Fatalf("attest: %v", err)
		}
		if att.Passed || !hasBlocker(att.Blockers, "state_db_missing") {
			t.Fatalf("expected state_db_missing, got %+v", att.Blockers)
		}
		if _, statErr := os.Stat(missing); !os.IsNotExist(statErr) {
			t.Fatalf("read-only attestation created missing state.db")
		}
	})

	t.Run("corrupt_state_db", func(t *testing.T) {
		corrupt := filepath.Join(t.TempDir(), "state.db")
		raw := []byte("not a valid sqlite database payload")
		if err := os.WriteFile(corrupt, raw, 0o600); err != nil {
			t.Fatalf("write corrupt db: %v", err)
		}
		att, err := Attest(ctx, AttestOptions{StatePath: corrupt, DrainID: testDrainID1})
		if err != nil {
			t.Fatalf("attest: %v", err)
		}
		if att.Passed || !hasBlocker(att.Blockers, "state_db_corrupt") {
			t.Fatalf("expected state_db_corrupt, got %+v", att.Blockers)
		}
		after, _ := os.ReadFile(corrupt)
		if !bytes.Equal(raw, after) {
			t.Fatal("corrupt state.db was modified")
		}
	})

	t.Run("resident_serve_running_lock_held", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := seedCleanStateDB(t, dir, testInstance1, testControlURL)
		lockPath := filepath.Join(dir, "resident", "state.db.lock")
		lock, err := oslock.Acquire(lockPath, oslock.NonBlocking)
		if err != nil {
			t.Fatalf("acquire resident lock: %v", err)
		}
		defer lock.Release()

		before := snapshotDBFiles(t, dbPath)
		att, err := Attest(ctx, AttestOptions{StatePath: dbPath, DrainID: testDrainID1})
		if err != nil {
			t.Fatalf("attest: %v", err)
		}
		assertDBUnmodified(t, dbPath, before)
		if att.Passed || att.ResidentStopped || !hasBlocker(att.Blockers, "resident_serve_running") {
			t.Fatalf("expected resident_serve_running, got passed=%v stopped=%v blockers=%+v", att.Passed, att.ResidentStopped, att.Blockers)
		}
	})
}

func makeInventory(drainID string, epoch int64, revByte string, instanceIDs []string, residuals ControlResiduals) *ControlInventory {
	dID := drainID
	instances := make([]AffectedInstance, 0, len(instanceIDs))
	for _, id := range instanceIDs {
		instances = append(instances, AffectedInstance{
			InstanceID:   id,
			TeamID:       testTeamID,
			InstanceKind: "member",
			Hostname:     "host-" + id[len(id)-3:],
			Revoked:      false,
			Reasons:      []string{"unrevoked"},
		})
	}
	drained := len(residuals.WorktreeClaims) == 0 &&
		len(residuals.ActiveRuns) == 0 &&
		len(residuals.ActiveSwitchHandoffs) == 0 &&
		len(residuals.PausingTasks) == 0 &&
		len(residuals.ActiveRelayTransfers) == 0 &&
		len(residuals.UnsettledGddIntents) == 0 &&
		len(residuals.UnsettledPrReviews) == 0
	return &ControlInventory{
		Drain: DrainStatus{
			State:        "draining",
			DrainID:      &dID,
			DrainEpoch:   epoch,
			StateVersion: epoch,
		},
		DrainID:        drainID,
		DrainEpoch:     epoch,
		Revision:       strings.Repeat(revByte, 64),
		ControlDrained: drained,
		InstanceCount:  int64(len(instances)),
		Instances:      instances,
		Residuals:      residuals,
	}
}

func TestEvaluateGateCoverageNegativeControlsAndPostReadinessInvalidation(t *testing.T) {
	ctx := context.Background()
	db1 := seedCleanStateDB(t, t.TempDir(), testInstance1, testControlURL)
	db2 := seedCleanStateDB(t, t.TempDir(), testInstance2, testControlURL)
	db3 := seedCleanStateDB(t, t.TempDir(), testInstance3, testControlURL)
	dbUnknown := seedCleanStateDB(t, t.TempDir(), testInstanceBad, testControlURL)

	att1, _ := Attest(ctx, AttestOptions{StatePath: db1, DrainID: testDrainID1, ExpectedControlURL: testControlURL})
	att2, _ := Attest(ctx, AttestOptions{StatePath: db2, DrainID: testDrainID1, ExpectedControlURL: testControlURL})
	att3, _ := Attest(ctx, AttestOptions{StatePath: db3, DrainID: testDrainID1, ExpectedControlURL: testControlURL})
	attUnknown, _ := Attest(ctx, AttestOptions{StatePath: dbUnknown, DrainID: testDrainID1, ExpectedControlURL: testControlURL})

	inv := makeInventory(testDrainID1, 1, "a", []string{testInstance1, testInstance2, testInstance3}, ControlResiduals{})

	// Happy path passes with 3/3 coverage and live re-verification.
	passVerdict := EvaluateGate(ctx, GateOptions{
		Inventory:          inv,
		Attestations:       []Attestation{*att1, *att2, *att3},
		ExpectedControlURL: testControlURL,
		LiveReverify:       true,
	})
	if !passVerdict.Passed || passVerdict.AttestedCount != 3 || passVerdict.ExpectedCount != 3 {
		t.Fatalf("expected passing gate verdict, got %+v", passVerdict)
	}

	// Missing / offline daemon fails closed even when other daemons are green.
	missing := EvaluateGate(ctx, GateOptions{
		Inventory:          inv,
		Attestations:       []Attestation{*att1, *att2},
		ExpectedControlURL: testControlURL,
	})
	if missing.Passed || !hasBlocker(missing.Blockers, "missing_instance_attestation") || len(missing.MissingInstances) != 1 || missing.MissingInstances[0] != testInstance3 {
		t.Fatalf("expected missing_instance_attestation for %s, got %+v", testInstance3, missing)
	}

	// Unknown / unattributed daemon fails closed.
	unknown := EvaluateGate(ctx, GateOptions{
		Inventory:          inv,
		Attestations:       []Attestation{*att1, *att2, *att3, *attUnknown},
		ExpectedControlURL: testControlURL,
	})
	if unknown.Passed || !hasBlocker(unknown.Blockers, "unknown_instance") {
		t.Fatalf("expected unknown_instance blocker, got %+v", unknown)
	}

	// Stale attestation bound to previous drain_id fails closed.
	staleAtt3, _ := Attest(ctx, AttestOptions{StatePath: db3, DrainID: testDrainID2, ExpectedControlURL: testControlURL})
	stale := EvaluateGate(ctx, GateOptions{
		Inventory:          inv,
		Attestations:       []Attestation{*att1, *att2, *staleAtt3},
		ExpectedControlURL: testControlURL,
	})
	if stale.Passed || !hasBlocker(stale.Blockers, "stale_attestation_drain_id") {
		t.Fatalf("expected stale_attestation_drain_id, got %+v", stale)
	}

	// Control-side residual blocks cutover even when all daemon attestations are clean.
	withResidual := makeInventory(testDrainID1, 1, "b", []string{testInstance1, testInstance2, testInstance3}, ControlResiduals{
		WorktreeClaims: []json.RawMessage{json.RawMessage(`{"worktree_id":"wt1"}`)},
	})
	residualVerdict := EvaluateGate(ctx, GateOptions{
		Inventory:          withResidual,
		Attestations:       []Attestation{*att1, *att2, *att3},
		ExpectedControlURL: testControlURL,
	})
	if residualVerdict.Passed || !hasBlocker(residualVerdict.Blockers, "control_residual_worktree_claims") {
		t.Fatalf("expected control_residual_worktree_claims, got %+v", residualVerdict)
	}

	// Control revision change between readiness and cutover invalidates prior verdict.
	changedInv := makeInventory(testDrainID1, 1, "c", []string{testInstance1, testInstance2, testInstance3}, ControlResiduals{})
	revChanged := EvaluateGate(ctx, GateOptions{
		Inventory:          changedInv,
		Attestations:       []Attestation{*att1, *att2, *att3},
		ExpectedControlURL: testControlURL,
		PriorVerdict:       passVerdict,
	})
	if revChanged.Passed || !hasBlocker(revChanged.Blockers, "prior_verdict_control_revision_changed") {
		t.Fatalf("expected prior_verdict_control_revision_changed, got %+v", revChanged)
	}

	// Post-readiness restart of resident serve on db2 invalidates live re-verification.
	lock2, err := oslock.Acquire(filepath.Join(filepath.Dir(db2), "resident", "state.db.lock"), oslock.NonBlocking)
	if err != nil {
		t.Fatalf("acquire resident lock for db2: %v", err)
	}
	restarted := EvaluateGate(ctx, GateOptions{
		Inventory:          inv,
		Attestations:       []Attestation{*att1, *att2, *att3},
		ExpectedControlURL: testControlURL,
		PriorVerdict:       passVerdict,
		LiveReverify:       true,
	})
	_ = lock2.Release()
	if restarted.Passed || !hasBlocker(restarted.Blockers, "post_attestation_resident_serve_running") {
		t.Fatalf("expected post_attestation_resident_serve_running, got %+v", restarted.Blockers)
	}

	// Post-readiness SQLite mutation on db3 invalidates both live re-verification AND prior verdict.
	execSQL(t, db3, `INSERT INTO meta (key, value) VALUES ('post_readiness_write', '1')`)
	mutatedLive := EvaluateGate(ctx, GateOptions{
		Inventory:          inv,
		Attestations:       []Attestation{*att1, *att2, *att3},
		ExpectedControlURL: testControlURL,
		PriorVerdict:       passVerdict,
		LiveReverify:       true,
	})
	if mutatedLive.Passed || !hasBlocker(mutatedLive.Blockers, "post_attestation_state_changed") {
		t.Fatalf("expected post_attestation_state_changed, got %+v", mutatedLive.Blockers)
	}
	att3After, _ := Attest(ctx, AttestOptions{StatePath: db3, DrainID: testDrainID1, ExpectedControlURL: testControlURL})
	mutatedPrior := EvaluateGate(ctx, GateOptions{
		Inventory:          inv,
		Attestations:       []Attestation{*att1, *att2, *att3After},
		ExpectedControlURL: testControlURL,
		PriorVerdict:       passVerdict,
	})
	if mutatedPrior.Passed || !hasBlocker(mutatedPrior.Blockers, "prior_verdict_daemon_state_changed") {
		t.Fatalf("expected prior_verdict_daemon_state_changed, got %+v", mutatedPrior.Blockers)
	}

	// Non-hex revision and zero state_version fail gate closed.
	badRevInv := makeInventory(testDrainID1, 1, "z", []string{testInstance1, testInstance2, testInstance3}, ControlResiduals{})
	badRevInv.Drain.StateVersion = 0
	badRevVerdict := EvaluateGate(ctx, GateOptions{
		Inventory:    badRevInv,
		Attestations: []Attestation{*att1, *att2, *att3},
	})
	if badRevVerdict.Passed ||
		!hasBlocker(badRevVerdict.Blockers, "invalid_inventory_revision") ||
		!hasBlocker(badRevVerdict.Blockers, "invalid_drain_state_version") {
		t.Fatalf("expected invalid_inventory_revision & invalid_drain_state_version, got %+v", badRevVerdict.Blockers)
	}

	// Reusing stale attestation files against --prior-verdict WITHOUT --live-reverify must fail closed,
	// whereas fresh attestations strictly newer than prior.EvaluatedAt with unchanged fingerprints pass.
	nonLivePrior := EvaluateGate(ctx, GateOptions{
		Inventory:          inv,
		Attestations:       []Attestation{*att1, *att2, *att3},
		ExpectedControlURL: testControlURL,
		LiveReverify:       false,
	})
	if !nonLivePrior.Passed {
		t.Fatalf("expected non-live prior verdict to pass: %+v", nonLivePrior.Blockers)
	}
	reusedWithoutLive := EvaluateGate(ctx, GateOptions{
		Inventory:          inv,
		Attestations:       []Attestation{*att1, *att2, *att3},
		ExpectedControlURL: testControlURL,
		PriorVerdict:       nonLivePrior,
		LiveReverify:       false,
	})
	if reusedWithoutLive.Passed || !hasBlocker(reusedWithoutLive.Blockers, "prior_verdict_stale_attestation_reused") {
		t.Fatalf("expected prior_verdict_stale_attestation_reused without --live-reverify, got %+v", reusedWithoutLive.Blockers)
	}
	// Re-attesting db1/db2/db3 with timestamps strictly newer than nonLivePrior.EvaluatedAt passes.
	futureNow := func() time.Time { return time.Now().UTC().Add(2 * time.Second) }
	att2After, _ := Attest(ctx, AttestOptions{StatePath: db2, DrainID: testDrainID1, ExpectedControlURL: testControlURL})
	baselineAfterMut := EvaluateGate(ctx, GateOptions{
		Inventory:          inv,
		Attestations:       []Attestation{*att1, *att2After, *att3After},
		ExpectedControlURL: testControlURL,
		LiveReverify:       false,
	})
	if !baselineAfterMut.Passed {
		t.Fatalf("expected fresh baseline verdict to pass: %+v", baselineAfterMut.Blockers)
	}
	fresh1, _ := Attest(ctx, AttestOptions{StatePath: db1, DrainID: testDrainID1, ExpectedControlURL: testControlURL, Now: futureNow})
	fresh2, _ := Attest(ctx, AttestOptions{StatePath: db2, DrainID: testDrainID1, ExpectedControlURL: testControlURL, Now: futureNow})
	fresh3, _ := Attest(ctx, AttestOptions{StatePath: db3, DrainID: testDrainID1, ExpectedControlURL: testControlURL, Now: futureNow})
	freshVerdict := EvaluateGate(ctx, GateOptions{
		Inventory:          inv,
		Attestations:       []Attestation{*fresh1, *fresh2, *fresh3},
		ExpectedControlURL: testControlURL,
		PriorVerdict:       baselineAfterMut,
		LiveReverify:       false,
	})
	if !freshVerdict.Passed {
		t.Fatalf("expected fresh attestations against prior verdict to pass, got %+v", freshVerdict.Blockers)
	}

	// LoadInventoryFile must fail closed on missing/null `instances` or `residuals` or unknown fields.
	badInvDir := t.TempDir()
	truncatedInv := filepath.Join(badInvDir, "truncated.json")
	if err := os.WriteFile(truncatedInv, []byte(`{"drain":{"state":"draining","drain_id":"`+testDrainID1+`","drain_epoch":1,"state_version":1},"drain_id":"`+testDrainID1+`","drain_epoch":1,"revision":"`+strings.Repeat("a", 64)+`","control_drained":true}`), 0o600); err != nil {
		t.Fatalf("write truncated inv: %v", err)
	}
	if _, err := LoadInventoryFile(truncatedInv); err == nil {
		t.Fatal("LoadInventoryFile must reject inventory missing required instances/residuals fields")
	}
	unknownFieldInv := filepath.Join(badInvDir, "unknown.json")
	if err := os.WriteFile(unknownFieldInv, []byte(`{"drain":{"state":"draining","drain_id":"`+testDrainID1+`","drain_epoch":1,"state_version":1},"drain_id":"`+testDrainID1+`","drain_epoch":1,"revision":"`+strings.Repeat("a", 64)+`","control_drained":true,"instance_count":0,"instances":[],"residuals":{"worktree_claims":[],"active_runs":[],"active_switch_handoffs":[],"pausing_tasks":[],"active_relay_transfers":[],"unsettled_gdd_intents":[],"unsettled_pr_reviews":[]},"extra":1}`), 0o600); err != nil {
		t.Fatalf("write unknown-field inv: %v", err)
	}
	if _, err := LoadInventoryFile(unknownFieldInv); err == nil {
		t.Fatal("LoadInventoryFile must reject inventory containing unknown fields")
	}

	// Large (>1 MiB) valid unpaginated inventory must NOT fail with the 1 MiB HTTP wire cap.
	largeInstances := make([]AffectedInstance, 0, 5500)
	for i := 0; i < 5500; i++ {
		largeInstances = append(largeInstances, AffectedInstance{
			InstanceID:   testInstance1,
			TeamID:       testTeamID,
			InstanceKind: "member",
			Hostname:     "fleet-host-with-long-hostname-for-size-check.internal.example.com",
			Revoked:      false,
			Reasons:      []string{"unrevoked", "worktree"},
		})
	}
	d1 := testDrainID1
	largeInv := ControlInventory{
		Drain:          DrainStatus{State: "draining", DrainID: &d1, DrainEpoch: 1, StateVersion: 1},
		DrainID:        testDrainID1,
		DrainEpoch:     1,
		Revision:       strings.Repeat("b", 64),
		ControlDrained: true,
		InstanceCount:  int64(len(largeInstances)),
		Instances:      largeInstances,
		Residuals: ControlResiduals{
			WorktreeClaims:       []json.RawMessage{},
			ActiveRuns:           []json.RawMessage{},
			ActiveSwitchHandoffs: []json.RawMessage{},
			PausingTasks:         []json.RawMessage{},
			ActiveRelayTransfers: []json.RawMessage{},
			UnsettledGddIntents:  []json.RawMessage{},
			UnsettledPrReviews:   []json.RawMessage{},
		},
	}
	largeRaw, err := json.Marshal(largeInv)
	if err != nil {
		t.Fatalf("marshal large inventory: %v", err)
	}
	if len(largeRaw) <= (1 << 20) {
		t.Fatalf("expected large inventory > 1 MiB, got %d bytes", len(largeRaw))
	}
	largeInvFile := filepath.Join(badInvDir, "large-inventory.json")
	if err := os.WriteFile(largeInvFile, largeRaw, 0o600); err != nil {
		t.Fatalf("write large inventory: %v", err)
	}
	if loadedLarge, err := LoadInventoryFile(largeInvFile); err != nil || loadedLarge.InstanceCount != int64(len(largeInstances)) {
		t.Fatalf("LoadInventoryFile should load >1 MiB valid inventory, got err=%v", err)
	}

	// Attestation and prior verdict loaders must reject missing or null required fields (e.g., counts removed).
	attMissingCounts := filepath.Join(badInvDir, "att-no-counts.json")
	rawAtt, _ := json.Marshal(att1)
	var attMap map[string]any
	_ = json.Unmarshal(rawAtt, &attMap)
	delete(attMap, "counts")
	noCountsBytes, _ := json.Marshal(attMap)
	_ = os.WriteFile(attMissingCounts, noCountsBytes, 0o600)
	if _, err := LoadAttestations([]string{attMissingCounts}, ""); err == nil {
		t.Fatal("LoadAttestations must reject attestation missing required `counts` object")
	}
	verdictNullMap := filepath.Join(badInvDir, "verdict-null-fp.json")
	rawVerdict, _ := json.Marshal(passVerdict)
	var verdictMap map[string]any
	_ = json.Unmarshal(rawVerdict, &verdictMap)
	verdictMap["daemon_fingerprints"] = nil
	nullFpBytes, _ := json.Marshal(verdictMap)
	_ = os.WriteFile(verdictNullMap, nullFpBytes, 0o600)
	if _, err := LoadGateVerdictFile(verdictNullMap); err == nil {
		t.Fatal("LoadGateVerdictFile must reject prior verdict with null daemon_fingerprints")
	}
}

func TestAttestCorruptWALAndHotJournalFailClosed(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := seedCleanStateDB(t, dir, testInstance1, testControlURL)

	// Create an uncheckpointed WAL containing a pending worktree release, then corrupt
	// the WAL header magic so SQLite's own recovery would silently ignore the WAL!
	// Attest MUST fail closed with `state_db_wal_corrupt` instead of reporting clean.
	writer, err := sql.Open("sqlite", sqlitecfg.DSN(dbPath))
	if err != nil {
		t.Fatalf("open writer: %v", err)
	}
	reader, err := sql.Open("sqlite", sqlitecfg.ReadOnlyWALDSN(dbPath))
	if err != nil {
		t.Fatalf("open reader: %v", err)
	}
	if _, err := writer.Exec(`PRAGMA wal_autocheckpoint = 0`); err != nil {
		t.Fatalf("disable autocheckpoint: %v", err)
	}
	rTx, err := reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatalf("begin reader tx: %v", err)
	}
	var n int
	_ = rTx.QueryRow(`SELECT count(*) FROM enrollment`).Scan(&n)
	if _, err := writer.Exec(`
INSERT INTO worktree_releases
  (worktree_id, owner_run_id, owner_session_id, launch_id, receipt_id, os_mechanism, pid, proven_at, acknowledged_at, ready_for_release)
VALUES ('` + testWorktreeID + `', '` + testRunID + `', 'sess-corrupt', 'launch-corrupt', 'rcpt-corrupt', 'linux_process_group', 99, '2026-12-21T00:00:00Z', NULL, 1)`); err != nil {
		t.Fatalf("insert wal release: %v", err)
	}
	walBytes, err := os.ReadFile(dbPath + "-wal")
	if err != nil || len(walBytes) < 64 {
		t.Fatalf("read uncheckpointed wal: err=%v len=%d", err, len(walBytes))
	}
	// Snapshot existing -shm bytes too so we also verify read-only attest never mutates -shm.
	shmBytesBefore, shmErr := os.ReadFile(dbPath + "-shm")
	_ = rTx.Rollback()
	_ = reader.Close()
	_ = writer.Close()

	// Restore uncheckpointed WAL (plus -shm if captured) into a fresh copy and corrupt WAL header.
	corruptDir := t.TempDir()
	corruptDB := seedCleanStateDB(t, corruptDir, testInstance1, testControlURL)
	corruptWAL := append([]byte(nil), walBytes...)
	corruptWAL[0] ^= 0xff // invalid WAL magic
	if err := os.WriteFile(corruptDB+"-wal", corruptWAL, 0o600); err != nil {
		t.Fatalf("write corrupt wal: %v", err)
	}
	if shmErr == nil {
		_ = os.WriteFile(corruptDB+"-shm", shmBytesBefore, 0o600)
	}

	att, err := Attest(ctx, AttestOptions{StatePath: corruptDB, DrainID: testDrainID1, ExpectedControlURL: testControlURL})
	if err != nil {
		t.Fatalf("Attest error: %v", err)
	}
	if att.Passed || !hasBlocker(att.Blockers, "state_db_wal_corrupt") {
		t.Fatalf("corrupt WAL must fail closed with state_db_wal_corrupt, got passed=%v blockers=%+v", att.Passed, att.Blockers)
	}
	if shmErr == nil {
		shmAfter, err := os.ReadFile(corruptDB + "-shm")
		if err != nil || !bytes.Equal(shmBytesBefore, shmAfter) {
			t.Fatalf("read-only attestation mutated existing -shm file")
		}
	}

	// Corrupting the salt on the trailing commit frame in WAL (which SQLite would treat as
	// an older checkpoint boundary and silently truncate!) MUST fail closed with state_db_wal_corrupt.
	saltCorruptDir := t.TempDir()
	saltCorruptDB := seedCleanStateDB(t, saltCorruptDir, testInstance1, testControlURL)
	saltCorruptWAL := append([]byte(nil), walBytes...)
	// Mutate the FINAL commit frame's salt1 to exact `header.salt1 - 1` (leaving a valid
	// active-epoch prefix before it!) so an older-suffix heuristic would have silently dropped
	// the final commit frame, while the strict verifier MUST fail closed with state_db_wal_corrupt.
	walPageSize := int(uint32(saltCorruptWAL[8])<<24 | uint32(saltCorruptWAL[9])<<16 | uint32(saltCorruptWAL[10])<<8 | uint32(saltCorruptWAL[11]))
	walFrameLen := walFrameHeaderSize + walPageSize
	walFrameCount := (len(saltCorruptWAL) - walHeaderSize) / walFrameLen
	if walFrameCount < 2 {
		t.Fatalf("expected >= 2 WAL frames so active-epoch prefix precedes mutated final frame, got %d", walFrameCount)
	}
	lastFrameOffset := walHeaderSize + (walFrameCount-1)*walFrameLen
	hdrSalt1 := uint32(saltCorruptWAL[16])<<24 | uint32(saltCorruptWAL[17])<<16 | uint32(saltCorruptWAL[18])<<8 | uint32(saltCorruptWAL[19])
	adjSalt1 := hdrSalt1 - 1
	saltCorruptWAL[lastFrameOffset+8] = byte(adjSalt1 >> 24)
	saltCorruptWAL[lastFrameOffset+9] = byte(adjSalt1 >> 16)
	saltCorruptWAL[lastFrameOffset+10] = byte(adjSalt1 >> 8)
	saltCorruptWAL[lastFrameOffset+11] = byte(adjSalt1)
	if err := os.WriteFile(saltCorruptDB+"-wal", saltCorruptWAL, 0o600); err != nil {
		t.Fatalf("write salt-corrupt wal: %v", err)
	}
	sAtt, err := Attest(ctx, AttestOptions{StatePath: saltCorruptDB, DrainID: testDrainID1, ExpectedControlURL: testControlURL})
	if err != nil {
		t.Fatalf("Attest salt-corrupt error: %v", err)
	}
	if sAtt.Passed || !hasBlocker(sAtt.Blockers, "state_db_wal_corrupt") {
		t.Fatalf("salt-corrupt WAL frame must fail closed with state_db_wal_corrupt, got passed=%v blockers=%+v", sAtt.Passed, sAtt.Blockers)
	}

	// Non-empty rollback -journal file must fail closed with state_db_hot_journal.
	journalDir := t.TempDir()
	journalDB := seedCleanStateDB(t, journalDir, testInstance1, testControlURL)
	if err := os.WriteFile(journalDB+"-journal", []byte("hot-journal-bytes"), 0o600); err != nil {
		t.Fatalf("write hot journal: %v", err)
	}
	jAtt, err := Attest(ctx, AttestOptions{StatePath: journalDB, DrainID: testDrainID1, ExpectedControlURL: testControlURL})
	if err != nil {
		t.Fatalf("Attest journal error: %v", err)
	}
	if jAtt.Passed || !hasBlocker(jAtt.Blockers, "state_db_hot_journal") {
		t.Fatalf("hot rollback journal must fail closed with state_db_hot_journal, got passed=%v blockers=%+v", jAtt.Passed, jAtt.Blockers)
	}
}

func execSQL(t *testing.T, dbPath, statement string) {
	t.Helper()
	db, err := sql.Open("sqlite", sqlitecfg.DSN(dbPath))
	if err != nil {
		t.Fatalf("open writer %s: %v", dbPath, err)
	}
	defer db.Close()
	if _, err := db.Exec(statement); err != nil {
		t.Fatalf("exec %q: %v", statement, err)
	}
	if _, err := db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
}
