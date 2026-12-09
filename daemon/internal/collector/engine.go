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

// EngineOptions wires discovery, authority, parsing, scrubbing, batching, and
// durable cursor persistence. Providers, authority, scrubber, uploader, and
// cursor store are mandatory. Hints are low-latency fsnotify-style wakeups; the
// periodic rescan remains authoritative.
type EngineOptions struct {
	Providers      []Provider
	Roots          []string
	Authority      SourceAuthority
	SwitchReceipts SwitchReceiptStore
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
	switchReceipts SwitchReceiptStore
	scrubber       Scrubber
	uploader       Uploader
	cursors        CursorStore
	rescanInterval time.Duration
	hints          <-chan struct{}
	onError        func(error)
	passGate       chan struct{}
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
	gate := make(chan struct{}, 1)
	gate <- struct{}{}
	return &Engine{
		providers:      options.Providers,
		roots:          append([]string(nil), options.Roots...),
		authority:      options.Authority,
		switchReceipts: options.SwitchReceipts,
		scrubber:       options.Scrubber,
		uploader:       options.Uploader,
		cursors:        options.Cursors,
		rescanInterval: interval,
		hints:          options.Hints,
		onError:        onError,
		passGate:       gate,
	}, nil
}

func (e *Engine) acquirePass(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-e.passGate:
		return nil
	}
}

func (e *Engine) releasePass() {
	e.passGate <- struct{}{}
}

// Sync performs one authoritative pass: first draining persisted pending outbox
// stages independently of transcript discovery, then discovering and draining
// every authorized source. Passes are serialized with a context-selectable gate.
func (e *Engine) Sync(ctx context.Context) error {
	if err := e.acquirePass(ctx); err != nil {
		return err
	}
	defer e.releasePass()

	var errs []error
	if err := e.drainPendingOutbox(ctx); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		errs = append(errs, err)
	}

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

// drainPendingOutbox replays persisted stages independently of transcript
// discovery so a deleted or renamed source never strands staged batches.
// Before replaying any stage, it checks durable authority authorization:
//   - When the staged CWD still exists, re-run Authorize and verify the
//     current binding matches the staged binding.
//   - When the staged CWD has disappeared or cannot be resolved, still check
//     durable enrollment via OutboxAuthority (if implemented) so removing a
//     repository/managed enrollment revokes the stage even if CWD is gone; if
//     the authority does not implement OutboxAuthority and CWD is non-empty
//     but unresolvable, fail closed by re-running Authorize instead of
//     skipping the check.
//   - When a stage is revoked AFTER one or more batches were already
//     acknowledged, reconcile the cursor with the acknowledged turn coordinates
//     atomically while discarding the unacknowledged remainder so the accepted
//     prefix is never forgotten or rebuilt under another binding.
func (e *Engine) drainPendingOutbox(ctx context.Context) error {
	stages, err := e.cursors.ListOutbox(ctx)
	if err != nil {
		return fmt.Errorf("list outbox: %w", err)
	}
	var errs []error
	for _, stage := range stages {
		if err := ctx.Err(); err != nil {
			return err
		}
		allowed, authErr := e.reauthorizeStage(ctx, stage)
		if authErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			errs = append(errs, fmt.Errorf("reauthorize outbox %s: %w", stage.SourceID, authErr))
			continue
		}
		if !allowed {
			reconcile := reconciledAckedCursor(stage)
			if derr := e.cursors.DiscardOutbox(ctx, stage.SourceID, stage.StageID, reconcile); derr != nil {
				errs = append(errs, fmt.Errorf("discard revoked outbox %s: %w", stage.SourceID, derr))
			}
			continue
		}
		if err := e.drainOutbox(ctx, stage); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			errs = append(errs, fmt.Errorf("replay outbox %s: %w", stage.SourceID, err))
		}
	}
	return errors.Join(errs...)
}

