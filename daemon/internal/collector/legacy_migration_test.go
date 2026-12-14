package collector

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/state"
)

const legacyMigrationSourceID = "src-legacy-migration"

// seedLegacyCollectorDB writes one legacy collector database with a cursor, a
// pending outbox stage carrying an in-flight marker, and an undelivered
// quarantine receipt. When unprefixed is true the cursor/outbox tables use the
// oldest `cursors` / `outbox` names.
func seedLegacyCollectorDB(t *testing.T, dir string, unprefixed bool) string {
	t.Helper()
	path := filepath.Join(dir, LegacyCollectorDBName)
	store, err := openTestCursorStore(t, path)
	if err != nil {
		t.Fatalf("open legacy store: %v", err)
	}
	ctx := context.Background()
	receipt := QuarantineReceipt{
		ReceiptID:       "rcpt-legacy-1",
		SourceID:        legacyMigrationSourceID,
		SourceKind:      "claude_code",
		NativeSessionID: "sess-legacy",
		TurnSeq:         4,
		Reason:          "legacy quarantine",
	}
	if err := store.Save(ctx, testCursor(legacyMigrationSourceID, 1024, 4), 0, []QuarantineReceipt{receipt}); err != nil {
		t.Fatalf("seed legacy cursor: %v", err)
	}
	stage := OutboxStage{
		SourceID: legacyMigrationSourceID,
		StageID:  "stage-legacy-1",
		Auth: OutboxAuthRef{
			Kind:            "claude_code",
			NativeSessionID: "sess-legacy",
			AuthFingerprint: "fp-legacy",
			Binding:         Binding{Origin: OriginLocalAdhoc, RepositorySlug: "org/legacy"},
		},
		BaseCursor:    SourceCursor{SourceID: legacyMigrationSourceID},
		Cursor:        testCursor(legacyMigrationSourceID, 1100, 5),
		InFlightBatch: &OutboxInFlight{BatchID: "11111111-1111-4111-8111-111111111111", BatchIndex: 0},
		Batches: []EncodedBatch{{
			BatchID:           "11111111-1111-4111-8111-111111111111",
			IncarnationSeq:    1,
			TurnCount:         1,
			FirstTurnSeq:      4,
			LastTurnSeq:       4,
			DecompressedBytes: 16,
			CompressedBytes:   8,
			Payload:           []byte("payload"),
		}},
	}
	if err := store.StageOutbox(ctx, stage, 1, nil); err != nil {
		t.Fatalf("seed legacy outbox: %v", err)
	}
	if unprefixed {
		for _, rename := range [][2]string{
			{"collector_cursors", "cursors"},
			{"collector_outbox", "outbox"},
		} {
			if _, err := store.writeDB.ExecContext(ctx, "ALTER TABLE "+rename[0]+" RENAME TO "+rename[1]); err != nil {
				t.Fatalf("rename legacy table %s: %v", rename[0], err)
			}
		}
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close legacy store: %v", err)
	}
	return path
}

func TestMigrateLegacyCollectorDBImportsAndRetires(t *testing.T) {
	for _, testCase := range []struct {
		name       string
		unprefixed bool
	}{
		{name: "current table names"},
		{name: "oldest table names", unprefixed: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			dir := t.TempDir()
			legacyPath := seedLegacyCollectorDB(t, dir, testCase.unprefixed)
			statePath := filepath.Join(dir, "state.db")
			ctx := context.Background()

			migrated, err := MigrateLegacyCollectorDB(ctx, statePath)
			if err != nil {
				t.Fatalf("migrate: %v", err)
			}
			if !migrated {
				t.Fatal("migration reported no legacy database")
			}
			if _, err := os.Stat(legacyPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("legacy collector.db still exists: %v", err)
			}
			retired, err := filepath.Glob(legacyPath + ".migrated-*")
			if err != nil || len(retired) != 1 {
				t.Fatalf("quarantined legacy database = %v err=%v", retired, err)
			}

			store, err := state.Open(statePath)
			if err != nil {
				t.Fatalf("open migrated state: %v", err)
			}
			defer store.Close()
			write, read := store.Pools()
			cursors, err := OpenCursorStore(Pools{Write: write, Read: read, Path: statePath})
			if err != nil {
				t.Fatalf("open collector tables in state.db: %v", err)
			}
			defer cursors.Close()

			cursor, found, err := cursors.Load(ctx, legacyMigrationSourceID)
			if err != nil || !found {
				t.Fatalf("migrated cursor found=%v err=%v", found, err)
			}
			if cursor.CommittedOffset != 1024 || cursor.LastTurnSeq != 4 || cursor.Revision != 1 {
				t.Fatalf("migrated cursor = %+v", cursor)
			}
			stage, pending, err := cursors.LoadOutbox(ctx, legacyMigrationSourceID)
			if err != nil || !pending {
				t.Fatalf("migrated outbox pending=%v err=%v", pending, err)
			}
			if stage.StageID != "stage-legacy-1" || stage.InFlightBatch == nil {
				t.Fatalf("migrated outbox stage = %+v", stage)
			}
			receipts, err := cursors.ListPendingQuarantineReceipts(ctx)
			if err != nil {
				t.Fatalf("list migrated receipts: %v", err)
			}
			if len(receipts) != 1 || receipts[0].ReceiptID != "rcpt-legacy-1" {
				t.Fatalf("migrated receipts = %+v", receipts)
			}

			again, err := MigrateLegacyCollectorDB(ctx, statePath)
			if err != nil || again {
				t.Fatalf("second migration = %v err=%v, want no-op", again, err)
			}
		})
	}
}

