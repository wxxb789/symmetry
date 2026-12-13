package state

import (
	"context"
	"database/sql"
	"testing"
)

// seedLegacyHarnessKind writes pre-cutover rows the way an upgraded daemon finds them:
// a plain `claude` identity plus (for one session) a canonical twin that already exists.
func seedLegacyHarnessKind(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open raw store: %v", err)
	}
	defer db.Close()
	statements := []string{
		`INSERT INTO managed_launches (run_id, harness_kind, native_session_id, repository_slug, worktree_path, toplevel_fs_id, git_dir_fs_id, common_dir_fs_id, launched_at)
		 VALUES ('run-legacy', 'claude', 'sess-1', 'repo', 'wt', 'top', 'git', 'common', '2026-12-13T00:00:00Z')`,
		`INSERT INTO managed_launches (run_id, harness_kind, native_session_id, repository_slug, worktree_path, toplevel_fs_id, git_dir_fs_id, common_dir_fs_id, launched_at)
		 VALUES ('run-twin', 'claude', 'sess-2', 'repo', 'wt', 'top', 'git', 'common', '2026-12-13T00:00:00Z')`,
		`INSERT INTO managed_launches (run_id, harness_kind, native_session_id, repository_slug, worktree_path, toplevel_fs_id, git_dir_fs_id, common_dir_fs_id, launched_at)
		 VALUES ('run-twin', 'claude_code', 'sess-2', 'repo', 'wt-canonical', 'top', 'git', 'common', '2026-12-13T00:00:00Z')`,
		`INSERT INTO switch_receipts (switch_id, seeded_target_session_id, marker_sha256, source_session_id, source_harness_kind, source_incarnation_seq, target_incarnation_seq, target_up_to_turn_seq, entry_digests_json, recorded_at)
		 VALUES ('switch-1', 'target-1', 'marker', 'source-1', 'claude', 1, 1, 0, '[]', '2026-12-13T00:00:00Z')`,
		`INSERT INTO switch_seed_attempts (switch_id, staging_dir, target_kind, state, created_at, updated_at)
		 VALUES ('switch-1', '/staging', 'claude', 'staged', '2026-12-13T00:00:00Z', '2026-12-13T00:00:00Z')`,
	}
	for _, statement := range statements {
		if _, err := db.Exec(statement); err != nil {
			t.Fatalf("seed legacy harness kind: %v", err)
		}
	}
}

func TestOpenRewritesLegacyClaudeHarnessKind(t *testing.T) {
	store, path := openStore(t)
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	seedLegacyHarnessKind(t, path)

	for attempt := 1; attempt <= 2; attempt++ {
		reopened, err := Open(path)
		if err != nil {
			t.Fatalf("reopen %d: %v", attempt, err)
		}
		ctx := context.Background()

		var kinds []string
		rows, err := reopened.writeDB.QueryContext(ctx,
			`SELECT harness_kind || ':' || run_id || ':' || native_session_id FROM managed_launches ORDER BY run_id, native_session_id`)
		if err != nil {
			t.Fatalf("read managed launches: %v", err)
		}
		for rows.Next() {
			var row string
			if err := rows.Scan(&row); err != nil {
				t.Fatalf("scan managed launch: %v", err)
			}
			kinds = append(kinds, row)
		}
		_ = rows.Close()
		want := []string{"claude_code:run-legacy:sess-1", "claude_code:run-twin:sess-2"}
		if len(kinds) != len(want) || kinds[0] != want[0] || kinds[1] != want[1] {
			t.Fatalf("reopen %d managed launches = %v, want %v", attempt, kinds, want)
		}

		var receiptKind, seedKind string
		if err := reopened.writeDB.QueryRowContext(ctx,
			`SELECT source_harness_kind FROM switch_receipts WHERE switch_id = 'switch-1'`).Scan(&receiptKind); err != nil {
			t.Fatalf("read switch receipt: %v", err)
		}
		if err := reopened.writeDB.QueryRowContext(ctx,
			`SELECT target_kind FROM switch_seed_attempts WHERE switch_id = 'switch-1'`).Scan(&seedKind); err != nil {
			t.Fatalf("read switch seed attempt: %v", err)
		}
		if receiptKind != "claude_code" || seedKind != "claude_code" {
			t.Fatalf("reopen %d switch identities = %q/%q, want claude_code", attempt, receiptKind, seedKind)
		}
		if err := reopened.Close(); err != nil {
			t.Fatalf("close reopened %d: %v", attempt, err)
		}
	}
}
