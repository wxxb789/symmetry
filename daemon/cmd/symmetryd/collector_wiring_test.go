package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
	"github.com/wxxb789/symmetry/daemon/internal/contractfake"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/controltest"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/gitrepo"
)

const originURL = "https://example.com/org/e2e.git"

// collectorFixture is one enrolled checkout with a Claude transcript root and a
// Control that acknowledges archive ingests.
type collectorFixture struct {
	*plane
	rt       *daemonRuntime
	repo     gitrepo.Repo
	root     string
	uploads  chan collector.ArchiveIngestRequest
	received []string
}

func newCollectorFixture(t *testing.T) *collectorFixture {
	t.Helper()
	p := newPlane(t)
	f := &collectorFixture{plane: p, rt: p.newRuntime("member"), repo: gitrepo.New(t), root: t.TempDir(),
		uploads: make(chan collector.ArchiveIngestRequest, 16)}
	f.repo.Git(t, "remote", "add", "origin", originURL)
	f.onIngest(f.accept)
	return f
}

func (f *collectorFixture) onIngest(reply func(collector.ArchiveIngestRequest) (int, []byte)) {
	f.Handle("POST", "/api/v2/archive/ingest", "", func(observed contractfake.Request) (int, []byte) {
		var batch collector.ArchiveIngestRequest
		reader, err := gzip.NewReader(bytes.NewReader(observed.Body))
		if err == nil {
			err = json.NewDecoder(reader).Decode(&batch)
		}
		if err != nil {
			f.t.Errorf("ingest body: %v", err)
			return 500, nil
		}
		status, body := reply(batch)
		f.uploads <- batch
		return status, body
	})
}

func (f *collectorFixture) accept(batch collector.ArchiveIngestRequest) (int, []byte) {
	sessions := []any{}
	for _, session := range batch.Sessions {
		turns := []any{}
		for _, turn := range session.Turns {
			turns = append(turns, map[string]any{"turn_id": newUUID(), "source_incarnation_seq": turn.IncarnationSeq,
				"incarnation_seq": turn.IncarnationSeq, "turn_seq": turn.TurnSeq, "replayed": false})
		}
		sessions = append(sessions, map[string]any{"session_id": newUUID(), "harness_kind": session.HarnessKind,
			"native_session_id": session.NativeSessionID, "incarnation_seq": 1, "turns": turns})
	}
	reply := controltest.JSON(200, map[string]any{"schema_version": "symmetry.v2.archive_ingest_response",
		"batch_id": batch.BatchID, "replayed": false, "sessions": sessions})
	return reply.Status, reply.Body
}