func TestMigrateLegacyCollectorDBFailsClosedOnCorruptDatabase(t *testing.T) {
	dir := t.TempDir()
	legacyPath := filepath.Join(dir, LegacyCollectorDBName)
	if err := os.WriteFile(legacyPath, []byte("this is not a sqlite database"), 0o600); err != nil {
		t.Fatalf("write corrupt legacy database: %v", err)
	}
	statePath := filepath.Join(dir, "state.db")

	migrated, err := MigrateLegacyCollectorDB(context.Background(), statePath)
	if err == nil || migrated {
		t.Fatalf("corrupt migration migrated=%v err=%v, want a hard error", migrated, err)
	}
	if _, statErr := os.Stat(legacyPath); statErr != nil {
		t.Fatalf("corrupt legacy database was removed: %v", statErr)
	}
	if retired, _ := filepath.Glob(legacyPath + ".migrated-*"); len(retired) != 0 {
		t.Fatalf("corrupt legacy database was quarantined: %v", retired)
	}
	if _, statErr := os.Stat(statePath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("corrupt migration touched %s: %v", statePath, statErr)
	}
}

func TestMigrateLegacyCollectorDBFailsClosedOnOutboxConflict(t *testing.T) {
	dir := t.TempDir()
	legacyPath := seedLegacyCollectorDB(t, dir, false)
	statePath := filepath.Join(dir, "state.db")

	// state.db already has a different pending stage for the same source (for
	// example a crash after an earlier migration committed but before the
	// legacy file was retired, followed by advance of a new stage).
	store, err := state.Open(statePath)
	if err != nil {
		t.Fatalf("open state: %v", err)
	}
	write, read := store.Pools()
	cursors, err := OpenCursorStore(Pools{Write: write, Read: read, Path: statePath})
	if err != nil {
		t.Fatalf("open collector tables: %v", err)
	}
	stage := OutboxStage{
		SourceID: legacyMigrationSourceID,
		StageID:  "stage-state-2",
		Auth:     OutboxAuthRef{Kind: "claude_code", Binding: Binding{Origin: OriginLocalAdhoc, RepositorySlug: "org/legacy"}},
		Cursor:   testCursor(legacyMigrationSourceID, 1200, 6),
		Batches:  []EncodedBatch{{BatchID: "22222222-2222-4222-8222-222222222222", TurnCount: 1}},
	}
	if err := cursors.StageOutbox(context.Background(), stage, 0, nil); err != nil {
		t.Fatalf("seed conflicting outbox: %v", err)
	}

	migrated, err := MigrateLegacyCollectorDB(context.Background(), statePath)
	if err == nil || migrated || !strings.Contains(err.Error(), "pending outbox conflict") {
		t.Fatalf("conflict migration migrated=%v err=%v", migrated, err)
	}
	if _, statErr := os.Stat(legacyPath); statErr != nil {
		t.Fatalf("conflicting legacy database was removed: %v", statErr)
	}
	_, pending, loadErr := cursors.LoadOutbox(context.Background(), legacyMigrationSourceID)
	if loadErr != nil || !pending {
		t.Fatalf("state.db stage lost: pending=%v err=%v", pending, loadErr)
	}
	_ = cursors.Close()
	_ = store.Close()
}
