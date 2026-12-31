package adaptertest

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/statetest"
)

// ErrUpload is the transient failure FailUpload injects.
var ErrUpload = errors.New("adaptertest: transient upload failure")

// Engine is a collector engine over one provider, a real cursor store and a
// recording uploader. Its authority admits every source as a Symmetry run unless
// AdHoc is set.
type Engine struct {
	t      testing.TB
	engine *collector.Engine
	root   string

	// AdHoc admits sources as local ad-hoc sessions bound to the root.
	AdHoc bool
	// FailUpload fails the n-th upload attempt, counting from one.
	FailUpload int

	// Turns are the acknowledged turns in upload order.
	Turns []collector.ArchiveIngestTurn
	// Batches holds the turn count of each acknowledged batch.
	Batches []int
	// Errors are the errors the engine reported and carried on from.
	Errors []error

	attempts int
	binding  int
}

// NewEngine collects provider's sources under root. Each option adjusts the
// engine before it is built.
func NewEngine(t testing.TB, provider collector.Provider, root string, options ...func(*collector.EngineOptions)) *Engine {
	t.Helper()
	store := statetest.Open(t)
	write, read := store.Pools()
	cursors, err := collector.OpenCursorStore(collector.Pools{Write: write, Read: read, Path: store.Path()})
	if err != nil {
		t.Fatal(err)
	}
	harness := &Engine{t: t, root: root}
	config := collector.EngineOptions{
		Providers: []collector.Provider{provider},
		Roots:     []string{root},
		Authority: harness,
		Scrubber:  identityScrubber{},
		Uploader:  harness,
		Cursors:   cursors,
		OnError:   func(err error) { harness.Errors = append(harness.Errors, err) },
	}
	for _, option := range options {
		option(&config)
	}
	harness.engine, err = collector.NewEngine(config)
	if err != nil {
		t.Fatal(err)
	}
	return harness
}

// Sync runs one collection pass.
func (e *Engine) Sync() error { return e.engine.Sync(context.Background()) }

// MustSync runs one collection pass that has to succeed.
func (e *Engine) MustSync() {
	e.t.Helper()
	if err := e.Sync(); err != nil {
		e.t.Fatal(err)
	}
}

// Rebind revokes every staged binding and admits sources under a new one.
func (e *Engine) Rebind() { e.binding++ }

// Contents lists the text of each acknowledged turn.
func (e *Engine) Contents() []string {
	out := make([]string, len(e.Turns))
	for i, turn := range e.Turns {
		out[i] = turn.ContentText
	}
	return out
}

func (e *Engine) fingerprint() string {
	return strings.Repeat(string(rune('a'+e.binding)), 64)
}

// Authorize implements collector.SourceAuthority.
func (e *Engine) Authorize(context.Context, collector.SourceRef) (collector.Authorization, bool, error) {
	origin := collector.OriginSymmetryRun
	if e.AdHoc {
		origin = collector.OriginLocalAdhoc
	}
	return collector.Authorization{
		Origin:          origin,
		RepositorySlug:  "team/repo",
		WorktreeRoot:    e.root,
		AuthFingerprint: e.fingerprint(),
	}, true, nil
}

// VerifyOutbox implements collector.SourceAuthority.
func (e *Engine) VerifyOutbox(_ context.Context, ref collector.OutboxAuthRef) (collector.OutboxAuthVerdict, error) {
	if ref.AuthFingerprint != e.fingerprint() {
		return collector.OutboxAuthRevoked, nil
	}
	return collector.OutboxAuthAllowed, nil
}

// VerifyUnpinnedRediscovery implements collector.SourceAuthority.
func (e *Engine) VerifyUnpinnedRediscovery(ctx context.Context, _ collector.SourceRef, ref collector.OutboxAuthRef) (collector.OutboxAuthVerdict, error) {
	return e.VerifyOutbox(ctx, ref)
}

// Upload implements collector.Uploader.
func (e *Engine) Upload(_ context.Context, batch collector.EncodedBatch) error {
	e.attempts++
	if e.attempts == e.FailUpload {
		return ErrUpload
	}
	reader, err := gzip.NewReader(bytes.NewReader(batch.Payload))
	if err != nil {
		return err
	}
	var request collector.ArchiveIngestRequest
	if err := json.NewDecoder(reader).Decode(&request); err != nil {
		return err
	}
	count := 0
	for _, session := range request.Sessions {
		e.Turns = append(e.Turns, session.Turns...)
		count += len(session.Turns)
	}
	e.Batches = append(e.Batches, count)
	return nil
}

type identityScrubber struct{}

func (identityScrubber) ScrubText(text string) (string, error) { return text, nil }

func (identityScrubber) ScrubPayload(payload json.RawMessage) (json.RawMessage, error) {
	return payload, nil
}
