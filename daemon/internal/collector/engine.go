package collector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	InstanceID     string
	Providers      []Provider
	Roots          []string
	Authority      SourceAuthority
	SwitchReceipts SwitchReceiptStore
	Scrubber       Scrubber
	RefreshSecrets func() error
	Uploader       Uploader
	Cursors        CursorStore
	RescanInterval time.Duration
	Hints          <-chan struct{}
	OnError        func(error)
	// OnQuarantine receives one plaintext-free receipt per deterministically
	// quarantined draft. Receipts are persisted with the exact page that
	// produced them, so a non-nil error leaves the receipt durably pending for
	// replay on a later pass. When nil the receipt is reported through OnError.
	OnQuarantine func(QuarantineReceipt) error
	// SourceLocks shares per-source lifecycle mutexes with every other Engine
	// in the process. A resident daemon passes one set to background
	// collection and on-demand passes; nil creates an engine-local set.
	SourceLocks *SourceLockSet
}

// SourceLockSet serializes one source's complete outbox lifecycle — staging,
// reauthorization, discard, and in-flight upload ownership — across every
// Engine that shares it, so two engines can never upload or advance the same
// source concurrently. Distinct sources still proceed independently.
type SourceLockSet struct {
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

// NewSourceLockSet returns an empty shared per-source lock set.
func NewSourceLockSet() *SourceLockSet {
	return &SourceLockSet{locks: make(map[string]*sync.Mutex)}
}

func (s *SourceLockSet) mutex(sourceID string) *sync.Mutex {
	s.mu.Lock()
	mu, ok := s.locks[sourceID]
	if !ok {
		mu = &sync.Mutex{}
		s.locks[sourceID] = mu
	}
	s.mu.Unlock()
	return mu
}

type Engine struct {
	instanceID     string
	providers      []Provider
	roots          []string
	authority      SourceAuthority
	switchReceipts SwitchReceiptStore
	scrubber       Scrubber
	refreshSecrets func() error
	uploader       Uploader
	cursors        CursorStore
	rescanInterval time.Duration
	hints          <-chan struct{}
	onError        func(error)
	onQuarantine   func(QuarantineReceipt) error
	passGate       chan struct{}
	discoverGate   chan struct{}
	uploadGate     chan struct{}
	sourceLocks    *SourceLockSet
	quarantineMu   sync.Mutex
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
	discoverGate := make(chan struct{}, 1)
	discoverGate <- struct{}{}
	uploadGate := make(chan struct{}, 1)
	uploadGate <- struct{}{}
	sourceLocks := options.SourceLocks
	if sourceLocks == nil {
		sourceLocks = NewSourceLockSet()
	}
	return &Engine{
		instanceID:     instanceID,
		providers:      options.Providers,
		roots:          append([]string(nil), options.Roots...),
		authority:      options.Authority,
		switchReceipts: options.SwitchReceipts,
		scrubber:       options.Scrubber,
		refreshSecrets: options.RefreshSecrets,
		uploader:       options.Uploader,
		cursors:        options.Cursors,
		rescanInterval: interval,
		hints:          options.Hints,
		onError:        onError,
		onQuarantine:   options.OnQuarantine,
		passGate:       gate,
		discoverGate:   discoverGate,
		uploadGate:     uploadGate,
		sourceLocks:    sourceLocks,
	}, nil
}

// lockSource serializes outbox stage mutations, discard/reconciliation, and
// in-flight HTTP upload ownership for a single sourceID while allowing
// discovery and upload of distinct sources to proceed independently.
func (e *Engine) lockSource(sourceID string) func() {
	mu := e.sourceLocks.mutex(sourceID)
	mu.Lock()
	return mu.Unlock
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

func (e *Engine) acquireDiscover(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-e.discoverGate:
		return nil
	}
}

func (e *Engine) releaseDiscover() {
	e.discoverGate <- struct{}{}
}

func (e *Engine) acquireUpload(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-e.uploadGate:
		return nil
	}
}

func (e *Engine) releaseUpload() {
	e.uploadGate <- struct{}{}
}

func (e *Engine) refreshSecretsBeforeSource() error {
	if e.refreshSecrets == nil {
		return nil
	}
	if err := e.refreshSecrets(); err != nil {
		return fmt.Errorf("refresh scrub secrets: %w", err)
	}
	return nil
}