func (e *Engine) reauthorizeStage(ctx context.Context, stage OutboxStage) (bool, error) {
	if stage.Auth.Binding.Origin == "" && stage.Auth.CWD == "" {
		return true, nil
	}
	if stage.Auth.CWD != "" {
		if _, exists := resolveExistingDir(stage.Auth.CWD); exists {
			auth, ok, err := e.authority.Authorize(ctx, SourceRef{
				Kind:            stage.Auth.Kind,
				SourceID:        stage.SourceID,
				NativeSessionID: stage.Auth.NativeSessionID,
				OwnerSessionID:  stage.Auth.OwnerSessionID,
				CWD:             stage.Auth.CWD,
				Binding:         stage.Auth.Binding,
			})
			if err != nil {
				return false, err
			}
			return ok && bindingMatches(stage.Auth.Binding, auth.binding()), nil
		}
		// Recorded CWD is missing/unresolvable: check durable enrollment directly
		// rather than skipping revocation checks.
		if durable, ok := e.authority.(OutboxAuthority); ok {
			return durable.AuthorizeOutbox(ctx, stage.Auth)
		}
		auth, ok, err := e.authority.Authorize(ctx, SourceRef{
			Kind:            stage.Auth.Kind,
			SourceID:        stage.SourceID,
			NativeSessionID: stage.Auth.NativeSessionID,
			OwnerSessionID:  stage.Auth.OwnerSessionID,
			CWD:             stage.Auth.CWD,
			Binding:         stage.Auth.Binding,
		})
		if err != nil {
			return false, err
		}
		return ok && bindingMatches(stage.Auth.Binding, auth.binding()), nil
	}
	if durable, ok := e.authority.(OutboxAuthority); ok {
		return durable.AuthorizeOutbox(ctx, stage.Auth)
	}
	return true, nil
}

// reconciledAckedCursor constructs the minimal cursor advancement reflecting
// batches already acknowledged by Control before a stage was revoked, so a
// later pass under a different binding never reuses already-accepted
// (incarnation_seq, turn_seq) coordinates or re-emits the accepted prefix.
func reconciledAckedCursor(stage OutboxStage) *SourceCursor {
	if stage.Acked <= 0 || stage.Acked > len(stage.Batches) {
		return nil
	}
	lastAcked := stage.Batches[stage.Acked-1]
	reconciled := cloneCursor(stage.BaseCursor)
	reconciled.SourceID = stage.SourceID
	if lastAcked.IncarnationSeq > reconciled.IncarnationSeq {
		reconciled.IncarnationSeq = lastAcked.IncarnationSeq
		reconciled.LastTurnSeq = lastAcked.LastTurnSeq
	} else if lastAcked.IncarnationSeq == reconciled.IncarnationSeq && lastAcked.LastTurnSeq > reconciled.LastTurnSeq {
		reconciled.LastTurnSeq = lastAcked.LastTurnSeq
	}
	if stage.Cursor.Session != nil {
		copied := *stage.Cursor.Session
		reconciled.Session = &copied
	}
	return &reconciled
}

func bindingMatches(staged, current Binding) bool {
	if staged.Origin == "" {
		return true
	}
	return staged.Origin == current.Origin &&
		staged.RepositorySlug == current.RepositorySlug &&
		staged.RunID == current.RunID
}

