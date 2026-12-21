package cutover

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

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

	srcRefRe := regexp.MustCompile("`((?:control|daemon)/[A-Za-z0-9_./-]+\\.(?:ex|exs|go))`")
	matches := srcRefRe.FindAllStringSubmatch(sec, -1)
	if len(matches) < 6 {
		t.Fatalf("expected >= 6 source file references in §11.1, found %d", len(matches))
	}
	for _, m := range matches {
		target := filepath.Join(repoRoot, filepath.FromSlash(m[1]))
		if _, err := os.Stat(target); err != nil {
			t.Fatalf("runbook §11.1 cites missing source file %s: %v", m[1], err)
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
		for rows.Next() {
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatalf("runbook Step 2 SQLite query rows err: %v", err)
		}
		rows.Close()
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