// Flush drains every persisted outbox stage without discovering new sources.
// Recovery uses it to replay accepted-but-unacknowledged batches after a
// restart, including a deleted or renamed native source.
func (e *Engine) Flush(ctx context.Context) error {
	if err := e.acquireUpload(ctx); err != nil {
		return err
	}
	defer e.releaseUpload()
	return e.drainPendingOutbox(ctx, true)
}

// UploadPending drains all unblocked persisted outbox stages without running
// transcript discovery. Long-running loops invoke DiscoverAndStage and
// UploadPending on independent cycles so slow or stalled HTTP egress cannot
// starve authoritative 30-second discovery and local staging.
func (e *Engine) UploadPending(ctx context.Context) error {
	if err := e.acquireUpload(ctx); err != nil {
		return err
	}
	defer e.releaseUpload()
	return e.drainPendingOutbox(ctx, false)
}

// DiscoverAndStage runs one authoritative discovery, parsing, scrubbing, and
// local outbox staging pass across all configured providers without blocking
// on HTTP egress. Sources that already have a pending outbox stage are
// re-verified (re-binding or discarding revoked stages) and skipped for new
// staging until the upload loop settles them.
func (e *Engine) DiscoverAndStage(ctx context.Context) error {
	if err := e.acquireDiscover(ctx); err != nil {
		return err
	}
	defer e.releaseDiscover()
	return e.discoverSources(ctx, false)
}

