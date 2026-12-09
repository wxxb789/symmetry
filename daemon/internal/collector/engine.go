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
	InstanceID     string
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
	instanceID     string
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
	instanceID := options.InstanceID
	if instanceID == "" {
		instanceID = DefaultInstanceID
	} else if !isLowerUUID(instanceID) {
		return nil, fmt.Errorf("%w: invalid instance_id %q", ErrEngineConfig, instanceID)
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
		instanceID:     instanceID,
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
// Before replaying any stage, it checks durable authority authorization using
// only the opaque, scrub-safe OutboxAuthRef (never raw header CWD):
//   - Authorities implementing OutboxAuthority verify the exact opaque
//     AuthFingerprint against current enrollments and physical root identity.
//   - Authorities without OutboxAuthority are re-checked via Authorize using
//     scrub-safe fields (never raw CWD), and fail closed unless the current
//     binding and optional AuthFingerprint still match.
//   - When a stage is revoked AFTER one or more batches were already
//     acknowledged, reconcile the cursor with the acknowledged turn coordinates
//     AND the last acknowledged batch's source offset / row-ledger watermark
//     atomically while discarding the unacknowledged remainder so the accepted
//     prefix is never forgotten or re-emitted under another binding.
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
		verdict, authErr := e.reauthorizeStage(ctx, stage)
		if authErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			errs = append(errs, fmt.Errorf("reauthorize outbox %s: %w", stage.SourceID, authErr))
			continue
		}
		switch verdict {
		case OutboxAuthProofMissing:
			// Do NOT upload while live proof is missing, and do NOT delete the
			// replayable stage: wait for trusted rediscovery to re-bind or
			// disprove the checkout.
			continue
		case OutboxAuthRevoked:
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

func (e *Engine) reauthorizeStage(ctx context.Context, stage OutboxStage) (OutboxAuthVerdict, error) {
	if stage.Auth.Binding.Origin == "" && stage.Auth.AuthFingerprint == "" {
		return OutboxAuthAllowed, nil
	}
	if verdictAuth, ok := e.authority.(OutboxVerdictAuthority); ok {
		return verdictAuth.VerifyOutbox(ctx, stage.Auth)
	}
	if durable, ok := e.authority.(OutboxAuthority); ok {
		allowed, err := durable.AuthorizeOutbox(ctx, stage.Auth)
		if err != nil {
			return OutboxAuthRevoked, err
		}
		if allowed {
			return OutboxAuthAllowed, nil
		}
		return OutboxAuthRevoked, nil
	}
	auth, ok, err := e.authority.Authorize(ctx, SourceRef{
		Kind:            stage.Auth.Kind,
		SourceID:        stage.SourceID,
		NativeSessionID: stage.Auth.NativeSessionID,
		OwnerSessionID:  stage.Auth.OwnerSessionID,
		Binding:         stage.Auth.Binding,
	})
	if err != nil {
		return OutboxAuthRevoked, err
	}
	if !ok || !bindingMatches(stage.Auth.Binding, auth.binding()) {
		return OutboxAuthRevoked, nil
	}
	if stage.Auth.AuthFingerprint != "" && auth.AuthFingerprint != stage.Auth.AuthFingerprint {
		return OutboxAuthRevoked, nil
	}
	return OutboxAuthAllowed, nil
}

func (e *Engine) reauthorizeStageOnRediscovery(
	ctx context.Context,
	ref SourceRef,
	stage OutboxStage,
) (OutboxAuthVerdict, error) {
	if stage.Auth.Binding.Origin == "" && stage.Auth.AuthFingerprint == "" {
		return OutboxAuthAllowed, nil
	}
	if rediscover, ok := e.authority.(OutboxRediscoveryAuthority); ok {
		return rediscover.VerifyUnpinnedRediscovery(ctx, ref, stage.Auth)
	}
	verdict, err := e.reauthorizeStage(ctx, stage)
	if err != nil || verdict != OutboxAuthProofMissing {
		return verdict, err
	}
	auth, ok, err := e.authority.Authorize(ctx, ref)
	if err != nil {
		return OutboxAuthProofMissing, err
	}
	if ok && stageMatchesAuthorization(stage, auth) {
		return OutboxAuthAllowed, nil
	}
	return OutboxAuthRevoked, nil
}

func stageMatchesAuthorization(stage OutboxStage, auth Authorization) bool {
	if stage.Auth.Binding.Origin == "" && stage.Auth.AuthFingerprint == "" {
		return true
	}
	if !bindingMatches(stage.Auth.Binding, auth.binding()) {
		return false
	}
	if stage.Auth.AuthFingerprint != "" && auth.AuthFingerprint != stage.Auth.AuthFingerprint {
		return false
	}
	return true
}

// reconciledAckedCursor constructs the exact cursor advancement reflecting
// batches already acknowledged by Control before a stage was revoked, including
// the acknowledged turn coordinates and the source-consumption watermark
// (byte offset + digests for JSONL, or committed row ledger for snapshots) so a
// later pass under a different binding resumes strictly after the accepted
// prefix instead of re-emitting already-acknowledged turns.
func reconciledAckedCursor(stage OutboxStage) *SourceCursor {
	if stage.Acked <= 0 || stage.Acked > len(stage.Batches) {
		return nil
	}
	idx := stage.Acked - 1
	lastAcked := stage.Batches[idx]
	reconciled := cloneCursor(stage.BaseCursor)
	reconciled.SourceID = stage.SourceID
	if stage.Cursor.FileID != "" {
		reconciled.FileID = stage.Cursor.FileID
	}
	if lastAcked.IncarnationSeq > reconciled.IncarnationSeq {
		reconciled.IncarnationSeq = lastAcked.IncarnationSeq
		reconciled.LastTurnSeq = lastAcked.LastTurnSeq
		reconciled.CommittedOffset = 0
		reconciled.PrefixSHA256 = ""
		reconciled.TailSHA256 = ""
		reconciled.Continuation = nil
	} else if lastAcked.IncarnationSeq == reconciled.IncarnationSeq && lastAcked.LastTurnSeq > reconciled.LastTurnSeq {
		reconciled.LastTurnSeq = lastAcked.LastTurnSeq
	}
	if idx < len(stage.BatchWatermarks) {
		wm := stage.BatchWatermarks[idx]
		if wm.HasOffset {
			reconciled.CommittedOffset = wm.Offset
			reconciled.PrefixSHA256 = wm.PrefixSHA
			reconciled.TailSHA256 = wm.TailSHA
		}
		if len(wm.RowDigests) > 0 {
			reconciled.RowDigests = maps.Clone(wm.RowDigests)
		}
		if wm.HasCont {
			if len(wm.Continuation) > 0 {
				reconciled.Continuation = append([]byte(nil), wm.Continuation...)
			} else {
				reconciled.Continuation = nil
			}
		}
		if wm.Session != nil {
			copied := *wm.Session
			reconciled.Session = &copied
			return &reconciled
		}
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
	// When proof is missing (cold restart of an unpinned ad-hoc checkout),
	// re-probe via rediscovery and ONLY discard when an enrollment change or
	// live Git probe positively disproves the staged binding. A transient
	// probe failure (e.g. Git timeout or temporarily missing subdirectory)
	// retains the pending stage and skips new work.
	if stage, pending, err := e.cursors.LoadOutbox(ctx, ref.SourceID); err != nil {
		return fmt.Errorf("load outbox: %w", err)
	} else if pending {
		verdict, authErr := e.reauthorizeStageOnRediscovery(ctx, ref, stage)
		if authErr != nil {
			return fmt.Errorf("reauthorize outbox: %w", authErr)
		}
		switch verdict {
		case OutboxAuthAllowed:
			if err := e.drainOutbox(ctx, stage); err != nil {
				return err
			}
		case OutboxAuthProofMissing:
			// Live proof is still temporarily unavailable (for example, the
			// recorded CWD subdirectory is temporarily missing or the live
			// probe could not complete). Retain the pending stage and skip new
			// source work until proof returns or revocation is positively proved.
			return nil
		default:
			reconcile := reconciledAckedCursor(stage)
			if derr := e.cursors.DiscardOutbox(ctx, stage.SourceID, stage.StageID, reconcile); derr != nil {
				return fmt.Errorf("discard revoked outbox: %w", derr)
			}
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
			if errors.Is(err, ErrSourceIdentityMismatch) {
				// P1-1: The file identity or header changed after discovery.
				// Abort this stale authorization immediately so the next
				// authoritative discovery re-authorizes the live file instead
				// of emitting an unenrolled checkout under a stale binding.
				e.onError(fmt.Errorf("source %s: %w", ref.SourceID, err))
				return nil
			}
			return fmt.Errorf("parse: %w", err)
		}
		if delta.Malformed != nil {
			e.onError(fmt.Errorf("source %s: %w", ref.SourceID, delta.Malformed))
		}
		if delta.Unsupported > 0 {
			e.onError(fmt.Errorf("source %s: %w: %d records skipped", ref.SourceID, ErrUnsupportedRecord, delta.Unsupported))
		}
		if delta.Incomplete {
			// An incomplete snapshot (malformed or unterminated tail) MUST NOT
			// persist any cursor or session baseline (even on first discovery).
			return nil
		}
		turns, marks, state, err := buildTurnsWithWatermarks(ref, cursor, delta, e.scrubber)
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
			sourceForRange := func(firstIdx, lastIdx int) BatchSource {
				batchSession := sessionForTurnRange(cursor.Session, session, marks, firstIdx, lastIdx, len(turns), ref, e.scrubber)
				src := batchSourceOf(ref, batchSession, state.IncarnationSeq, e.scrubber)
				src.InstanceID = e.instanceID
				return src
			}
			batches, err := encodeIngestBatchesAtomicWithSource(sourceForRange, state.IncarnationSeq, turns, marks)
			if err != nil {
				if delta.OversizedSingleLine {
					// Rule 3: an attempted single oversized line (>64 MiB)
					// failed to encode/process — report the error and skip past
					// that line by advancing the cursor so the collector never
					// deadlocks on one bad oversized line.
					e.onError(fmt.Errorf("source %s: skipping oversized line at offset %d: %w", ref.SourceID, cursor.CommittedOffset, err))
					skipNext := SourceCursor{
						SourceID:         ref.SourceID,
						IncarnationState: state,
						RowDigests:       next.RowDigests,
						Session:          cursor.Session,
					}
					skipNext.LastTurnSeq = cursor.LastTurnSeq
					if delta.Rewritten && state.IncarnationSeq > cursor.IncarnationSeq {
						skipNext.LastTurnSeq = 0
					}
					if saveErr := e.cursors.Save(ctx, skipNext, cursor.Revision); saveErr != nil {
						return fmt.Errorf("save cursor after skipping oversized line: %w", saveErr)
					}
					if !delta.More || delta.LocalBudgetStopped || delta.OversizedSingleLine {
						return nil
					}
					continue
				}
				return fmt.Errorf("encode: %w", err)
			}
			watermarks, err := computeBatchWatermarks(cursor, next, turns, marks, batches, delta.PrunedRowKeys, ref, e.scrubber)
			if err != nil {
				return fmt.Errorf("watermark: %w", err)
			}
			if err := e.stageAndUpload(ctx, ref, authorization, cursor, next, batches, watermarks, delta.OversizedSingleLine); err != nil {
				return err
			}
			// P2-1: Stop at the 64 MiB local threshold (or isolated oversized
			// line) per Sync poll instead of looping 32x (~2 GiB) in one Sync.
			if !delta.More || delta.LocalBudgetStopped || delta.OversizedSingleLine {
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
		if !delta.More || delta.LocalBudgetStopped || delta.OversizedSingleLine {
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
	authorization Authorization,
	previous SourceCursor,
	next SourceCursor,
	batches []EncodedBatch,
	watermarks []BatchWatermark,
	oversizedSingleLine bool,
) error {
	authRef := OutboxAuthRef{
		Kind:             ref.Kind,
		NativeSessionID:  normalizeNativeID(e.scrubber, ref.NativeSessionID),
		OwnerSessionID:   normalizeNativeID(e.scrubber, ref.OwnerSessionID),
		AuthFingerprint:  authorization.AuthFingerprint,
		EnrollmentDigest: authorization.EnrollmentDigest,
		Binding:          ref.Binding,
	}
	stage := OutboxStage{
		SourceID:            next.SourceID,
		StageID:             computeStageID(next.SourceID, previous.Revision, batches),
		Revision:            previous.Revision,
		Auth:                authRef,
		BaseCursor:          previous,
		Cursor:              next,
		Batches:             batches,
		BatchWatermarks:     watermarks,
		OversizedSingleLine: oversizedSingleLine,
	}
	if err := e.cursors.StageOutbox(ctx, stage, previous.Revision); err != nil {
		return fmt.Errorf("stage outbox: %w", err)
	}
	return e.drainOutbox(ctx, stage)
}

// computeBatchWatermarks derives the exact per-batch committed source offset,
// parser-bound head/tail digests (computed from the SAME verified read
// generation, never reopening the file post-parse), per-batch provider
// continuation snapshot, and snapshot row ledger watermark for each encoded
// batch. When partial ACK occurs and a later batch is revoked, reconciling to
// the last ACKed batch's watermark resumes strictly after the acknowledged
// prefix only when verifiable digests exist.
func computeBatchWatermarks(
	previous SourceCursor,
	next SourceCursor,
	turns []CollectedTurn,
	marks []turnSourceMark,
	batches []EncodedBatch,
	prunedRowKeys []string,
	ref SourceRef,
	scrubber Scrubber,
) ([]BatchWatermark, error) {
	if len(batches) == 0 {
		return nil, nil
	}
	watermarks := make([]BatchWatermark, len(batches))
	isSnapshot := next.RowDigests != nil && (len(next.RowDigests) > 0 || len(previous.RowDigests) > 0)
	var runningRows map[string]RowDigest
	if isSnapshot {
		runningRows = maps.Clone(previous.RowDigests)
		if runningRows == nil {
			runningRows = make(map[string]RowDigest)
		}
		// On a verified final snapshot page, vanished rows have already been
		// proved absent across the entire complete file; remove them from the
		// partial watermark base so replacing rows at the 65,536 ceiling across
		// multiple upload batches stays strictly <= maxSnapshotRowBudget in
		// every durable and reconcilable checkpoint.
		for _, prunedKey := range prunedRowKeys {
			delete(runningRows, prunedKey)
		}
	}
	// Build seq -> mark lookup for turns in this delta.
	markBySeq := make(map[int]turnSourceMark, len(turns))
	for i, t := range turns {
		if i < len(marks) {
			markBySeq[t.TurnSeq] = marks[i]
		}
	}
	runningOffset := previous.CommittedOffset
	runningPrefix := previous.PrefixSHA256
	runningTail := previous.TailSHA256
	hasRunningOffset := false
	runningCont := append([]byte(nil), previous.Continuation...)
	hasRunningCont := false
	var runningSession *CollectedSession
	if previous.Session != nil {
		copied := *previous.Session
		runningSession = &copied
	}
	if next.IncarnationSeq > previous.IncarnationSeq {
		runningOffset = 0
		runningPrefix = ""
		runningTail = ""
		runningCont = nil
		runningSession = nil
	}
	for bi, batch := range batches {
		var wm BatchWatermark
		if bi == len(batches)-1 {
			// The final batch commits the entire delta's proposed cursor.
			wm.HasOffset = true
			wm.Offset = next.CommittedOffset
			wm.PrefixSHA = next.PrefixSHA256
			wm.TailSHA = next.TailSHA256
			wm.HasCont = true
			if len(next.Continuation) > 0 {
				wm.Continuation = append([]byte(nil), next.Continuation...)
			}
			if next.Session != nil {
				copied := *next.Session
				wm.Session = &copied
			}
			if isSnapshot {
				wm.RowDigests = maps.Clone(next.RowDigests)
			}
			watermarks[bi] = wm
			continue
		}
		batchMaxOffset := runningOffset
		batchPrefix := runningPrefix
		batchTail := runningTail
		batchHasOffset := hasRunningOffset
		batchCont := runningCont
		batchHasCont := hasRunningCont
		batchSession := runningSession
		// Check whether the next batch starts on a turn produced by the same
		// source record (multi-turn JSONL line, e.g. assistant message with
		// multiple tool_use blocks). If so, we cannot advance the byte offset
		// past that shared line without skipping the remaining turns in batch+1.
		var nextBatchStartOffset int64
		var nextBatchStartDeferred bool
		var nextRowKey string
		if nextFirst, ok := markBySeq[batches[bi+1].FirstTurnSeq]; ok {
			nextBatchStartOffset = nextFirst.offsetEnd
			nextBatchStartDeferred = nextFirst.deferred
			nextRowKey = nextFirst.rowKey
		}
		for seq := batch.FirstTurnSeq; seq <= batch.LastTurnSeq; seq++ {
			m, ok := markBySeq[seq]
			if !ok {
				continue
			}
			if m.deferred {
				// Deferred flush drafts carry an exact provider-owned
				// continuation snapshot paired with the verified scan/boundary
				// byte offset (which may equal batchMaxOffset, e.g. prior-page
				// flush or EOF flush after a canonical at the same offset).
				// Advance whenever this draft's coordinate is at or beyond the
				// running offset and has verified digests (or stays at base
				// offset 0 with empty digests on an empty-records EOF flush).
				if m.offsetEnd >= batchMaxOffset &&
					(m.offsetEnd == 0 || (m.prefixSHA != "" && m.tailSHA != "")) {
					batchMaxOffset = m.offsetEnd
					batchPrefix = m.prefixSHA
					batchTail = m.tailSHA
					batchHasOffset = true
					if m.continuation != nil {
						batchCont = append([]byte(nil), m.continuation...)
						batchHasCont = true
					}
					if m.session != nil && scrubber != nil {
						batchSession = mergeSession(previous.Session, m.session, ref, scrubber)
					}
				}
			} else if m.offsetEnd > batchMaxOffset {
				sharedNativeLine := nextBatchStartOffset > 0 && !nextBatchStartDeferred && m.offsetEnd == nextBatchStartOffset
				if !sharedNativeLine &&
					m.prefixSHA != "" && m.tailSHA != "" {
					batchMaxOffset = m.offsetEnd
					batchPrefix = m.prefixSHA
					batchTail = m.tailSHA
					batchHasOffset = true
					if m.continuation != nil {
						batchCont = append([]byte(nil), m.continuation...)
						batchHasCont = true
					}
					if m.session != nil && scrubber != nil {
						batchSession = mergeSession(previous.Session, m.session, ref, scrubber)
					}
				}
			}
			if isSnapshot && m.rowKey != "" && m.rowDigest != "" {
				// Likewise, only checkpoint a snapshot row once all turns from
				// that row have been covered by this batch (not split across batches).
				if nextRowKey == "" || m.rowKey != nextRowKey {
					runningRows[m.rowKey] = RowDigest{Digest: m.rowDigest}
				}
			}
		}
		if batchHasOffset {
			runningOffset = batchMaxOffset
			runningPrefix = batchPrefix
			runningTail = batchTail
			hasRunningOffset = true
			wm.HasOffset = true
			wm.Offset = batchMaxOffset
			wm.PrefixSHA = batchPrefix
			wm.TailSHA = batchTail
		}
		if batchHasCont {
			runningCont = batchCont
			hasRunningCont = true
			wm.HasCont = true
			if len(batchCont) > 0 {
				wm.Continuation = append([]byte(nil), batchCont...)
			}
		}
		if batchSession != nil {
			runningSession = batchSession
			copied := *batchSession
			wm.Session = &copied
		}
		if isSnapshot {
			if len(runningRows) > maxSnapshotRowBudget {
				return nil, fmt.Errorf("%w: partial upload watermark exceeds %d rows", ErrSnapshotBudgetExceeded, maxSnapshotRowBudget)
			}
			wm.RowDigests = maps.Clone(runningRows)
		}
		watermarks[bi] = wm
	}
	return watermarks, nil
}

func (e *Engine) drainOutbox(ctx context.Context, stage OutboxStage) error {
	for index := stage.Acked; index < len(stage.Batches); index++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := e.uploader.Upload(ctx, stage.Batches[index]); err != nil {
			if IsTerminalReject(err) {
				// P1-3 (Rule 3): Definitive, record-specific terminal upload
				// rejection. Report the error and atomically retire the stage
				// while advancing the cursor past the failed record's complete
				// offset so subsequent records are never deadlocked.
				// Transient/ACK-uncertain errors fall through untouched and
				// preserve byte-identical replay.
				e.onError(fmt.Errorf("source %s: terminal upload rejection for batch %s: %w", stage.SourceID, stage.Batches[index].BatchID, err))
				skipCursor := retiredRejectedCursor(stage)
				if derr := e.cursors.DiscardOutbox(ctx, stage.SourceID, stage.StageID, &skipCursor); derr != nil {
					return fmt.Errorf("retire rejected outbox %s: %w", stage.SourceID, derr)
				}
				return nil
			}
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

// retiredRejectedCursor constructs the durable cursor after a definitive
// record-specific terminal upload rejection: it advances the file offset,
// digests, continuation, and session state past the rejected record so later
// lines proceed cleanly, while keeping LastTurnSeq at the last actually
// acknowledged turn sequence (not counting the rejected batch's turns).
func retiredRejectedCursor(stage OutboxStage) SourceCursor {
	retired := cloneCursor(stage.Cursor)
	retired.SourceID = stage.SourceID
	if stage.Acked > 0 && stage.Acked <= len(stage.Batches) {
		retired.LastTurnSeq = stage.Batches[stage.Acked-1].LastTurnSeq
		return retired
	}
	if stage.Cursor.IncarnationSeq > stage.BaseCursor.IncarnationSeq {
		retired.LastTurnSeq = 0
	} else {
		retired.LastTurnSeq = stage.BaseCursor.LastTurnSeq
	}
	return retired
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
		source.HeadOID = session.HeadOID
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

func sessionForTurnRange(
	previous *CollectedSession,
	finalSession *CollectedSession,
	marks []turnSourceMark,
	firstIdx, lastIdx, totalTurns int,
	ref SourceRef,
	scrubber Scrubber,
) *CollectedSession {
	if lastIdx >= totalTurns-1 {
		return finalSession
	}
	for i := lastIdx; i >= firstIdx && i >= 0; i-- {
		if i < len(marks) && marks[i].session != nil {
			return mergeSession(previous, marks[i].session, ref, scrubber)
		}
	}
	return finalSession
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
		if delta.HeadOID != "" {
			merged.HeadOID = delta.HeadOID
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
