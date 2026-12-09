package collector

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sort"
	"time"
)

const (
	DefaultRescanInterval = 30 * time.Second
	maxDrainPasses        = 32
)

// EngineOptions wires discovery, parsing, scrubbing, batching, and durable
// cursor persistence. Hints are low-latency fsnotify-style wakeups; the
// periodic rescan remains authoritative.
type EngineOptions struct {
	Providers      []Provider
	Roots          []string
	Scrubber       Scrubber
	Uploader       Uploader
	Cursors        CursorStore
	RescanInterval time.Duration
	Hints          <-chan struct{}
	Now            func() time.Time
	OnError        func(error)
}

type Engine struct {
	providers      []Provider
	roots          []string
	scrubber       Scrubber
	uploader       Uploader
	cursors        CursorStore
	rescanInterval time.Duration
	hints          <-chan struct{}
	now            func() time.Time
	onError        func(error)
}

func NewEngine(options EngineOptions) (*Engine, error) {
	if len(options.Providers) == 0 || options.Uploader == nil || options.Cursors == nil {
		return nil, ErrEngineConfig
	}
	scrubber := options.Scrubber
	if scrubber == nil {
		scrubber = PassThroughScrubber()
	}
	interval := options.RescanInterval
	if interval <= 0 {
		interval = DefaultRescanInterval
	}
	now := options.Now
	if now == nil {
		now = time.Now
	}
	onError := options.OnError
	if onError == nil {
		onError = func(error) {}
	}
	return &Engine{
		providers:      options.Providers,
		roots:          append([]string(nil), options.Roots...),
		scrubber:       scrubber,
		uploader:       options.Uploader,
		cursors:        options.Cursors,
		rescanInterval: interval,
		hints:          options.Hints,
		now:            now,
		onError:        onError,
	}, nil
}

// Sync performs one authoritative discovery and drain pass over every source.
func (e *Engine) Sync(ctx context.Context) error {
	var errs []error
	seen := make(map[string]struct{})
	for _, provider := range e.providers {
		refs, err := provider.Discover(ctx, e.roots)
		if err != nil {
			errs = append(errs, fmt.Errorf("discover %s: %w", provider.Kind(), err))
		}
		sort.Slice(refs, func(i, j int) bool { return refs[i].SourceID < refs[j].SourceID })
		for _, ref := range refs {
			if _, ok := seen[ref.SourceID]; ok {
				continue
			}
			seen[ref.SourceID] = struct{}{}
			if err := e.syncSource(ctx, provider, ref); err != nil {
				errs = append(errs, fmt.Errorf("sync %s: %w", ref.SourceID, err))
			}
		}
	}
	return errors.Join(errs...)
}

func (e *Engine) syncSource(ctx context.Context, provider Provider, ref SourceRef) error {
	for pass := 0; pass < maxDrainPasses; pass++ {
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
		turns, state := BuildTurns(ref, cursor, delta, e.scrubber, e.now)
		digests := delta.RowDigests
		if digests == nil {
			digests = cursor.RowDigests
		}
		next := SourceCursor{
			SourceID:         ref.SourceID,
			IncarnationState: state,
			RowDigests:       digests,
		}
		if len(turns) > 0 {
			batches, err := EncodeIngestBatch(ref.NativeSessionID, state.IncarnationSeq, turns)
			if err != nil {
				return fmt.Errorf("encode: %w", err)
			}
			for _, batch := range batches {
				if err := e.uploader.Upload(ctx, batch); err != nil {
					return fmt.Errorf("upload %s: %w", batch.BatchID, err)
				}
			}
		}
		changed := !cursorEquals(next, cursor)
		if changed {
			if err := e.cursors.Save(ctx, next); err != nil {
				return fmt.Errorf("save cursor: %w", err)
			}
		}
		if !changed || !delta.More {
			return nil
		}
	}
	return nil
}

func cursorEquals(a, b SourceCursor) bool {
	return a.SourceID == b.SourceID &&
		a.FileID == b.FileID &&
		a.IncarnationSeq == b.IncarnationSeq &&
		a.CommittedOffset == b.CommittedOffset &&
		a.PrefixSHA256 == b.PrefixSHA256 &&
		a.LastTurnSeq == b.LastTurnSeq &&
		maps.Equal(a.RowDigests, b.RowDigests)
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
