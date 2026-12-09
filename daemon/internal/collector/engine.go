package collector

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sort"
	"sync"
	"time"
)

const (
	DefaultRescanInterval = 30 * time.Second
	maxDrainPasses        = 32
)

// EngineOptions wires discovery, authority, parsing, scrubbing, batching, and
// durable cursor persistence. Providers, authority, scrubber, uploader, and
// cursor store are mandatory. Hints are low-latency fsnotify-style wakeups; the
// periodic rescan remains authoritative.
type EngineOptions struct {
	Providers      []Provider
	Roots          []string
	Authority      SourceAuthority
	Scrubber       Scrubber
	Uploader       Uploader
	Cursors        CursorStore
	RescanInterval time.Duration
	Hints          <-chan struct{}
	OnError        func(error)
}

type Engine struct {
	providers      []Provider
	roots          []string
	authority      SourceAuthority
	scrubber       Scrubber
	uploader       Uploader
	cursors        CursorStore
	rescanInterval time.Duration
	hints          <-chan struct{}
	onError        func(error)
	passMu         sync.Mutex
}

func NewEngine(options EngineOptions) (*Engine, error) {
	if len(options.Providers) == 0 || options.Authority == nil || options.Scrubber == nil ||
		options.Uploader == nil || options.Cursors == nil {
		return nil, ErrEngineConfig
	}
	interval := options.RescanInterval
	if interval <= 0 {
		interval = DefaultRescanInterval
	}
	onError := options.OnError
	if onError == nil {
		onError = func(error) {}
	}
	return &Engine{
		providers:      options.Providers,
		roots:          append([]string(nil), options.Roots...),
		authority:      options.Authority,
		scrubber:       options.Scrubber,
		uploader:       options.Uploader,
		cursors:        options.Cursors,
		rescanInterval: interval,
		hints:          options.Hints,
		onError:        onError,
	}, nil
}

// Sync performs one authoritative discovery and drain pass over every source.
// Passes are serialized: a manual trigger and the rescan loop never interleave
// a read-parse-stage sequence.
func (e *Engine) Sync(ctx context.Context) error {
	e.passMu.Lock()
	defer e.passMu.Unlock()
	var errs []error
	seen := make(map[string]struct{})
	for _, provider := range e.providers {
		if err := ctx.Err(); err != nil {
			return err
		}
		refs, err := provider.Discover(ctx, e.roots)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			errs = append(errs, fmt.Errorf("discover %s: %w", provider.Kind(), err))
		}
		sort.Slice(refs, func(i, j int) bool { return refs[i].SourceID < refs[j].SourceID })
		for _, ref := range refs {
			if err := ctx.Err(); err != nil {
				return err
			}
			if _, ok := seen[ref.SourceID]; ok {
				continue
			}
			seen[ref.SourceID] = struct{}{}
			if err := e.syncSource(ctx, provider, ref); err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return ctxErr
				}
				errs = append(errs, fmt.Errorf("sync %s: %w", ref.SourceID, err))
			}
		}
	}
	return errors.Join(errs...)
}

func (e *Engine) syncSource(ctx context.Context, provider Provider, ref SourceRef) error {
	authorization, ok, err := e.authority.Authorize(ctx, ref)
	if err != nil {
		return fmt.Errorf("authorize: %w", err)
	}
	if !ok {
		return nil
	}
	ref.Binding = authorization.binding()
	ref.WorktreeToplevel = authorization.WorktreeRoot

	if err := e.replayOutbox(ctx, ref.SourceID); err != nil {
		return err
	}
	for pass := 0; pass < maxDrainPasses; pass++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		cursor, ok, err := e.cursors.Load(ctx, ref.SourceID)
		if err != nil {
			return fmt.Errorf("load cursor: %w", err)
		}
		if !ok {
			cursor = SourceCursor{SourceID: ref.SourceID}
		}
		delta, err := provider.ParseIncremental(ctx, ref, cursor)
		if err != nil {
			return fmt.Errorf("parse: %w", err)
		}
		if delta.Malformed != nil {
			e.onError(fmt.Errorf("source %s: %w", ref.SourceID, delta.Malformed))
		}
		if delta.Unsupported > 0 {
			e.onError(fmt.Errorf("source %s: %w: %d records skipped", ref.SourceID, ErrUnsupportedRecord, delta.Unsupported))
		}
		turns, state, err := BuildTurns(ref, cursor, delta, e.scrubber)
		if err != nil {
			return err
		}
		session := mergeSession(cursor.Session, delta.Session, ref)
		next := SourceCursor{
			SourceID:         ref.SourceID,
			IncarnationState: state,
			PageOffset:       delta.PageOffset,
			RowDigests:       delta.RowDigests,
			Session:          session,
		}
		if next.RowDigests == nil {
			next.RowDigests = cursor.RowDigests
		}
		if len(turns) > 0 {
			batches, err := EncodeIngestBatch(batchSourceOf(ref, session), state.IncarnationSeq, turns)
			if err != nil {
				return fmt.Errorf("encode: %w", err)
			}
			if err := e.stageAndUpload(ctx, cursor, next, batches); err != nil {
				return err
			}
			if !delta.More {
				return nil
			}
			continue
		}
		if cursorEquals(next, cursor) {
			return nil
		}
		if err := e.cursors.Save(ctx, next, cursor.Revision); err != nil {
			return fmt.Errorf("save cursor: %w", err)
		}
		if !delta.More {
			return nil
		}
	}
	return nil
}

