package collector

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

func TestStagedBatchesReplayByteIdenticallyUntilAcknowledged(t *testing.T) {
	t.Parallel()
	for name, mutate := range map[string]func(*testing.T, string){
		"source grew":      func(t *testing.T, path string) { appendLines(t, path, user("later")) },
		"source compacted": func(t *testing.T, path string) { writeFile(t, path, jsonLine(t, user("summary"))) },
		"source deleted": func(t *testing.T, path string) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ref := newSource(t, "s", user("one"), user("two"))
			r := newRig(t, ref)
			var staged []EncodedBatch
			r.uploader.fail = func(int, EncodedBatch) error {
				stage, _ := r.stage(ref.SourceID)
				staged = stage.Batches
				return ErrUploadOutcomeUncertain
			}
			if err := r.engine().Sync(context.Background()); !errors.Is(err, ErrUploadOutcomeUncertain) {
				t.Fatalf("Sync with a lost ACK: %v", err)
			}
			sent := r.uploader.attempts[0]
			if len(staged) != 1 || !bytes.Equal(staged[0].Payload, sent.Payload) {
				t.Fatal("the bytes sent were not durable before the upload")
			}
			if _, ok := r.cursor(ref.SourceID); ok {
				t.Fatal("cursor advanced without an ACK")
			}

			mutate(t, ref.Path)
			if name == "source deleted" {
				// Replay does not depend on discovery finding the source again.
				r.provider.set()
			}
			r.uploader.fail = nil
			if err := r.engine().Flush(context.Background()); err != nil {
				t.Fatal(err)
			}
			replayed := r.uploader.acked[0]
			if replayed.BatchID != sent.BatchID || !bytes.Equal(replayed.Payload, sent.Payload) {
				t.Fatal("replay differs from the first attempt")
			}
			if cursor, ok := r.cursor(ref.SourceID); !ok || cursor.LastTurnSeq != 2 {
				t.Fatalf("cursor after ACK: %+v", cursor)
			}
		})
	}
}

func writeFile(t testing.TB, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSessionProvenanceIsStableAcrossPassesAndUploads(t *testing.T) {
	t.Parallel()
	first := line{Role: RoleUser, Content: "one", Title: "title", Branch: "main", At: testTime.Add(-time.Hour)}
	ref := newSource(t, "s", first)
	r := newRig(t, ref)
	r.uploader.fail = func(n int, _ EncodedBatch) error {
		if n == 1 {
			return ErrUploadOutcomeUncertain
		}
		return nil
	}
	if err := r.engine().Sync(context.Background()); err == nil {
		t.Fatal("expected the first upload to fail")
	}
	appendLines(t, ref.Path, line{Role: RoleUser, Content: "two", At: testTime})
	r.sync() // drains the old stage, then uploads the appended turn
	if len(r.uploader.acked) != 2 {
		t.Fatalf("acked %d batches", len(r.uploader.acked))
	}
	a, b := request(t, r.uploader.acked[0]).Sessions[0], request(t, r.uploader.acked[1]).Sessions[0]
	if a.StartedAt != b.StartedAt || a.StartedAt != formatV2Timestamp(first.At) || b.GitBranch != "main" || a.GitBranch != "main" {
		t.Fatalf("session drifted:\n%+v\n%+v", a, b)
	}
	cursor, _ := r.cursor(ref.SourceID)
	if cursor.Session == nil || cursor.Session.Title != "title" || !cursor.Session.StartedAt.Equal(first.At) {
		t.Fatalf("persisted session: %+v", cursor.Session)
	}
}

func TestRestartedCollectorUploadsOnlyNewTurns(t *testing.T) {
	t.Parallel()
	ref := newSource(t, "s", user("one"))
	r := newRig(t, ref)
	state := statetest.Open(t)
	restart := func() {
		path := state.Path()
		if err := state.Close(); err != nil {
			t.Fatal(err)
		}
		state = statetest.OpenAt(t, path)
	}
	pass := func() {
		write, read := state.Pools()
		store, err := OpenCursorStore(Pools{Write: write, Read: read, Path: state.Path()})
		if err != nil {
			t.Fatal(err)
		}
		r.store = store
		r.sync()
	}
	pass()
	appendLines(t, ref.Path, user("two"))
	restart()
	pass()
	restart()
	pass() // nothing left to send
	if got := contentsOf(t, r.uploader.acked); len(r.uploader.acked) != 2 || strings.Join(got, ",") != "one,two" {
		t.Fatalf("uploads = %d %v", len(r.uploader.acked), got)
	}
	if slug := request(t, r.uploader.acked[1]).Sessions[0].RepositorySlug; slug != "team/repo" {
		t.Fatalf("attribution = %q", slug)
	}
}
