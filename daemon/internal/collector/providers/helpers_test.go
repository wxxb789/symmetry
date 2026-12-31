package providers_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
	"github.com/wxxb789/symmetry/daemon/internal/collector/providers"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

type obj = map[string]any

func record(t testing.TB, value obj) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw) + "\n"
}

// write appends records to the transcript at root/rel and returns their size.
func write(t testing.TB, root, rel string, records ...obj) int64 {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, r := range records {
		b.WriteString(record(t, r))
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.WriteString(b.String()); err != nil {
		t.Fatal(err)
	}
	return int64(b.Len())
}

// binding admits every source into the checkout at root.
type binding struct {
	mu      sync.Mutex
	origin  collector.Origin
	root    string
	slug    string
	revoked bool
}

func adHoc(root string) *binding {
	return &binding{origin: collector.OriginLocalAdhoc, root: root, slug: "team/repo"}
}

func (b *binding) Authorize(context.Context, collector.SourceRef) (collector.Authorization, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return collector.Authorization{
		Origin: b.origin, RepositorySlug: b.slug, WorktreeRoot: b.root,
		AuthFingerprint: strings.Repeat("a", 64),
	}, true, nil
}

func (b *binding) rebind(slug string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.slug, b.revoked = slug, true
}

func (b *binding) VerifyOutbox(context.Context, collector.OutboxAuthRef) (collector.OutboxAuthVerdict, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.revoked {
		return collector.OutboxAuthRevoked, nil
	}
	return collector.OutboxAuthAllowed, nil
}

func (b *binding) VerifyUnpinnedRediscovery(ctx context.Context, _ collector.SourceRef, ref collector.OutboxAuthRef) (collector.OutboxAuthVerdict, error) {
	return b.VerifyOutbox(ctx, ref)
}

// redactor replaces each secret it knows.
type redactor []string

func (r redactor) ScrubText(text string) (string, error) {
	for _, secret := range r {
		text = strings.ReplaceAll(text, secret, "[REDACTED]")
	}
	return text, nil
}

func (r redactor) ScrubPayload(payload json.RawMessage) (json.RawMessage, error) {
	out, err := r.ScrubText(string(payload))
	return json.RawMessage(out), err
}

type wire struct {
	mu       sync.Mutex
	attempts []string
	turns    []collector.ArchiveIngestTurn
	sessions []collector.ArchiveIngestSession
	fail     func(n int) error
}

func (w *wire) Upload(_ context.Context, batch collector.EncodedBatch) error {
	reader, err := gzip.NewReader(bytes.NewReader(batch.Payload))
	if err != nil {
		return err
	}
	raw, err := io.ReadAll(reader)
	if err != nil {
		return err
	}
	var req collector.ArchiveIngestRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.attempts = append(w.attempts, string(raw))
	if w.fail != nil {
		if err := w.fail(len(w.attempts)); err != nil {
			return err
		}
	}
	for _, session := range req.Sessions {
		w.sessions = append(w.sessions, session)
		w.turns = append(w.turns, session.Turns...)
	}
	return nil
}

func (w *wire) contents() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for _, turn := range w.turns {
		out = append(out, turn.ContentText)
	}
	return strings.Join(out, "|")
}

type env struct {
	t     testing.TB
	root  string
	store *collector.SQLiteCursorStore
	// db dumps every persisted collector row.
	db   func() string
	wire *wire
	auth *binding
	errs []error
}

func newEnv(t testing.TB, root string) *env {
	t.Helper()
	state := statetest.Open(t)
	writeDB, readDB := state.Pools()
	store, err := collector.OpenCursorStore(collector.Pools{Write: writeDB, Read: readDB, Path: state.Path()})
	if err != nil {
		t.Fatal(err)
	}
	dump := func() string {
		var out strings.Builder
		for _, query := range []string{
			"SELECT source_id || cursor_json FROM collector_cursors",
			"SELECT source_id || stage_id || stage_json FROM collector_outbox",
			"SELECT receipt_id || receipt_json FROM collector_quarantine_receipts",
		} {
			rows, err := readDB.Query(query)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var row string
				if err := rows.Scan(&row); err != nil {
					t.Fatal(err)
				}
				out.WriteString(row + "\n")
			}
			if err := rows.Close(); err != nil {
				t.Fatal(err)
			}
		}
		return out.String()
	}
	return &env{t: t, root: root, store: store, db: dump, wire: &wire{}, auth: adHoc(root)}
}

func (e *env) engine(edits ...func(*collector.EngineOptions)) *collector.Engine {
	e.t.Helper()
	options := collector.EngineOptions{
		Providers: providers.All(), Roots: []string{e.root}, Authority: e.auth,
		Scrubber: redactor{}, Uploader: e.wire, Cursors: e.store,
		OnError: func(err error) { e.errs = append(e.errs, err) },
	}
	for _, edit := range edits {
		edit(&options)
	}
	engine, err := collector.NewEngine(options)
	if err != nil {
		e.t.Fatal(err)
	}
	return engine
}

func (e *env) sync(edits ...func(*collector.EngineOptions)) {
	e.t.Helper()
	if err := e.engine(edits...).Sync(context.Background()); err != nil {
		e.t.Fatalf("Sync: %v", err)
	}
}

func only(provider collector.Provider) func(*collector.EngineOptions) {
	return func(o *collector.EngineOptions) { o.Providers = []collector.Provider{provider} }
}

// Transcript records.

func claude(session, cwd, role string, content any) obj {
	return obj{"type": role, "sessionId": session, "cwd": cwd, "uuid": "u", "timestamp": "2026-01-01T00:00:00Z",
		"message": obj{"role": role, "content": content}}
}

func toolUse(id, name string, input obj) obj {
	return obj{"type": "tool_use", "id": id, "name": name, "input": input}
}

func toolResult(id, content string) obj {
	return obj{"type": "tool_result", "tool_use_id": id, "content": content}
}

func codex(kind string, payload obj) obj {
	return obj{"type": kind, "timestamp": "2026-01-01T00:00:00Z", "payload": payload}
}

func codexMeta(id, cwd string) obj { return codex("session_meta", obj{"id": id, "cwd": cwd}) }

func codexTurn(id string) obj { return codex("turn_context", obj{"turn_id": id, "model": "gpt-x"}) }

func codexSaid(text string) obj {
	return codex("response_item", obj{"type": "message", "role": "assistant", "content": []obj{{"type": "output_text", "text": text}}})
}

// codexEvent is a fallback the engine defers until no canonical message pairs it.
func codexEvent(text, pad string) obj {
	return codex("event_msg", obj{"type": "agent_message", "message": text, "pad": pad})
}

func codexCall(id, name string, args obj) obj {
	raw, _ := json.Marshal(args)
	return codex("response_item", obj{"type": "function_call", "name": name, "call_id": id, "arguments": string(raw)})
}

func codexOutput(id string, output any) obj {
	return codex("response_item", obj{"type": "function_call_output", "call_id": id, "output": output})
}

func piSession(id, cwd string) obj {
	return obj{"type": "session", "id": id, "cwd": cwd, "timestamp": "2026-01-01T00:00:00Z"}
}

func piMessage(message obj) obj {
	return obj{"type": "message", "id": "m", "timestamp": "2026-01-01T00:00:01Z", "message": message}
}

func openCodeRow(id, kind string, data obj) obj {
	return obj{"id": id, "type": kind, "time_created": 1760000000000, "data": data}
}