// stageAndUpload persists the proposed cursor with the exact batch bytes, then
// uploads and settles each batch by its persisted id.
func (e *Engine) stageAndUpload(
	ctx context.Context,
	previous SourceCursor,
	next SourceCursor,
	batches []EncodedBatch,
) error {
	stage := OutboxStage{
		SourceID: next.SourceID,
		Revision: previous.Revision,
		Cursor:   next,
		Batches:  batches,
	}
	if err := e.cursors.SaveOutbox(ctx, stage); err != nil {
		return fmt.Errorf("stage outbox: %w", err)
	}
	return e.drainOutbox(ctx, stage)
}

// replayOutbox resends a previously staged batch set before the source is read
// again, so an ACK loss replays the original bytes under the original ids.
func (e *Engine) replayOutbox(ctx context.Context, sourceID string) error {
	stage, ok, err := e.cursors.LoadOutbox(ctx, sourceID)
	if err != nil {
		return fmt.Errorf("load outbox: %w", err)
	}
	if !ok {
		return nil
	}
	return e.drainOutbox(ctx, stage)
}

func (e *Engine) drainOutbox(ctx context.Context, stage OutboxStage) error {
	for index := stage.Acked; index < len(stage.Batches); index++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := e.uploader.Upload(ctx, stage.Batches[index]); err != nil {
			return fmt.Errorf("upload %s: %w", stage.Batches[index].BatchID, err)
		}
		stage.Acked = index + 1
		if stage.Acked < len(stage.Batches) {
			if err := e.cursors.SaveOutbox(ctx, stage); err != nil {
				return fmt.Errorf("persist outbox progress: %w", err)
			}
		}
	}
	if err := e.cursors.Save(ctx, stage.Cursor, stage.Revision); err != nil {
		return fmt.Errorf("save staged cursor: %w", err)
	}
	if err := e.cursors.ClearOutbox(ctx, stage.SourceID); err != nil {
		return fmt.Errorf("clear outbox: %w", err)
	}
	return nil
}

func batchSourceOf(ref SourceRef, session *CollectedSession) BatchSource {
	source := BatchSource{
		HarnessKind:     ref.Kind,
		NativeSessionID: ref.NativeSessionID,
		Origin:          ref.Binding.Origin,
		RepositorySlug:  ref.Binding.RepositorySlug,
		RunID:           ref.Binding.RunID,
		StartedAt:       ref.ModifiedAt,
	}
	if session != nil {
		source.HarnessVersion = session.HarnessVersion
		source.GitBranch = session.GitBranch
		source.Title = session.Title
		if !session.StartedAt.IsZero() {
			source.StartedAt = session.StartedAt.UTC()
		}
	}
	if ref.Seed != nil {
		source.SeedSourceSessionID = ref.Seed.SourceSessionID
		source.SeedIncarnationSeq = ref.Seed.SourceIncarnationSeq
	}
	return source
}

func cursorEquals(a, b SourceCursor) bool {
	return a.SourceID == b.SourceID &&
		a.FileID == b.FileID &&
		a.IncarnationSeq == b.IncarnationSeq &&
		a.CommittedOffset == b.CommittedOffset &&
		a.PrefixSHA256 == b.PrefixSHA256 &&
		a.TailSHA256 == b.TailSHA256 &&
		a.LastTurnSeq == b.LastTurnSeq &&
		a.PageOffset == b.PageOffset &&
		string(a.Continuation) == string(b.Continuation) &&
		sessionEquals(a.Session, b.Session) &&
		maps.EqualFunc(a.RowDigests, b.RowDigests, func(left, right RowDigest) bool { return left == right })
}

// Run performs an immediate Sync, then rescans on the authoritative interval
// and on every hint. Transient errors are reported and do not stop the loop.
func (e *Engine) Run(ctx context.Context) error {
	if err := e.syncPass(ctx); err != nil {
		return err
	}
	ticker := time.NewTicker(e.rescanInterval)
	defer ticker.Stop()
	hints := e.hints
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if err := e.syncPass(ctx); err != nil {
				return err
			}
		case _, ok := <-hints:
			if !ok {
				hints = nil
				continue
			}
			if err := e.syncPass(ctx); err != nil {
				return err
			}
		}
	}
}

func (e *Engine) syncPass(ctx context.Context) error {
	if err := e.Sync(ctx); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		e.onError(err)
	}
	return nil
}

// mergeSession keeps the settled session metadata replay-stable: a later delta
// that no longer carries the native header still uploads the same source block.
func mergeSession(previous, delta *CollectedSession, ref SourceRef) *CollectedSession {
	merged := CollectedSession{
		HarnessKind:     ref.Kind,
		NativeSessionID: ref.NativeSessionID,
		StartedAt:       ref.ModifiedAt,
	}
	if previous != nil {
		merged = *previous
	}
	if delta != nil {
		if delta.HarnessKind != "" {
			merged.HarnessKind = delta.HarnessKind
		}
		if delta.HarnessVersion != "" {
			merged.HarnessVersion = delta.HarnessVersion
		}
		if delta.NativeSessionID != "" {
			merged.NativeSessionID = delta.NativeSessionID
		}
		if delta.GitBranch != "" {
			merged.GitBranch = delta.GitBranch
		}
		if delta.Title != "" {
			merged.Title = delta.Title
		}
		if !delta.StartedAt.IsZero() {
			merged.StartedAt = delta.StartedAt.UTC()
		}
	}
	if merged.StartedAt.IsZero() {
		merged.StartedAt = ref.ModifiedAt
	}
	return &merged
}

func sessionEquals(a, b *CollectedSession) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