// Sync performs one full authoritative pass: first draining persisted pending
// outbox stages independently of transcript discovery, then discovering,
// staging, and uploading every authorized source.
func (e *Engine) Sync(ctx context.Context) error {
	if err := e.acquirePass(ctx); err != nil {
		return err
	}
	defer e.releasePass()
	if err := e.acquireDiscover(ctx); err != nil {
		return err
	}
	defer e.releaseDiscover()
	if err := e.acquireUpload(ctx); err != nil {
		return err
	}
	defer e.releaseUpload()

	var errs []error
	if err := e.drainPendingOutbox(ctx, false); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		errs = append(errs, err)
	}
	if err := e.discoverSources(ctx, true); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (e *Engine) discoverSources(ctx context.Context, uploadInline bool) error {
	// Replay quarantine evidence an earlier page transaction persisted whose
	// sink call never completed (process exit or sink failure) before any new
	// work can advance past it.
	e.replayQuarantineReceipts(ctx)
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
			if err := e.syncSource(ctx, provider, ref, uploadInline); err != nil {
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
func (e *Engine) drainPendingOutbox(ctx context.Context, retryBlocked bool) error {
	e.replayQuarantineReceipts(ctx)
	stages, err := e.cursors.ListOutbox(ctx)
	if err != nil {
		return fmt.Errorf("list outbox: %w", err)
	}
	var errs []error
	for _, stage := range stages {
		if err := ctx.Err(); err != nil {
			return err
		}
		if stage.Blocked != nil && !retryBlocked {
			continue
		}
		if err := e.drainPendingStage(ctx, stage.SourceID, retryBlocked); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// drainPendingStage owns the full per-source reauthorization, discard, and
// upload lifecycle for one sourceID under its per-source mutex so concurrent
// discovery cannot discard a stage while a send/ACK is in flight or from a
// stale Acked snapshot.
func (e *Engine) drainPendingStage(ctx context.Context, sourceID string, retryBlocked bool) error {
	unlock := e.lockSource(sourceID)
	defer unlock()

	stage, pending, err := e.cursors.LoadOutbox(ctx, sourceID)
	if err != nil {
		return fmt.Errorf("load outbox %s: %w", sourceID, err)
	}
	if !pending {
		return nil
	}
	if stage.Blocked != nil && !retryBlocked {
		return nil
	}
	verdict, authErr := e.reauthorizeStage(ctx, stage)
	if authErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("reauthorize outbox %s: %w", stage.SourceID, authErr)
	}
	switch verdict {
	case OutboxAuthProofMissing:
		// Do NOT upload while live proof is missing, and do NOT delete the
		// replayable stage: wait for trusted rediscovery to re-bind or
		// disprove the checkout.
		return nil
	case OutboxAuthRevoked:
		_, err := e.discardStageLocked(ctx, stage)
		return err
	}
	// P2-2: Keep durable blocked state intact until the explicit recovery
	// upload receives a confirmed valid ACK. A crash, network timeout, or
	// invalid 2xx ACK during recovery therefore leaves the exact
	// (source_id, stage_id) durably blocked instead of restoring ordinary
	// periodic retries.
	if err := e.drainOutboxLocked(ctx, stage, stage.Blocked != nil && retryBlocked); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("replay outbox %s: %w", stage.SourceID, err)
	}
	return nil
}

// discardStageLocked atomically re-reads the durable stage under the
// per-source lock and reconciles from the latest persisted Acked watermark
// before discarding, passing the exact expected Acked count when the store
// supports CAS-guarded discards.
func (e *Engine) discardStageLocked(ctx context.Context, stage OutboxStage) (bool, error) {
	latest, pending, err := e.cursors.LoadOutbox(ctx, stage.SourceID)
	if err != nil {
		return false, fmt.Errorf("reload outbox %s before discard: %w", stage.SourceID, err)
	}
	if !pending || latest.StageID != stage.StageID {
		return false, nil
	}
	// P2-1: If a prior send was in flight when the process exited or ended in
	// an unresolved transport state, Control may already have durably accepted
	// that batch. NEVER discard the stage from the stale Acked watermark while
	// provenance is revoked; quarantine/preserve it durably without re-uploading!
	if latest.InFlightBatch != nil {
		e.persistUnresolvedAcceptanceBlock(ctx, latest)
		return true, nil
	}
	reconcile := reconciledAckedCursor(latest)
	if cas, ok := e.cursors.(OutboxAckCASStore); ok {
		if derr := cas.DiscardOutboxIfAcked(ctx, latest.SourceID, latest.StageID, latest.Acked, reconcile); derr != nil {
			if errors.Is(derr, ErrOutboxStageMismatch) {
				return true, nil
			}
			return false, fmt.Errorf("discard revoked outbox %s: %w", latest.SourceID, derr)
		}
		return false, nil
	}
	if derr := e.cursors.DiscardOutbox(ctx, latest.SourceID, latest.StageID, reconcile); derr != nil {
		return false, fmt.Errorf("discard revoked outbox %s: %w", latest.SourceID, derr)
	}
	return false, nil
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

func bindingMatches(staged, current Binding) bool {
	if staged.Origin == "" {
		return true
	}
	return staged.Origin == current.Origin &&
		staged.RepositorySlug == current.RepositorySlug &&
		staged.RunID == current.RunID
}

func (e *Engine) syncSource(ctx context.Context, provider Provider, ref SourceRef, uploadInline bool) error {
	// Check for an already-pending outbox stage under the per-source lock so
	// discovery never races an in-flight upload or discards from a stale Acked
	// snapshot. In decoupled mode (uploadInline == false), skip sources whose
	// per-source mutex is currently held by an active upload so a stalled HTTP
	// send for source A cannot block discovery of sources B, C, ...!
	if !uploadInline {
		mu := e.sourceLocks.mutex(ref.SourceID)
		if !mu.TryLock() {
			// An upload for this exact source is currently in flight; leave it
			// untouched and continue discovering other sources immediately.
			return nil
		}
		defer mu.Unlock()
	} else {
		unlock := e.lockSource(ref.SourceID)
		defer unlock()
	}

	// Check for an already-pending outbox stage before accepting new source work.
	// When proof is missing (cold restart of an unpinned ad-hoc checkout),
	// re-probe via rediscovery and ONLY discard when an enrollment change or
	// live Git probe positively disproves the staged binding. A transient
	// probe failure (e.g. Git timeout or temporarily missing subdirectory)
	// retains the pending stage and skips new work.
	if stage, pending, err := e.cursors.LoadOutbox(ctx, ref.SourceID); err != nil {
		return fmt.Errorf("load outbox: %w", err)
	} else if pending {
		if stage.Blocked != nil {
			// Durable terminal/auth block is active for this source. Keep the
			// pending stage intact without busy-retrying identical rejected
			// bytes until explicit recovery or re-authentication clears it.
			return nil
		}
		verdict, authErr := e.reauthorizeStageOnRediscovery(ctx, ref, stage)
		if authErr != nil {
			return fmt.Errorf("reauthorize outbox: %w", authErr)
		}
		switch verdict {
		case OutboxAuthAllowed:
			if !uploadInline {
				// Decoupled discovery mode: stage is valid and ready for the
				// independent egress loop; do not block discovery on HTTP I/O.
				return nil
			}
			if err := e.drainOutboxLocked(ctx, stage, false); err != nil {
				return err
			}
		case OutboxAuthProofMissing:
			// Live proof is still temporarily unavailable (for example, the
			// recorded CWD subdirectory is temporarily missing or the live
			// probe could not complete). Retain the pending stage and skip new
			// source work until proof returns or revocation is positively proved.
			return nil
		default:
			preserved, derr := e.discardStageLocked(ctx, stage)
			if derr != nil {
				return derr
			}
			if preserved {
				return nil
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

	// P2-1: Enforce ONE shared 64 MiB byte budget across all parser pages
	// within this Sync poll for this source.
	budget := NewPollBudget(MaxLocalReadBytes)
	for range maxDrainPasses {
		if err := ctx.Err(); err != nil {
			return err
		}
		// P0-1: Refresh active/rotated team credential values immediately
		// before parsing, scrubbing, and staging this source so a concurrent
		// `launch` started mid-pass is always redacted. Fail closed on custody
		// read/decrypt/parse errors.
		if err := e.refreshSecretsBeforeSource(); err != nil {
			return err
		}
		cursor, ok, err := e.cursors.Load(ctx, ref.SourceID)
		if err != nil {
			return fmt.Errorf("load cursor: %w", err)
		}
		if !ok {
			cursor = SourceCursor{SourceID: ref.SourceID}
		}
		delta, err := provider.ParseIncremental(ctx, ref, cursor, budget)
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
		// P0-1: Refresh active/rotated team credential values AFTER capturing
		// the raw source snapshot (ParseIncremental) and immediately BEFORE
		// scrubbing/building turns and staging them. A concurrent managed
		// `launch` records custody before starting the child process, so any
		// credential written into the transcript bytes we just read is
		// guaranteed to be present in custody now. Fail closed on error.
		if err := e.refreshSecretsBeforeSource(); err != nil {
			return err
		}
		turns, marks, state, quarantined, err := buildTurnsWithWatermarks(ref, cursor, delta, e.scrubber)
		if err != nil {
			return err
		}
		session, err := mergeSession(cursor.Session, delta.Session, ref, e.scrubber)
		if err != nil {
			return err
		}
		next := SourceCursor{
			SourceID:         ref.SourceID,
			IncarnationState: state,
			RowDigests:       delta.RowDigests,
			Session:          session,
		}
		if next.RowDigests == nil {
			next.RowDigests = cursor.RowDigests
		}
		// Account for source bytes consumed in this page against the single
		// 64 MiB per-Sync poll budget.
		if delta.Rewritten {
			budget.Add(delta.NextOffset)
		} else if delta.NextOffset > cursor.CommittedOffset {
			budget.Add(delta.NextOffset - cursor.CommittedOffset)
		}
		budgetExhausted := delta.LocalBudgetStopped || delta.OversizedSingleLine || (budget.Started() && budget.Remaining() <= 0)
		if len(turns) > 0 {
			sourceForRange := func(firstIdx, lastIdx int) (BatchSource, error) {
				batchSession, err := sessionForTurnRange(cursor.Session, session, marks, firstIdx, lastIdx, len(turns), ref, e.scrubber)
				if err != nil {
					return BatchSource{}, err
				}
				src, err := batchSourceOf(ref, batchSession, state.IncarnationSeq, e.scrubber)
				if err != nil {
					return BatchSource{}, err
				}
				src.InstanceID = e.instanceID
				return src, nil
			}
			isolatedOversized := isIsolatedOversizedDelta(delta, marks)
			batches, err := encodeIngestBatchesAtomicWithSource(sourceForRange, state.IncarnationSeq, turns, marks)
			if err != nil {
				if isolatedOversized {
					// Rule 3 (P1-3): ONLY retire on encode error when EVERY
					// emitted draft in this delta is provably derived from the
					// isolated oversized single-line record itself (never an
					// older deferred fallback record flushed while scanning it).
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
					if delta.HasRetiredCont {
						if len(delta.RetiredContinuation) > 0 {
							skipNext.Continuation = append([]byte(nil), delta.RetiredContinuation...)
						} else {
							skipNext.Continuation = nil
						}
						skipNext.Deferred = cloneDeferred(delta.RetiredDeferred)
					}
					if saveErr := e.cursors.Save(ctx, skipNext, cursor.Revision, quarantined); saveErr != nil {
						return fmt.Errorf("save cursor after skipping oversized line: %w", saveErr)
					}
					// The skip and its receipts are durable now; replay them
					// from the store so a concurrent upload pass cannot hand
					// the same receipt to OnQuarantine again.
					e.replayQuarantineReceipts(ctx)
					if !delta.More || budgetExhausted {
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
			markOversizedBatchProvenance(delta, turns, marks, batches, watermarks)
			stage, err := e.stageOutbox(ctx, ref, authorization, cursor, next, batches, watermarks, isolatedOversized, delta.RetiredContinuation, delta.RetiredDeferred, delta.HasRetiredCont, quarantined)
			if err != nil {
				return err
			}
			// The page (cursor, batches, watermarks) and its quarantine receipts
			// are durably staged now; replay them from the store under the
			// shared delivery lock.
			e.replayQuarantineReceipts(ctx)
			if !uploadInline {
				// Decoupled discovery staged this source's batches cleanly;
				// wait for the independent upload loop to settle them before
				// reading the next page for this source.
				return nil
			}
			if err := e.drainOutboxLocked(ctx, stage, false); err != nil {
				return err
			}
			// P2-1: Stop at the 64 MiB local threshold (or isolated oversized
			// line) per Sync poll instead of looping 32x (~2 GiB) in one Sync.
			if !delta.More || budgetExhausted {
				return nil
			}
			continue
		}
		if cursorEquals(next, cursor) {
			return nil
		}
		if err := e.cursors.Save(ctx, next, cursor.Revision, quarantined); err != nil {
			return fmt.Errorf("save cursor: %w", err)
		}
		// The cursor and its quarantine receipts advanced durably; replay them
		// from the store under the shared delivery lock.
		e.replayQuarantineReceipts(ctx)
		if !delta.More || budgetExhausted {
			return nil
		}
	}
	return nil
}

// stageOutbox atomically reserves a stage for (sourceID, previous.Revision).
// A nil error means the page cursor, batches, watermarks, and the page's
// quarantine receipts are durably staged; uploading the stage is the caller's
// job.
func (e *Engine) stageOutbox(
	ctx context.Context,
	ref SourceRef,
	authorization Authorization,
	previous SourceCursor,
	next SourceCursor,
	batches []EncodedBatch,
	watermarks []BatchWatermark,
	oversizedSingleLine bool,
	retiredCont json.RawMessage,
	retiredDeferred []DeferredSegment,
	hasRetiredCont bool,
	receipts []QuarantineReceipt,
) (OutboxStage, error) {
	safeNative, err := normalizeNativeID(e.scrubber, ref.NativeSessionID)
	if err != nil {
		return OutboxStage{}, err
	}
	safeOwner, err := normalizeNativeID(e.scrubber, ref.OwnerSessionID)
	if err != nil {
		return OutboxStage{}, err
	}
	authRef := OutboxAuthRef{
		Kind:             ref.Kind,
		NativeSessionID:  safeNative,
		OwnerSessionID:   safeOwner,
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
		RetiredContinuation: append([]byte(nil), retiredCont...),
		RetiredDeferred:     cloneDeferred(retiredDeferred),
		HasRetiredCont:      hasRetiredCont,
	}
	if err := e.cursors.StageOutbox(ctx, stage, previous.Revision, receipts); err != nil {
		return OutboxStage{}, fmt.Errorf("stage outbox: %w", err)
	}
	return stage, nil
}

func (e *Engine) drainOutboxLocked(ctx context.Context, stage OutboxStage, clearBlockOnAck bool) error {
	for index := stage.Acked; index < len(stage.Batches); index++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		batchID := stage.Batches[index].BatchID
		priorUnresolved := stage.InFlightBatch != nil && stage.InFlightBatch.BatchID == batchID
		if ifs, ok := e.cursors.(OutboxInFlightStore); ok {
			marker := OutboxInFlight{
				BatchIndex: index,
				BatchID:    batchID,
				StartedAt:  time.Now().UTC().Format(time.RFC3339),
			}
			if merr := ifs.MarkOutboxInFlight(ctx, stage.SourceID, stage.StageID, marker); merr != nil {
				return fmt.Errorf("mark outbox in-flight %s: %w", batchID, merr)
			}
			stage.InFlightBatch = &marker
		}
		if err := e.uploader.Upload(ctx, stage.Batches[index]); err != nil {
			// Retain any prior ambiguous attempt marker across retries until
			// the batch outcome is durably resolved (an HTTP 5xx, transport,
			// or auth rejection on a retry does NOT prove a prior attempt did
			// not commit on Control!). On a first attempt, keep the marker ONLY
			// when the upload outcome is genuinely ambiguous (transport/ACK
			// uncertainty, 5xx server/proxy failure, or 401/403 auth failure);
			// clear on definitive non-ambiguous rejection.
			if !priorUnresolved && !isAmbiguousUploadOutcome(err) {
				e.clearInFlightMarker(ctx, &stage)
			}
			if IsTerminalReject(err) {
				// P1-3 (Rule 3): ONLY retire the stage cursor when this exact
				// rejected batch (and any remaining chunks in the stage) belong
				// strictly to the isolated oversized single-line record itself.
				// Never retire a batch containing an older deferred fallback
				// record or a normal multi-record delta; conversely, if a truly
				// isolated split oversized record fails terminally on any chunk
				// (including chunk 0), retire the entire oversized record while
				// preserving already-ACKed turn_seq coordinates.
				// P2-1: NEVER retire/discard when a prior upload attempt left an
				// unresolved in_flight_batch marker — a later edge/413 rejection
				// does not prove the earlier attempt failed, and retirement would
				// reconcile from stale Acked and drop an accepted batch.
				if !priorUnresolved && canRetireOversizedRejectedBatch(stage, index) {
					e.onError(fmt.Errorf("source %s: terminal upload rejection for oversized single-line batch %s: %w", stage.SourceID, batchID, err))
					skipCursor := retiredRejectedCursor(stage)
					if derr := e.cursors.DiscardOutbox(ctx, stage.SourceID, stage.StageID, &skipCursor); derr != nil {
						return fmt.Errorf("retire rejected outbox %s: %w", stage.SourceID, derr)
					}
					return nil
				}
				e.persistOutboxBlock(ctx, stage, batchID, err)
				return fmt.Errorf("upload %s: %w", batchID, err)
			}
			if !IsTransientUploadError(err) {
				e.persistOutboxBlock(ctx, stage, batchID, err)
			}
			return fmt.Errorf("upload %s: %w", batchID, err)
		}
		if clearBlockOnAck && stage.Blocked != nil {
			if bs, ok := e.cursors.(OutboxBlockStore); ok {
				if cerr := bs.ClearOutboxBlock(ctx, stage.SourceID, stage.StageID); cerr != nil {
					return fmt.Errorf("clear outbox block %s: %w", stage.SourceID, cerr)
				}
			}
			stage.Blocked = nil
			clearBlockOnAck = false
		}
		stage.Acked = index + 1
		if stage.Acked < len(stage.Batches) {
			// AdvanceOutbox atomically persists stage.Acked AND clears
			// in_flight_batch in one SQLite transaction.
			if err := e.cursors.AdvanceOutbox(ctx, stage.SourceID, stage.StageID, stage.Acked); err != nil {
				return fmt.Errorf("persist outbox progress: %w", err)
			}
			stage.InFlightBatch = nil
		}
	}
	// SettleOutbox atomically commits the staged cursor AND deletes the outbox
	// row (including in_flight_batch) in one SQLite transaction; if SettleOutbox
	// fails after Upload succeeded, in_flight_batch remains durably set on disk!
	if err := e.cursors.SettleOutbox(ctx, stage); err != nil {
		return fmt.Errorf("settle outbox: %w", err)
	}
	stage.InFlightBatch = nil
	return nil
}

// Run runs authoritative discovery/staging on e.rescanInterval and hints
// independently of HTTP egress so stalled or slow uploads never starve
// authoritative discovery across ticker periods.
func (e *Engine) Run(ctx context.Context) error {
	uploadWake := make(chan struct{}, 1)
	signalUpload := func() {
		select {
		case uploadWake <- struct{}{}:
		default:
		}
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		uploadTicker := time.NewTicker(e.rescanInterval)
		defer uploadTicker.Stop()
		for {
			if err := e.UploadPending(ctx); err != nil {
				if ctx.Err() != nil {
					return
				}
				e.onError(err)
			}
			select {
			case <-ctx.Done():
				return
			case <-uploadWake:
			case <-uploadTicker.C:
			}
		}
	}()
	defer wg.Wait()

	discoverPass := func() error {
		if err := e.DiscoverAndStage(ctx); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			e.onError(err)
		}
		signalUpload()
		return nil
	}

	if err := discoverPass(); err != nil {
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
			if err := discoverPass(); err != nil {
				return err
			}
		case _, ok := <-hints:
			if !ok {
				hints = nil
				continue
			}
			if err := discoverPass(); err != nil {
				return err
			}
		}
	}
}
