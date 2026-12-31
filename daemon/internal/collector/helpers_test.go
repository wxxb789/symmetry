package collector

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

const testRunID = "0193ad10-0000-7000-8000-00000000000a"

var testTime = time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)

// line is one record of the in-package JSONL dialect. A JSONL line holds one
// object, or an array when a single native record fans out into many turns.
type line struct {
	Role    Role            `json:"role,omitempty"`
	ID      string          `json:"id,omitempty"`
	Content string          `json:"content,omitempty"`
	Tool    string          `json:"tool,omitempty"`
	Payload json.RawMessage `json:"payload,omitempty"`
	Branch  string          `json:"branch,omitempty"`
	Title   string          `json:"title,omitempty"`
	At      time.Time       `json:"at,omitzero"`
}

func user(content string) line { return line{Role: RoleUser, Content: content} }

func jsonLine(t testing.TB, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw) + "\n"
}

type lineDecoder struct{}

func (lineDecoder) Kind() string { return "claude_code" }

func (lineDecoder) Open(_ SourceRef, _ SourceCursor, _ bool) (DecoderSession, error) {
	return &lineSession{}, nil
}

type lineSession struct{ session CollectedSession }

func (s *lineSession) Decode(record Record, _ DecodeRecordContext) (DecodeStep, error) {
	var many []line
	if bytes.HasPrefix(record.Line, []byte("[")) {
		if err := json.Unmarshal(record.Line, &many); err != nil {
			return DecodeStep{}, err
		}
	} else {
		var one line
		if err := json.Unmarshal(record.Line, &one); err != nil {
			return DecodeStep{}, err
		}
		many = []line{one}
	}
	var step DecodeStep
	for _, l := range many {
		if l.Branch != "" {
			s.session.GitBranch = l.Branch
		}
		if l.Title != "" {
			s.session.Title = l.Title
		}
		if s.session.StartedAt.IsZero() {
			s.session.StartedAt = l.At
		}
		if l.Role == "" {
			continue
		}
		step.Drafts = append(step.Drafts, TurnDraft{
			Role: l.Role, NativeEntryID: l.ID, Content: l.Content, ToolName: l.Tool,
			StructuredPayload: l.Payload, OccurredAt: l.At,
		})
	}
	session := s.session
	step.Session = &session
	return step, nil
}

func (s *lineSession) Continuation() DecoderState { return nil }
func (s *lineSession) Session() *CollectedSession { session := s.session; return &session }
func (s *lineSession) Unsupported() int           { return 0 }

// lineProvider serves a mutable set of refs and parses them with lineDecoder.
type lineProvider struct {
	mu     sync.Mutex
	refs   []SourceRef
	parsed []string
	// parse, when set, replaces the JSONL scan.
	parse func(SourceRef, SourceCursor) (ParseDelta, error)
}

func (p *lineProvider) Kind() string { return "claude_code" }

func (p *lineProvider) Discover(context.Context, []string) ([]SourceRef, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]SourceRef(nil), p.refs...), nil
}

func (p *lineProvider) ParseIncremental(ctx context.Context, ref SourceRef, cursor SourceCursor, budget *PollBudget) (ParseDelta, error) {
	p.mu.Lock()
	p.parsed = append(p.parsed, ref.SourceID)
	parse := p.parse
	p.mu.Unlock()
	if parse != nil {
		return parse(ref, cursor)
	}
	return DecodeLines(ctx, ref, cursor, lineDecoder{}, budget)
}

func (p *lineProvider) add(refs ...SourceRef) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refs = append(p.refs, refs...)
}

func (p *lineProvider) set(refs ...SourceRef) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refs = refs
}

func (p *lineProvider) parsedSources() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.parsed...)
}

// newSource writes a JSONL transcript and returns its ref.
func newSource(t testing.TB, name string, lines ...any) SourceRef {
	t.Helper()
	dir := t.TempDir()
	ref := SourceRef{
		Kind: "claude_code", SourceID: "claude_code:" + name, Path: filepath.Join(dir, name+".jsonl"),
		NativeSessionID: name, CWD: dir, ModifiedAt: testTime,
	}
	appendLines(t, ref.Path, lines...)
	return ref
}