func (e *Engine) syncSource(ctx context.Context, provider Provider, ref SourceRef) error {
	// Check for an already-pending outbox stage before accepting new source work.
	// Note: drainPendingOutbox ran at Sync start; if a stage still exists here
	// (e.g. concurrent admission), replay it with the same reauthorization guard.
	if stage, ok, err := e.cursors.LoadOutbox(ctx, ref.SourceID); err != nil {
		return fmt.Errorf("load outbox: %w", err)
	} else if ok {
		allowed, authErr := e.reauthorizeStage(ctx, stage)
		if authErr != nil {
			return fmt.Errorf("reauthorize outbox: %w", authErr)
		}
		if !allowed {
			reconcile := reconciledAckedCursor(stage)
			if derr := e.cursors.DiscardOutbox(ctx, stage.SourceID, stage.StageID, reconcile); derr != nil {
				return fmt.Errorf("discard revoked outbox: %w", derr)
			}
		} else if err := e.drainOutbox(ctx, stage); err != nil {
			return err
		}
	}

	authorization, ok, err := e.authority.Authorize(ctx, ref)
	if err != nil {
		return fmt.Errorf("authorize: %w", err)
	}
	if !ok {
		return nil
	}
	ref.Binding = authorization.binding()
	ref.WorktreeToplevel = authorization.WorktreeRoot

	// Never trust an unverified provider-supplied SeedLineage; derive seed
	// lineage exclusively by authenticating SwitchMarker against the trusted
	// SwitchReceiptStore.
	ref.Seed = nil
	if ref.SwitchMarker != nil {
		lineage, verified, verr := VerifySwitchMarker(ctx, ref.SwitchMarker, ref.NativeSessionID, e.switchReceipts)
		if verr != nil {
			return fmt.Errorf("verify switch marker: %w", verr)
		}
		if verified {
			ref.Seed = lineage
		}
	}

	for range maxDrainPasses {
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
		session := mergeSession(cursor.Session, delta.Session, ref, e.scrubber)
		next := SourceCursor{
			SourceID:         ref.SourceID,
			IncarnationState: state,
			RowDigests:       delta.RowDigests,
			Session:          session,
		}
		if next.RowDigests == nil {
			next.RowDigests = cursor.RowDigests
		}
		if len(turns) > 0 {
			batches, err := EncodeIngestBatch(batchSourceOf(ref, session, state.IncarnationSeq, e.scrubber), state.IncarnationSeq, turns)
			if err != nil {
				return fmt.Errorf("encode: %w", err)
			}
			if err := e.stageAndUpload(ctx, ref, cursor, next, batches); err != nil {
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

// stageAndUpload atomically reserves a stage for (sourceID, previous.Revision)
// before the first send, then uploads and transactionally settles the final ACK.
func (e *Engine) stageAndUpload(
	ctx context.Context,
	ref SourceRef,
	previous SourceCursor,
	next SourceCursor,
	batches []EncodedBatch,
) error {
	authRef := OutboxAuthRef{
		Kind:            ref.Kind,
		NativeSessionID: normalizeNativeID(e.scrubber, ref.NativeSessionID),
		OwnerSessionID:  normalizeNativeID(e.scrubber, ref.OwnerSessionID),
		CWD:             ref.CWD,
		Binding:         ref.Binding,
	}
	stage := OutboxStage{
		SourceID:   next.SourceID,
		StageID:    computeStageID(next.SourceID, previous.Revision, batches),
		Revision:   previous.Revision,
		Auth:       authRef,
		BaseCursor: previous,
		Cursor:     next,
		Batches:    batches,
	}
	if err := e.cursors.StageOutbox(ctx, stage, previous.Revision); err != nil {
		return fmt.Errorf("stage outbox: %w", err)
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
			if err := e.cursors.AdvanceOutbox(ctx, stage.SourceID, stage.StageID, stage.Acked); err != nil {
				return fmt.Errorf("persist outbox progress: %w", err)
			}
		}
	}
	if err := e.cursors.SettleOutbox(ctx, stage); err != nil {
		return fmt.Errorf("settle outbox: %w", err)
	}
	return nil
}

func batchSourceOf(ref SourceRef, session *CollectedSession, incarnationSeq int, scrubber Scrubber) BatchSource {
	safeNative := normalizeNativeID(scrubber, ref.NativeSessionID)
	safeOwner := normalizeNativeID(scrubber, ref.OwnerSessionID)
	source := BatchSource{
		HarnessKind:     ref.Kind,
		NativeSessionID: safeNative,
		OwnerSessionID:  safeOwner,
		Origin:          ref.Binding.Origin,
		RepositorySlug:  ref.Binding.RepositorySlug,
		RunID:           ref.Binding.RunID,
		StartedAt:       normalizeTimestamp(ref.ModifiedAt, time.Unix(0, 0).UTC()),
	}
	if session != nil {
		source.HarnessVersion = session.HarnessVersion
		source.GitBranch = session.GitBranch
		source.Title = session.Title
		if session.OwnerSessionID != "" {
			source.OwnerSessionID = normalizeNativeID(scrubber, session.OwnerSessionID)
		}
		if !session.StartedAt.IsZero() {
			source.StartedAt = normalizeTimestamp(session.StartedAt, source.StartedAt)
		}
	}
	if ref.Seed != nil && ref.Seed.TargetSessionID == ref.NativeSessionID {
		targetInc := ref.Seed.TargetIncarnationSeq
		if targetInc == 0 {
			targetInc = 1
		}
		source.SeedSwitchID = ref.Seed.SwitchID
		source.SeedReceiptSHA256 = ref.Seed.ReceiptSHA256
		source.SeedSourceSessionID = normalizeNativeID(scrubber, ref.Seed.SourceSessionID)
		source.SeedIncarnationSeq = ref.Seed.SourceIncarnationSeq
		source.SeedTargetIncarnation = targetInc
		if incarnationSeq == targetInc && incarnationSeq == 1 {
			source.SeedUpToTurnSeq = ref.Seed.UpToTurnSeq
			if len(ref.Seed.EntryDigests) > 0 {
				source.SeedEntryDigests = append([]string(nil), ref.Seed.EntryDigests...)
			}
		}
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

// mergeSession keeps settled session metadata scrubbed, bounded, and
// replay-stable: StartedAt comes from the native header or first accepted
// baseline and is never overwritten by a later delta or page timestamp.
func mergeSession(previous, delta *CollectedSession, ref SourceRef, scrubber Scrubber) *CollectedSession {
	merged := CollectedSession{
		HarnessKind:     ref.Kind,
		HarnessVersion:  scrubMetadata(scrubber, sanitizeUTF8(ref.HarnessVersion), MaxHarnessVersionBytes),
		NativeSessionID: normalizeNativeID(scrubber, ref.NativeSessionID),
		OwnerSessionID:  normalizeNativeID(scrubber, ref.OwnerSessionID),
		GitBranch:       scrubMetadata(scrubber, sanitizeUTF8(ref.GitBranch), MaxGitBranchBytes),
	}
	hasBaselineStart := false
	if previous != nil {
		merged = *previous
		if isMarshalableTime(previous.StartedAt) {
			hasBaselineStart = true
		}
	}
	if delta != nil {
		if delta.HarnessKind != "" {
			merged.HarnessKind = delta.HarnessKind
		}
		if delta.HarnessVersion != "" {
			merged.HarnessVersion = scrubMetadata(scrubber, sanitizeUTF8(delta.HarnessVersion), MaxHarnessVersionBytes)
		}
		if delta.NativeSessionID != "" {
			merged.NativeSessionID = normalizeNativeID(scrubber, delta.NativeSessionID)
		}
		if delta.OwnerSessionID != "" {
			merged.OwnerSessionID = normalizeNativeID(scrubber, delta.OwnerSessionID)
		}
		if delta.GitBranch != "" {
			merged.GitBranch = scrubMetadata(scrubber, sanitizeUTF8(delta.GitBranch), MaxGitBranchBytes)
		}
		if delta.Title != "" {
			merged.Title = scrubMetadata(scrubber, sanitizeUTF8(delta.Title), MaxTitleBytes)
		}
		if !hasBaselineStart && isMarshalableTime(delta.StartedAt) {
			merged.StartedAt = delta.StartedAt.UTC()
			hasBaselineStart = true
		}
	}
	if !hasBaselineStart {
		merged.StartedAt = normalizeTimestamp(ref.ModifiedAt, time.Unix(0, 0).UTC())
	}
	return &merged
}

func sessionEquals(a, b *CollectedSession) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
