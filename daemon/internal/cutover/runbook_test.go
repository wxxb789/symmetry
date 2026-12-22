package cutover

import (
	"bufio"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/oslock"
	"github.com/wxxb789/symmetry/daemon/internal/sqlitecfg"
)

// Verifies every SQLite SQL query and source-file citation in docs/runbooks/deployment.md §11.1
// against a real SQLite state.db schema so the runbook can never drift from live code.
func TestRunbookSQLiteQueriesAndSourceReferences(t *testing.T) {
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	deploymentPath := filepath.Join(repoRoot, "docs", "runbooks", "deployment.md")
	raw, err := os.ReadFile(deploymentPath)
	if err != nil {
		t.Fatalf("read deployment.md: %v", err)
	}
	doc := string(raw)

	// 1. Solo §4 cutover warning MUST appear BEFORE `docker compose ... stop -t 60`.
	soloStopIdx := strings.Index(doc, "docker compose -f compose.solo.yaml --env-file .env.solo stop -t 60")
	soloWarnIdx := strings.Index(doc, "Cutover warning (before stopping or upgrading Solo")
	if soloStopIdx < 0 || soloWarnIdx < 0 || soloWarnIdx >= soloStopIdx {
		t.Fatalf("Solo §4 cutover warning (idx=%d) must appear before compose.solo.yaml stop (idx=%d)", soloWarnIdx, soloStopIdx)
	}

	// 2. Every cited repository source path in §11.1 must exist on disk.
	secIdx := strings.Index(doc, "### 11.1 Legacy-fleet cutover bridge")
	if secIdx < 0 {
		t.Fatal("deployment.md missing §11.1 Legacy-fleet cutover bridge")
	}
	sec := doc[secIdx:]
	if nextIdx := strings.Index(sec, "\n## 12."); nextIdx > 0 {
		sec = sec[:nextIdx]
	}

	srcRefRe := regexp.MustCompile("`((?:control|daemon)/[A-Za-z0-9_./-]+\\.(?:ex|exs|go)):([0-9]+)`")
	matches := srcRefRe.FindAllStringSubmatch(sec, -1)
	if len(matches) < 6 {
		t.Fatalf("expected >= 6 line-anchored source file references in §11.1, found %d", len(matches))
	}
	for _, m := range matches {
		target := filepath.Join(repoRoot, filepath.FromSlash(m[1]))
		lineNo, err := strconv.Atoi(m[2])
		if err != nil || lineNo < 1 {
			t.Fatalf("invalid line anchor %s:%s", m[1], m[2])
		}
		f, err := os.Open(target)
		if err != nil {
			t.Fatalf("runbook §11.1 cites missing source file %s: %v", m[1], err)
		}
		scanner := bufio.NewScanner(f)
		lines := 0
		var targetLine string
		for scanner.Scan() {
			lines++
			if lines == lineNo {
				targetLine = strings.TrimSpace(scanner.Text())
			}
		}
		_ = f.Close()
		if lineNo > lines || targetLine == "" {
			t.Fatalf("runbook §11.1 cites invalid or blank line anchor %s:%d (file has %d lines)", m[1], lineNo, lines)
		}
	}

	// 3. Extract the SQLite SQL block from Step 2 and execute every statement read-only
	// against a real daemon state.db.
	step2Idx := strings.Index(sec, "#### Step 2")
	step3Idx := strings.Index(sec, "#### Step 3")
	if step2Idx < 0 || step3Idx < 0 || step2Idx >= step3Idx {
		t.Fatalf("missing Step 2 / Step 3 headings in §11.1")
	}
	step2 := sec[step2Idx:step3Idx]
	sqlBlockRe := regexp.MustCompile("(?s)```sql\\s*(.*?)\\s*```")
	sqlMatch := sqlBlockRe.FindStringSubmatch(step2)
	if len(sqlMatch) < 2 {
		t.Fatal("missing ```sql block in deployment.md §11.1 Step 2")
	}
	sqliteBlock := sqlMatch[1]
	if !strings.Contains(sqliteBlock, "launch_state") || !strings.Contains(sqliteBlock, "state") {
		t.Fatalf("Step 2 SQLite query must inspect both launch_state and state:\n%s", sqliteBlock)
	}

	dbPath := seedCleanStateDB(t, t.TempDir(), testInstance1, testControlURL)
	// Seed every blocker class (including empty-string ack and non-1 ready_for_release)
	// so the test proves the runbook SQL queries actually DETECT blockers, not just parse.
	execSQL(t, dbPath, `
INSERT INTO worktree_releases
  (worktree_id, owner_run_id, owner_session_id, launch_id, receipt_id, os_mechanism, pid, proven_at, acknowledged_at, ready_for_release)
VALUES ('`+testWorktreeID+`', '`+testRunID+`', 'sess-rb', 'launch-rb', 'rcpt-rb', 'linux_process_group', 11, '2026-12-21T00:00:00Z', '', 2);
INSERT INTO local_worktree_locks
  (worktree_id, owner_run_id, owner_session_id, launch_id, receipt_id, launch_state, state, claimed_at, updated_at)
VALUES ('`+testWorktreeID+`', '`+testRunID+`', 'sess-rb', 'launch-rb', 'rcpt-rb', 'starting', 'claimed', '2026-12-21T00:00:00Z', '2026-12-21T00:00:00Z');
INSERT INTO outbox (id, kind, payload, created_at, attempts, acked_at)
VALUES ('rb-outbox-1', 'switch_completion', X'7B7D', '2026-12-21T00:00:00Z', 1, '');`)

	db, err := sql.Open("sqlite", sqlitecfg.ReadOnlyWALDSN(dbPath))
	if err != nil {
		t.Fatalf("open read-only db: %v", err)
	}
	defer db.Close()

	stmts := strings.Split(sqliteBlock, ";")
	executed := 0
	for _, rawStmt := range stmts {
		stmt := strings.TrimSpace(rawStmt)
		if stmt == "" {
			continue
		}
		rows, err := db.QueryContext(context.Background(), stmt)
		if err != nil {
			t.Fatalf("runbook Step 2 SQLite query failed:\n%s\nerr: %v", stmt, err)
		}
		rowCount := 0
		for rows.Next() {
			rowCount++
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatalf("runbook Step 2 SQLite query rows err: %v", err)
		}
		rows.Close()
		if rowCount != 1 {
			t.Fatalf("runbook Step 2 SQLite query %d returned %d rows, want 1 seeded blocker row:\n%s", executed+1, rowCount, stmt)
		}
		executed++
	}
	if executed != 4 {
		t.Fatalf("expected 4 SQLite queries in §11.1 Step 2, executed %d", executed)
	}

	// 4. Verify kubernetes.md and symmetryd-onboarding.md reference §11.1 and pre-recover scope check.
	for _, name := range []string{"kubernetes.md", "symmetryd-onboarding.md"} {
		body, err := os.ReadFile(filepath.Join(repoRoot, "docs", "runbooks", name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		text := string(body)
		if !strings.Contains(text, "deployment.md#111-legacy-fleet-cutover-bridge-last_stop_proof-envelope-upgrade") {
			t.Fatalf("%s must link to deployment.md §11.1", name)
		}
		if !strings.Contains(text, "symmetryd cutover attest") || !strings.Contains(text, "launch_state") {
			t.Fatalf("%s must reference symmetryd cutover attest and launch_state", name)
		}
	}
}

func TestAttestChangedSnapshotFailsClosedAndQuiescentValidAttestation(t *testing.T) {
	ctx := context.Background()

	t.Run("changed_snapshot_emits_state_db_mutated_during_attestation", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := seedCleanStateDB(t, dir, testInstance1, testControlURL)
		const updatedURL = "https://changed-control.example:8443"
		testBeforePostMetadataHook = func(absPath string) {
			execSQL(t, absPath, `UPDATE enrollment SET control_url = '`+updatedURL+`' WHERE id = 1`)
		}
		t.Cleanup(func() { testBeforePostMetadataHook = nil })

		att, err := Attest(ctx, AttestOptions{
			StatePath:          dbPath,
			DrainID:            testDrainID1,
			ExpectedControlURL: testControlURL,
		})
		if err != nil {
			t.Fatalf("Attest error: %v", err)
		}
		if att.Passed || !hasBlocker(att.Blockers, "state_db_mutated_during_attestation") {
			t.Fatalf("concurrent snapshot mutation must fail closed with state_db_mutated_during_attestation, got passed=%v blockers=%+v", att.Passed, att.Blockers)
		}
	})

	t.Run("quiescent_running_serve_attestation_reports_url_without_mutation_blocker", func(t *testing.T) {
		dir := t.TempDir()
		dbPath := seedCleanStateDB(t, dir, testInstance1, testControlURL)
		lockPath := filepath.Join(dir, "resident", "state.db.lock")
		lock, err := oslock.Acquire(lockPath, oslock.NonBlocking)
		if err != nil {
			t.Fatalf("acquire resident lock: %v", err)
		}
		defer lock.Release()

		before := snapshotDBFiles(t, dbPath)
		att, err := Attest(ctx, AttestOptions{
			StatePath:          dbPath,
			DrainID:            testDrainID1,
			ExpectedControlURL: testControlURL,
		})
		if err != nil {
			t.Fatalf("Attest error: %v", err)
		}
		assertDBUnmodified(t, dbPath, before)
		if att.Passed || !hasBlocker(att.Blockers, "resident_serve_running") {
			t.Fatalf("expected resident_serve_running on live serve, got passed=%v blockers=%+v", att.Passed, att.Blockers)
		}
		if hasBlocker(att.Blockers, "state_db_mutated_during_attestation") {
			t.Fatalf("quiescent snapshot must not report state_db_mutated_during_attestation: %+v", att.Blockers)
		}
		if att.ControlURL != testControlURL {
			t.Fatalf("expected ControlURL %q, got %q", testControlURL, att.ControlURL)
		}
	})
}