func appendLines(t testing.TB, path string, lines ...any) {
	t.Helper()
	var buf strings.Builder
	for _, l := range lines {
		if raw, ok := l.(string); ok {
			buf.WriteString(raw)
			continue
		}
		buf.WriteString(jsonLine(t, l))
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.WriteString(buf.String()); err != nil {
		t.Fatal(err)
	}
}

func userLines(n int) []any {
	lines := make([]any, n)
	for i := range lines {
		lines[i] = user("m" + itoa(i+1))
	}
	return lines
}

func itoa(i int) string { raw, _ := json.Marshal(i); return string(raw) }

type identityScrubber struct{}

func (identityScrubber) ScrubText(s string) (string, error)                      { return s, nil }
func (identityScrubber) ScrubPayload(p json.RawMessage) (json.RawMessage, error) { return p, nil }

// secretScrubber redacts a mutable set of secrets and can fail on a marker.
type secretScrubber struct {
	mu      sync.Mutex
	secrets []string
	// poison fails deterministically and flaky fails transiently.
	poison, flaky string
}

func (s *secretScrubber) add(secret string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.secrets = append(s.secrets, secret)
}

func (s *secretScrubber) ScrubText(text string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.flaky != "" && strings.Contains(text, s.flaky) {
		return "", ErrScrubTransient
	}
	if s.poison != "" && strings.Contains(text, s.poison) {
		return "", errors.New("unscrubbable")
	}
	for _, secret := range s.secrets {
		text = strings.ReplaceAll(text, secret, "[REDACTED]")
	}
	return text, nil
}

func (s *secretScrubber) ScrubPayload(payload json.RawMessage) (json.RawMessage, error) {
	out, err := s.ScrubText(string(payload))
	return json.RawMessage(out), err
}

// recorder is an Uploader that keeps every attempt and every acknowledged batch.
type recorder struct {
	mu       sync.Mutex
	attempts []EncodedBatch
	acked    []EncodedBatch
	// fail decides the outcome of the n-th attempt, counted from 1.
	fail func(n int, batch EncodedBatch) error
}

func (r *recorder) Upload(_ context.Context, batch EncodedBatch) error {
	r.mu.Lock()
	r.attempts = append(r.attempts, batch)
	n, fail := len(r.attempts), r.fail
	r.mu.Unlock()
	if fail != nil {
		if err := fail(n, batch); err != nil {
			return err
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.acked = append(r.acked, batch)
	return nil
}

func (r *recorder) attemptCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.attempts)
}

func failWith(err error) func(int, EncodedBatch) error {
	return func(int, EncodedBatch) error { return err }
}

func inflate(t testing.TB, batch EncodedBatch) []byte {
	t.Helper()
	reader, err := gzip.NewReader(bytes.NewReader(batch.Payload))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func request(t testing.TB, batch EncodedBatch) ArchiveIngestRequest {
	t.Helper()
	var req ArchiveIngestRequest
	if err := json.Unmarshal(inflate(t, batch), &req); err != nil {
		t.Fatal(err)
	}
	return req
}

func turnsOf(t testing.TB, batches []EncodedBatch) []ArchiveIngestTurn {
	t.Helper()
	var turns []ArchiveIngestTurn
	for _, batch := range batches {
		for _, session := range request(t, batch).Sessions {
			turns = append(turns, session.Turns...)
		}
	}
	return turns
}

func contentsOf(t testing.TB, batches []EncodedBatch) []string {
	t.Helper()
	var out []string
	for _, turn := range turnsOf(t, batches) {
		out = append(out, turn.ContentText)
	}
	return out
}

// switchableAuthority admits every source with a mutable verdict and binding.
type switchableAuthority struct {
	mu      sync.Mutex
	auth    Authorization
	deny    bool
	verdict OutboxAuthVerdict
}

func allowAll() *switchableAuthority {
	return &switchableAuthority{
		verdict: OutboxAuthAllowed,
		auth: Authorization{
			Origin: OriginSymmetryRun, RepositorySlug: "team/repo", RunID: testRunID,
			AuthFingerprint: strings.Repeat("a", 64),
		},
	}
}

func (a *switchableAuthority) revoke() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.verdict = OutboxAuthRevoked
}

// rebind revokes every staged binding and admits sources under slug.
func (a *switchableAuthority) rebind(slug string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.verdict = OutboxAuthRevoked
	a.auth.RepositorySlug = slug
}

func (a *switchableAuthority) Authorize(context.Context, SourceRef) (Authorization, bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.auth, !a.deny, nil
}

func (a *switchableAuthority) VerifyOutbox(context.Context, OutboxAuthRef) (OutboxAuthVerdict, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.verdict, nil
}

func (a *switchableAuthority) VerifyUnpinnedRediscovery(ctx context.Context, _ SourceRef, ref OutboxAuthRef) (OutboxAuthVerdict, error) {
	return a.VerifyOutbox(ctx, ref)
}

type errorLog struct {
	mu   sync.Mutex
	errs []error
}

func (l *errorLog) add(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.errs = append(l.errs, err)
}

func (l *errorLog) all() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return errors.Join(l.errs...)
}

func newCursorStore(t testing.TB) *SQLiteCursorStore {
	t.Helper()
	state := statetest.Open(t)
	write, read := state.Pools()
	store, err := OpenCursorStore(Pools{Write: write, Read: read, Path: state.Path()})
	if err != nil {
		t.Fatal(err)
	}
	return store
}

// rig wires one engine's collaborators over a fresh cursor store.
type rig struct {
	t        testing.TB
	store    *SQLiteCursorStore
	provider *lineProvider
	uploader *recorder
	auth     *switchableAuthority
	errs     *errorLog
}

func newRig(t testing.TB, refs ...SourceRef) *rig {
	t.Helper()
	return &rig{
		t: t, store: newCursorStore(t), provider: &lineProvider{refs: refs},
		uploader: &recorder{}, auth: allowAll(), errs: &errorLog{},
	}
}

// engine builds a new engine over the rig, as a restarted process would.
func (r *rig) engine(edits ...func(*EngineOptions)) *Engine {
	r.t.Helper()
	options := EngineOptions{
		Providers: []Provider{r.provider}, Authority: r.auth, Scrubber: identityScrubber{},
		Uploader: r.uploader, Cursors: r.store, OnError: r.errs.add,
	}
	for _, edit := range edits {
		edit(&options)
	}
	engine, err := NewEngine(options)
	if err != nil {
		r.t.Fatal(err)
	}
	return engine
}

func (r *rig) sync(edits ...func(*EngineOptions)) {
	r.t.Helper()
	if err := r.engine(edits...).Sync(context.Background()); err != nil {
		r.t.Fatalf("Sync: %v", err)
	}
}

func (r *rig) cursor(sourceID string) (SourceCursor, bool) {
	r.t.Helper()
	cursor, ok, err := r.store.Load(context.Background(), sourceID)
	if err != nil {
		r.t.Fatal(err)
	}
	return cursor, ok
}

func (r *rig) stage(sourceID string) (OutboxStage, bool) {
	r.t.Helper()
	stage, ok, err := r.store.LoadOutbox(context.Background(), sourceID)
	if err != nil {
		r.t.Fatal(err)
	}
	return stage, ok
}