// transcript appends user messages to one session file under root.
func (f *collectorFixture) transcript(t *testing.T, root, session string, texts ...string) {
	t.Helper()
	var lines []byte
	for _, text := range texts {
		line, err := json.Marshal(map[string]any{"type": "user", "uuid": newUUID(), "sessionId": session, "cwd": f.repo.Dir,
			"gitBranch": "main", "timestamp": "2026-12-01T10:00:00Z", "message": map[string]any{"role": "user", "content": text}})
		if err != nil {
			t.Fatal(err)
		}
		lines = append(append(lines, line...), '\n')
	}
	path := filepath.Join(root, "projects", session+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.Write(lines); err != nil {
		t.Fatal(err)
	}
}

func (f *collectorFixture) options() collectorOptions {
	return collectorOptions{Roots: []string{f.root}, Repositories: []collector.Repository{{Slug: "org/e2e", OriginURL: originURL}}}
}

func (f *collectorFixture) engine(t *testing.T) *collector.Engine {
	t.Helper()
	engine, _, hints, err := buildCollector(testContext(t), f.rt, f.options())
	if err != nil {
		t.Fatal(err)
	}
	if hints != nil {
		t.Cleanup(func() { _ = hints.Close() })
	}
	return engine
}

func (f *collectorFixture) uploaded(t *testing.T) collector.ArchiveIngestRequest {
	t.Helper()
	select {
	case batch := <-f.uploads:
		return batch
	case <-time.After(time.Minute):
		t.Fatal("no ingest batch uploaded")
		return collector.ArchiveIngestRequest{}
	}
}

func TestCollectorBindsManagedLaunchesAndSwitchReceiptsRecordedInStateDB(t *testing.T) {
	t.Parallel()
	f := newCollectorFixture(t)
	f.transcript(t, f.root, "native-1", "the imported seed", "a new request")
	engine := f.engine(t)

	// Both facts are recorded after the collector was built.
	identity, err := collector.CaptureWorktreeIdentity(testContext(t), f.repo.Dir)
	if err != nil {
		t.Fatal(err)
	}
	runID := newUUID()
	if err := f.rt.store.RecordManagedLaunch(testContext(t), state.ManagedLaunch{
		RunID: runID, HarnessKind: "claude_code", NativeSessionID: "native-1", RepositorySlug: "org/e2e", WorktreePath: f.repo.Dir,
		ToplevelFSID: identity.ToplevelID, GitDirFSID: identity.GitDirID, CommonDirFSID: identity.CommonDirID,
	}); err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte("marker"))
	marker, _ := json.Marshal(map[string]string{"switch_id": "sw-1", "seeded_target_session_id": "native-1", "sha256": hex.EncodeToString(digest[:])})
	if err := os.WriteFile(filepath.Join(f.root, "projects", ".symmetry-switch-marker.json"), marker, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.rt.store.RecordSwitchReceipt(testContext(t), state.SwitchReceiptRecord{
		SwitchID: "sw-1", SeededTargetSessionID: "native-1", MarkerSHA256: hex.EncodeToString(digest[:]),
		SourceSessionID: "source-session", SourceHarnessKind: "codex", SourceIncarnationSeq: 1, TargetUpToTurnSeq: 1,
	}); err != nil {
		t.Fatal(err)
	}

	if err := engine.Sync(testContext(t)); err != nil {
		t.Fatal(err)
	}
	session := f.uploaded(t).Sessions[0]
	if session.RunID != runID || session.Origin != collector.OriginSymmetryRun || session.RepositorySlug != "org/e2e" {
		t.Fatalf("managed launch not bound: %+v", session)
	}
	if session.SeededFromSessionID != "source-session" || session.SeededFromHarnessKind != "codex" ||
		len(session.Turns) != 2 || !session.Turns[0].IsImportedSeed || session.Turns[1].IsImportedSeed {
		t.Fatalf("seed lineage = %+v", session)
	}
}

func TestSecretsRegisteredInTheRuntimeNeverLeaveThroughTheCollector(t *testing.T) {
	t.Parallel()
	f := newCollectorFixture(t)
	const secret = "plain-team-value-with-no-known-shape"
	engine := f.engine(t)
	if err := f.rt.registerTeamSecret(secret); err != nil {
		t.Fatal(err)
	}
	f.transcript(t, f.root, "native-2", "please use "+secret+" to log in")

	if err := engine.Sync(testContext(t)); err != nil {
		t.Fatal(err)
	}
	if text := f.uploaded(t).Sessions[0].Turns[0].ContentText; strings.Contains(text, secret) || !strings.Contains(text, "[REDACTED") {
		t.Fatalf("uploaded text = %q", text)
	}
	for _, path := range []string{f.rt.store.Path(), f.rt.store.Path() + "-wal"} {
		if raw, err := os.ReadFile(path); err == nil && bytes.Contains(raw, []byte(secret)) {
			t.Fatalf("%s holds the secret", filepath.Base(path))
		}
	}
}

func TestEnginesOfOneDaemonNeverUploadOneSourceTwice(t *testing.T) {
	t.Parallel()
	f := newCollectorFixture(t)
	f.transcript(t, f.root, "native-3", "only once")
	background, once := f.engine(t), f.engine(t)
	entered, release := make(chan struct{}, 4), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)
	f.onIngest(func(batch collector.ArchiveIngestRequest) (int, []byte) {
		entered <- struct{}{}
		<-release
		return f.accept(batch)
	})

	first, second := make(chan error, 1), make(chan error, 1)
	go func() { first <- background.Sync(testContext(t)) }()
	<-entered
	ctx := testContext(t)
	go func() { second <- once.Sync(ctx) }()
	select {
	case <-entered:
		t.Error("a second engine uploaded the source that is in flight")
	case err := <-second:
		t.Errorf("second pass finished while the source was in flight: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	unblock()
	for _, done := range []chan error{first, second} {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if got := len(f.Calls("/archive/ingest")); got != 1 {
		t.Fatalf("uploads = %d", got)
	}
}

func TestRecoverReportsStagesThatRemain(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		rejects, unpinned bool
		want              string
	}{
		"delivered":           {want: "flushed (0 remaining)"},
		"rejected by Control": {rejects: true, want: "1 pending outbox stage(s) remain (1 blocked)"},
		// A fresh process has no live proof of an unpinned ad-hoc checkout.
		"live checkout proof missing": {unpinned: true, want: "retained/unresolved"},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newCollectorFixture(t)
			if test.rejects {
				f.onIngest(func(collector.ArchiveIngestRequest) (int, []byte) {
					reply := controltest.Error(422, "invalid_request")
					return reply.Status, reply.Body
				})
			}
			f.transcript(t, f.root, "native-4", "staged before recovery")
			options, spec := f.options(), "org/e2e="+originURL
			if !test.unpinned {
				options.Repositories[0].WorktreeRoot = f.repo.Dir
				spec += "|" + f.repo.Dir
			}
			engine, _, hints, err := buildCollector(testContext(t), f.rt, options)
			if err != nil {
				t.Fatal(err)
			}
			if hints != nil {
				_ = hints.Close()
			}
			if err := engine.DiscoverAndStage(testContext(t)); err != nil {
				t.Fatal(err)
			}
			var out strings.Builder

			err = recoverCollectorOutbox(withRuntime(testContext(t), f.rt), f.rt.store.Path(),
				collectorRecoverFlags{Roots: f.root, Repos: []string{spec}}, &out)

			if !strings.Contains(out.String(), test.want) || (name != "delivered" && strings.Contains(out.String(), "flushed")) {
				t.Fatalf("report = %q err=%v", out.String(), err)
			}
		})
	}
}

