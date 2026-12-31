package opencode

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/adaptertest"
)

const epoch = 1_781_517_600_000 // milliseconds

// nativeDB is a writable OpenCode database holding session "s1".
type nativeDB struct {
	t    *testing.T
	root string
	path string
	db   *sql.DB
}

func newNativeDB(t *testing.T) *nativeDB {
	t.Helper()
	root := t.TempDir()
	path := filepath.Join(root, "opencode.db")
	db, err := sql.Open("sqlite", path+"?_pragma=synchronous(off)&_pragma=journal_mode(wal)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	n := &nativeDB{t: t, root: root, path: path, db: db}
	n.exec(`
CREATE TABLE session (id TEXT PRIMARY KEY, directory TEXT, title TEXT, time_created INTEGER, time_updated INTEGER);
CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT, time_created INTEGER, time_updated INTEGER, data TEXT);
CREATE TABLE part (id TEXT PRIMARY KEY, session_id TEXT, message_id TEXT, time_created INTEGER, time_updated INTEGER, data TEXT);`)
	n.exec(`INSERT INTO session VALUES ('s1', ?, 'title', ?, ?)`, root, epoch, epoch)
	return n
}

func (n *nativeDB) exec(query string, args ...any) {
	n.t.Helper()
	if _, err := n.db.Exec(query, args...); err != nil {
		n.t.Fatal(err)
	}
}

func (n *nativeDB) message(id string, at int, data string) {
	n.t.Helper()
	n.exec(`INSERT INTO message VALUES (?, 's1', ?, ?, ?)`, id, at, at, data)
}

func (n *nativeDB) part(id, message string, at int, data string) {
	n.t.Helper()
	n.exec(`INSERT INTO part VALUES (?, 's1', ?, ?, ?, ?)`, id, message, at, at, data)
}

func userText(text string) string { return fmt.Sprintf(`{"role":"user","text":%q}`, text) }

func TestDatabaseSessionIsDiscovered(t *testing.T) {
	t.Parallel()
	db := newNativeDB(t)
	db.message("m1", epoch, userText("hi"))
	ref := adaptertest.Discover(t, Collector(), db.root)
	if ref.NativeSessionID != "s1" || ref.CWD != db.root {
		t.Fatalf("ref = %+v", ref)
	}
}

func TestDatabaseIsOpenedReadOnly(t *testing.T) {
	t.Parallel()
	db := newNativeDB(t)
	snapshot, err := openSQLiteSnapshot(context.Background(), db.path)
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()
	if _, err := snapshot.tx.Exec(`INSERT INTO session (id) VALUES ('forbidden')`); err == nil {
		t.Fatal("write succeeded")
	}
}

// Rows are revisions: each new or edited row becomes new immutable turns, even
// when rows share one timestamp, and unchanged rows are not replayed.
func TestRowRevisionsUploadOnce(t *testing.T) {
	t.Parallel()
	db := newNativeDB(t)
	db.message("m1", epoch, userText("first"))
	db.message("m2", epoch, userText("second"))
	engine := adaptertest.NewEngine(t, Collector(), db.root)
	engine.MustSync()
	engine.MustSync()
	if got := engine.Contents(); !slices.Equal(got, []string{"first", "second"}) {
		t.Fatalf("uploaded = %q", got)
	}

	db.message("m3", epoch, userText("third"))
	db.exec(`UPDATE message SET data = ? WHERE id = 'm2'`, userText("second, edited"))
	engine.MustSync()
	if got := engine.Contents()[2:]; !slices.Equal(got, []string{"second, edited", "third"}) {
		t.Fatalf("revisions = %q", got)
	}
	for i, turn := range engine.Turns {
		if turn.TurnSeq != i+1 {
			t.Fatalf("turn %d has turn_seq %d", i, turn.TurnSeq)
		}
	}
}

// A part edit counts even when its message is older than the overlap window.
func TestPartEditOfAnAgedMessageIsDetected(t *testing.T) {
	t.Parallel()
	db := newNativeDB(t)
	db.message("m1", epoch, `{"role":"assistant"}`)
	db.part("p1", "m1", epoch, `{"type":"text","text":"v1"}`)
	db.message("m2", epoch+20_000, userText("later"))
	reader := adaptertest.Read(t, Collector(), adaptertest.Discover(t, Collector(), db.root))
	if got := adaptertest.Contents(reader.Poll().Turns); !slices.Equal(got, []string{"v1", "later"}) {
		t.Fatalf("first poll = %q", got)
	}
	db.exec(`UPDATE part SET time_updated = ?, data = '{"type":"text","text":"v2"}' WHERE id = 'p1'`, epoch+21_000)
	if got := adaptertest.Contents(reader.Poll().Turns); !slices.Equal(got, []string{"v2"}) {
		t.Fatalf("second poll = %q", got)
	}
}

// One row can yield more turns than a batch holds. When it is edited after a
// partial upload, the acknowledged count of the old revision must not suppress
// the new one.
func TestRevisedRowSplitAcrossBatchesIsNotSuppressed(t *testing.T) {
	t.Parallel()
	db := newNativeDB(t)
	db.message("m1", epoch, `{"role":"assistant"}`)
	tool := func(i int, output string) string {
		return fmt.Sprintf(`{"type":"tool","id":"c%02d","name":"read","state":{"status":"completed","input":{"path":"a"},"output":%q}}`, i, output)
	}
	tx, err := db.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := range 51 { // 51 calls and 51 results
		if _, err := tx.Exec(`INSERT INTO part VALUES (?, 's1', 'm1', ?, ?, ?)`, fmt.Sprintf("p%02d", i), epoch, epoch, tool(i, "original")); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	engine := adaptertest.NewEngine(t, Collector(), db.root)
	engine.FailUpload = 2
	if err := engine.Sync(); !errors.Is(err, adaptertest.ErrUpload) {
		t.Fatalf("sync = %v", err)
	}
	db.exec(`UPDATE part SET time_updated = ?, data = ? WHERE id = 'p00'`, epoch+2000, tool(0, "revised"))
	engine.Rebind()
	engine.MustSync()
	if !slices.Contains(engine.Contents()[100:], "revised") {
		t.Fatalf("revised row suppressed; %d turns uploaded", len(engine.Turns))
	}
}

// hookedSource runs a hook between the session check and the row reads.
type hookedSource func(context.Context) error

func (h hookedSource) OpenGeneration(ctx context.Context, ref collector.SourceRef, cursor collector.SourceCursor) (collector.SnapshotGeneration, error) {
	return openSQLiteGeneration(ctx, ref, cursor, h)
}

// A session rebound to another directory mid-read must not leak its new rows
// under the old authorization.
func TestSessionRebindDuringReadIsInvisible(t *testing.T) {
	t.Parallel()
	db := newNativeDB(t)
	db.message("m1", epoch, userText("authorized"))
	ref := adaptertest.Discover(t, Collector(), db.root)
	rebind := hookedSource(func(context.Context) error {
		db.exec(`UPDATE session SET directory = '/personal' WHERE id = 's1'`)
		db.message("m2", epoch+1000, userText("secret"))
		return nil
	})
	cursor := collector.SourceCursor{SourceID: ref.SourceID}
	delta, err := collector.DecodeSnapshotSource(context.Background(), ref, cursor, rebind, decoder{})
	if err != nil {
		t.Fatal(err)
	}
	if got := adaptertest.Contents(delta.Turns); !slices.Equal(got, []string{"authorized"}) {
		t.Fatalf("turns = %q", got)
	}
	if _, err := Collector().ParseIncremental(context.Background(), ref, cursor, nil); !errors.Is(err, collector.ErrSourceIdentityMismatch) {
		t.Fatalf("next parse = %v, want ErrSourceIdentityMismatch", err)
	}
}

// The identity check reads the driver's own open handle, not the pathname.
func TestDriverHandleMatchesOnlyThePinnedFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	first, second := newNativeDB(t), newNativeDB(t)
	snapshot, err := openSQLiteSnapshot(ctx, first.path)
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()
	for path, same := range map[string]bool{first.path: true, second.path: false} {
		file, info, err := collector.OpenRegularFile(path)
		if err != nil {
			t.Fatal(err)
		}
		id := collector.FileID(file, info)
		_, got, err := sqliteMainSameFile(ctx, snapshot.conn, file, info, id)
		_ = file.Close()
		if err != nil || got != same || id == "" {
			t.Fatalf("%s: same = %v, id %q, err %v; want %v", path, got, id, err, same)
		}
	}
}