func TestCollectLoopRescansOnHintsAndTicksUntilCancelled(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		interval    time.Duration
		rootMissing bool
	}{
		"watcher hint": {interval: time.Hour},
		// A root that appears after start is not watched, so only a tick finds it.
		"ticker": {interval: 20 * time.Millisecond, rootMissing: true},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newCollectorFixture(t)
			if test.rootMissing {
				f.root = filepath.Join(f.root, "later")
			} else {
				f.transcript(t, f.root, "native-5", "first")
			}
			opts := f.options()
			opts.RescanInterval = test.interval
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- runCollectLoop(ctx, f.rt, opts, io.Discard) }()
			if !test.rootMissing {
				f.uploaded(t)
			}

			f.transcript(t, f.root, "native-6", "appeared while running")
			if got := f.uploaded(t).Sessions[0].NativeSessionID; got != "native-6" {
				t.Fatalf("uploaded session %q", got)
			}
			cancel()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCollectLoopKeepsStagingWhileAnUploadIsStalled(t *testing.T) {
	t.Parallel()
	f := newCollectorFixture(t)
	f.transcript(t, f.root, "native-9", "stalls in flight")
	entered, release := make(chan struct{}, 4), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	f.onIngest(func(batch collector.ArchiveIngestRequest) (int, []byte) {
		entered <- struct{}{}
		<-release
		return f.accept(batch)
	})
	store, err := openCollectorStore(f.rt)
	if err != nil {
		t.Fatal(err)
	}
	opts := f.options()
	opts.RescanInterval = 20 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runCollectLoop(ctx, f.rt, opts, io.Discard) }()
	t.Cleanup(func() {
		cancel()
		unblock()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	<-entered

	f.transcript(t, f.root, "native-10", "appeared during the stall")

	// The Control client abandons a request after 30 s, which would end the
	// stall and let an inline upload pass, so the wait must be shorter.
	eventuallyWithin(t, 15*time.Second, "the second transcript to be staged", func() bool {
		stages, err := store.ListOutbox(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return len(stages) == 2
	})
}

func TestServeRuntimeReturnsOnlyAfterTheCollectorExits(t *testing.T) {
	t.Parallel()
	f := newCollectorFixture(t)
	f.serveHeartbeat()
	f.HandleJSON("GET", "/api/v2/gdd/stage-requests/pending", "", 200, map[string]any{"requests": []any{}})
	f.HandleJSON("GET", "/api/v2/gdd/intents/pending", "", 200, map[string]any{"intents": []any{}})
	f.transcript(t, f.root, "native-7", "first")
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unblock)
	var armed, blocked atomic.Bool
	f.rt.custody.bindActiveRunIDs(func() (map[string]struct{}, error) {
		if armed.Load() && blocked.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
		return nil, nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- runServeRuntime(ctx, f.rt, time.Hour,
			collectorRecoverFlags{Roots: f.root, Repos: []string{"org/e2e=" + originURL}}, io.Discard)
	}()
	f.uploaded(t)

	armed.Store(true)
	f.transcript(t, f.root, "native-8", "wakes the collector")
	<-entered // the collector is busy and cannot observe cancellation
	cancel()
	select {
	case err := <-done:
		t.Fatalf("serve returned with the collector still running: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	unblock()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Minute):
		t.Fatal("serve did not return")
	}
}
