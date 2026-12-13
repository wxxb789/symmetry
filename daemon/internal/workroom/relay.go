package workroom

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/contracts"
	"github.com/wxxb789/symmetry/daemon/internal/oslock"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

// Sink receives applied relay frames. Implementations must be non-blocking.
type Sink interface {
	Reset(ctx context.Context, cutSeq, redactionVersion int64, active []Turn)
	Event(ctx context.Context, event Event)
	Tombstone(ctx context.Context, seq int64, redactedID string)
	Chunk(ctx context.Context, runID, turnID string, chunkSeq int64, text string)
	TurnStarted(ctx context.Context, runID, turnID string)
	ActiveTurns(ctx context.Context, active []Turn)
}

// IncarnationChunkSink is an optional Sink extension receiving producer incarnation
// and reset metadata on every accepted live token chunk (P2-03).
type IncarnationChunkSink interface {
	ChunkWithMeta(ctx context.Context, runID, turnID string, chunkSeq int64, text string, incarnation int64, reset bool)
}

// InvalidatedChunkSink is an optional Sink extension notified when Control emits an
// explicit post-settlement invalidation fence for a late chunk (P2-03).
type InvalidatedChunkSink interface {
	InvalidateTurnChunks(ctx context.Context, runID, turnID string, incarnation int64)
}

// TurnEndedSink is an optional Sink extension notified when Control announces a settled turn.
type TurnEndedSink interface {
	TurnEnded(ctx context.Context, runID, turnID string)
}

// CommandOwnershipChecker reports whether THIS process currently owns the live supervised
// session for `runID`. When set, commands targeting runs not owned by this process are
// ignored BEFORE touching SQLite or sending a premature `rejected` ACK (P1-01).
type CommandOwnershipChecker func(runID string) bool

// TurnAwareCursorStore extends CursorStore to persist and read back `applied_in_turn_id`
// so lost-ACK replays always forward the exact verified turn ID (P1-03).
type TurnAwareCursorStore interface {
	RecordCommandReceiptWithTurn(ctx context.Context, runID string, commandSeq int64, commandID, state, appliedTurnID string) (bool, error)
	CommandReceiptDetail(ctx context.Context, runID string, commandSeq int64, commandID string) (state, appliedTurnID string, found bool, err error)
}

// QuarantineStore persists durable `(workroom_id, event_seq)` redaction tombstones
// so quarantine invalidation survives disconnects, restarts, and crash recovery (P1-06).
type QuarantineStore interface {
	RecordQuarantineTombstone(ctx context.Context, workroomID string, eventSeq int64, redactedEventID string) error
	IsSequenceOrEventQuarantined(ctx context.Context, workroomID string, seq int64, eventID string) (bool, error)
	ListQuarantinedEventIDs(ctx context.Context, workroomID string) ([]string, error)
}

// AtomicQuarantineCursorStore persists quarantine tombstones and the workroom cursor
// atomically inside ONE SQLite transaction (P1-06).
type AtomicQuarantineCursorStore interface {
	SaveWorkroomCursorWithTombstones(ctx context.Context, workroomID string, afterSeq, redactionVersion int64, tombstones []state.QuarantineTombstone) error
}

// ErrTransportUncertain marks a steer/command delivery error where the request was written
// to the child's transport before EOF/pipe-loss occurred (so outcome MUST be classified as
// `unknown`, NEVER definite `rejected`) (P1-03).
var ErrTransportUncertain = errors.New("command outcome uncertain after transport write")

// CommandHandler executes one supervisory command.
type CommandHandler func(ctx context.Context, command Command) error

// CommandAcknowledger sends a durable command ack to control.
type CommandAcknowledger func(ctx context.Context, command Command) error

// CursorStore persists contiguous replay progress and command receipts.
type CursorStore interface {
	SaveWorkroomCursor(ctx context.Context, workroomID string, afterSeq, redactionVersion int64) error
	CommandReceiptMatches(ctx context.Context, runID string, commandSeq int64, commandID string) (bool, error)
	RecordCommandReceipt(ctx context.Context, runID string, commandSeq int64, commandID, state string) (bool, error)
}

// StatefulCursorStore is an optional extension providing exact command attempt states
// (`admitted` / `applied` / `rejected` / `unknown`) for crash-safe command execution (P1-07).
type StatefulCursorStore interface {
	CommandReceiptState(ctx context.Context, runID string, commandSeq int64, commandID string) (string, bool, error)
}

// AtomicCommandAdmitter is an optional extension implementing a single-winner SQLite CAS
// (`INSERT OR IGNORE`) so concurrent relays/workers can NEVER double-execute a command (P1-07).
type AtomicCommandAdmitter interface {
	AdmitCommandReceipt(ctx context.Context, runID string, commandSeq int64, commandID string) (won bool, existingState string, err error)
}

// OutcomeCommandAcknowledger sends a correlated ACK carrying the settled outcome.
type OutcomeCommandAcknowledger func(ctx context.Context, command Command, outcome string) error

// TurnOutcomeCommandAcknowledger sends a correlated ACK carrying both settled outcome
// and the daemon-verified `applied_in_turn_id` for native steer settlement (P1-03).
type TurnOutcomeCommandAcknowledger func(ctx context.Context, command Command, outcome, appliedTurnID string) error

// CommandResultHandler executes one supervisory command and returns the verified turn ID
// in which a native command (such as `steer`) was applied (P1-03).
type CommandResultHandler func(ctx context.Context, command Command) (appliedTurnID string, err error)

// StorePathProvider exposes the local SQLite database path so Relay can place
// kernel-owned advisory command execution locks beside it (P1-07).
type StorePathProvider interface {
	Path() string
}

// Relay enforces contiguous replay and monotonic streaming chunks.
type Relay struct {
	mu             sync.Mutex
	workroomID     string
	store          CursorStore
	sink           Sink
	onCommand      CommandHandler
	onCommandTurn  CommandResultHandler
	ownsRun        CommandOwnershipChecker
	ackCommand     CommandAcknowledger
	ackOutcome     OutcomeCommandAcknowledger
	ackTurnOutcome TurnOutcomeCommandAcknowledger
	onQuarantine   func(seq int64, redactedID string)
	verifyCommand  func(ctx context.Context, cmd Command) error
	cursor         int64
	redaction      int64
	active         map[string]Turn
	lastChunk      map[string]int64
	chunkInc       map[string]int64
	pending        map[int64]Event
	inFlightCmds   map[string]struct{}
	pendingTombs   []state.QuarantineTombstone
	commandTimeout time.Duration
	lockDir        string
}

// NewRelay builds a relay starting from the persisted cursor.
func NewRelay(workroomID string, store CursorStore, sink Sink) *Relay {
	lockDir := ""
	if provider, ok := store.(StorePathProvider); ok && provider.Path() != "" {
		lockDir = filepath.Dir(provider.Path())
	}
	return &Relay{
		workroomID:     workroomID,
		store:          store,
		sink:           sink,
		active:         map[string]Turn{},
		lastChunk:      map[string]int64{},
		chunkInc:       map[string]int64{},
		pending:        map[int64]Event{},
		inFlightCmds:   map[string]struct{}{},
		commandTimeout: 10 * time.Second,
		lockDir:        lockDir,
	}
}

// SetCommandHandler installs the command executor.
func (r *Relay) SetCommandHandler(handler CommandHandler) { r.onCommand = handler }

// SetCommandResultHandler installs a command executor returning verified turn proof (P1-03).
func (r *Relay) SetCommandResultHandler(handler CommandResultHandler) { r.onCommandTurn = handler }

// SetCommandOwnershipChecker restricts command admission to runs actually owned by this
// live process so idle/other relays never steal and reject another process's commands (P1-01).
func (r *Relay) SetCommandOwnershipChecker(fn CommandOwnershipChecker) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ownsRun = fn
}

// SetCommandAcknowledger installs the ack transport.
func (r *Relay) SetCommandAcknowledger(ack CommandAcknowledger) { r.ackCommand = ack }

// SetOutcomeCommandAcknowledger installs the correlated outcome ack transport.
func (r *Relay) SetOutcomeCommandAcknowledger(ack OutcomeCommandAcknowledger) { r.ackOutcome = ack }

// SetTurnOutcomeCommandAcknowledger installs the turn-bound correlated outcome ack transport (P1-03).
func (r *Relay) SetTurnOutcomeCommandAcknowledger(ack TurnOutcomeCommandAcknowledger) {
	r.ackTurnOutcome = ack
}

// SetQuarantineHook registers a callback invoked whenever a redaction/tombstone arrives
// so queued commands and materialized seed files are immediately evicted (P1-06).
func (r *Relay) SetQuarantineHook(fn func(seq int64, redactedID string)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.onQuarantine = fn
}

// SetCommandVerifier installs an authoritative pre-execution check invoked right before
// executing a dequeued command so stale pre-redaction commands are suppressed (P1-06).
func (r *Relay) SetCommandVerifier(fn func(ctx context.Context, cmd Command) error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.verifyCommand = fn
}

// HasGap reports whether any out-of-order event is waiting on a missing earlier sequence (P2-02).
func (r *Relay) HasGap() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.pending) > 0
}

// Cursor returns the last applied contiguous sequence.
func (r *Relay) Cursor() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cursor
}

// RedactionVersion returns the last applied redaction epoch.
func (r *Relay) RedactionVersion() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.redaction
}

// Restore seeds relay state from the durable cursor.
func (r *Relay) Restore(cursor, redactionVersion int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cursor = cursor
	r.redaction = redactionVersion
}

// ApplyJoin applies a snapshot or delta join response.
func (r *Relay) ApplyJoin(ctx context.Context, payload json.RawMessage) error {
	return r.applyAuthoritative(ctx, payload, false)
}

// ApplyPull applies an authoritative `pull_events` reply without ever regressing
// `cursor` or `redaction_version` if a newer live event was already processed (P1-06).
func (r *Relay) ApplyPull(ctx context.Context, payload json.RawMessage) error {
	return r.applyAuthoritative(ctx, payload, true)
}

func (r *Relay) applyAuthoritative(ctx context.Context, payload json.RawMessage, isPull bool) error {
	response, err := decodeJoin(payload)
	if err != nil {
		return err
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if response.Mode == "snapshot" {
		if isPull {
			// P1-06: Never allow an older in-flight pull snapshot to regress redaction_version
			// or cursor after a newer live event has already advanced them!
			if response.RedactionVersion < r.redaction {
				return nil
			}
			if response.RedactionVersion == r.redaction && response.CutSeq < r.cursor {
				return nil
			}
		}
		r.cursor = response.CutSeq
		r.redaction = response.RedactionVersion
		r.pending = map[int64]Event{}
		r.active = turnSet(response.ActiveTurns)
		r.lastChunk = map[string]int64{}
		r.chunkInc = map[string]int64{}

		if r.sink != nil {
			r.sink.Reset(ctx, response.CutSeq, response.RedactionVersion, response.ActiveTurns)
			if response.Snapshot != nil {
				for _, wire := range response.Snapshot.RecentEvents {
					r.emitEvent(ctx, wire.toEvent())
				}
			}
		}
		return r.persist(ctx)
	}

	if isPull && response.RedactionVersion < r.redaction {
		// Ignore stale pull delta from an older redaction epoch.
		return nil
	}
	if isPull && response.RedactionVersion == r.redaction && response.CutSeq < r.cursor {
		// P1-06: Never let a same-version stale pull delta overwrite `r.active` or
		// regress cursor after newer live terminal events already advanced it!
		return nil
	}
	if response.RedactionVersion > r.redaction || !isPull {
		r.redaction = response.RedactionVersion
	}
	r.active = turnSet(response.ActiveTurns)
	r.pruneInactiveChunkMarksLocked()
	if r.sink != nil {
		r.sink.ActiveTurns(ctx, response.ActiveTurns)
	}

	for _, wire := range response.Events {
		if err := r.applyLocked(ctx, wire.toEvent()); err != nil {
			return err
		}
	}

	// Verify delta contiguity reached cut_seq before advancing the durable cursor (P2-02).
	if len(r.pending) > 0 || r.cursor < response.CutSeq {
		return ErrGap
	}

	return r.persist(ctx)
}

// ApplyRoomEvent applies one live `room:event` payload. Phoenix `WorkroomChannel.handle_out/3`
// pushes the event map directly (`room:event` payload IS the event); scan raw wire JSON
// BEFORE any unmarshal or optional `{ "event": ... }` unwrap (P1-02, P2-06).
func (r *Relay) ApplyRoomEvent(ctx context.Context, payload json.RawMessage) error {
	if err := contracts.ScanWireJSON(payload); err != nil {
		return fmt.Errorf("scan room event envelope: %w", err)
	}
	rawEvent := payload
	var envelope struct {
		Event json.RawMessage `json:"event"`
	}
	if err := json.Unmarshal(payload, &envelope); err == nil && len(envelope.Event) > 0 {
		rawEvent = envelope.Event
	}
	event, err := decodeEvent(rawEvent)
	if err != nil {
		return err
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if err := r.applyLocked(ctx, event); err != nil {
		return err
	}
	return r.persist(ctx)
}

// ApplyChunk applies one live token delta.
func (r *Relay) ApplyChunk(ctx context.Context, payload json.RawMessage) error {
	runID, turnID, chunkSeq, text, incarnation, reset, invalidated, err := decodeChunk(payload)
	if err != nil {
		return err
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	key := runID + ":" + turnID
	if invalidated {
		// P2-03: Check producer incarnation BEFORE applying invalidation so a stale
		// invalidation frame from a superseded incarnation NEVER clears a newer stream!
		lastInc := r.chunkInc[key]
		if incarnation > 0 && lastInc > 0 && incarnation < lastInc {
			return nil
		}
		delete(r.active, key)
		delete(r.lastChunk, key)
		delete(r.chunkInc, key)
		if invSink, ok := r.sink.(InvalidatedChunkSink); ok {
			invSink.InvalidateTurnChunks(ctx, runID, turnID, incarnation)
		}
		return nil
	}
	if _, ok := r.active[key]; !ok {
		return ErrInactiveTurn
	}
	last := r.lastChunk[key]
	lastInc := r.chunkInc[key]

	// P2-03: Check incarnation BEFORE honoring `reset: true` so a stale or duplicate
	// reset frame with `incarnation <= currentIncarnation` NEVER resets the watermark!
	if incarnation > 0 && lastInc > 0 && incarnation < lastInc {
		return nil
	}
	if reset {
		if lastInc > 0 && incarnation <= lastInc {
			// Stale or duplicate reset frame for the current/older incarnation: ignore!
			return nil
		}
		if chunkSeq != 1 {
			return ErrChunkGap
		}
		last = 0
		if incarnation > 0 {
			r.chunkInc[key] = incarnation
		}
	} else if incarnation > 0 && lastInc > 0 && incarnation > lastInc {
		if chunkSeq != 1 {
			return ErrChunkGap
		}
		last = 0
		r.chunkInc[key] = incarnation
	} else if incarnation > 0 && lastInc == 0 {
		r.chunkInc[key] = incarnation
	}

	if chunkSeq <= last {
		return nil
	}
	if last != 0 && chunkSeq != last+1 {
		return ErrChunkGap
	}
	r.lastChunk[key] = chunkSeq
	if r.sink != nil {
		if metaSink, ok := r.sink.(IncarnationChunkSink); ok {
			metaSink.ChunkWithMeta(ctx, runID, turnID, chunkSeq, text, r.chunkInc[key], reset)
		} else {
			r.sink.Chunk(ctx, runID, turnID, chunkSeq, text)
		}
	}
	return nil
}

// TurnStarted admits one fenced turn announcement.
func (r *Relay) TurnStarted(ctx context.Context, payload json.RawMessage) error {
	started, err := decodeTurnStarted(payload)
	if err != nil {
		return err
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	key := started.RunID + ":" + started.TurnID
	if _, exists := r.active[key]; !exists {
		r.active[key] = started
		r.lastChunk[key] = 0
		r.chunkInc[key] = 0
	}
	if r.sink != nil {
		r.sink.TurnStarted(ctx, started.RunID, started.TurnID)
	}
	return nil
}

// TurnEnded clears one settled turn from the active set so a silent `NO_REPLY`
// completion is observable immediately instead of after the next heartbeat pull.
func (r *Relay) TurnEnded(ctx context.Context, payload json.RawMessage) error {
	ended, err := decodeTurnEnded(payload)
	if err != nil {
		return err
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	key := ended.RunID + ":" + ended.TurnID
	delete(r.active, key)
	delete(r.lastChunk, key)
	delete(r.chunkInc, key)
	if sink, ok := r.sink.(TurnEndedSink); ok {
		sink.TurnEnded(ctx, ended.RunID, ended.TurnID)
	}
	return nil
}

// ApplyCommand executes and acknowledges one supervisory command crash-safely (P1-07).
// Before running any side effect, the attempt is durably recorded as `admitted`.
// On crash/restart or timeout, an `admitted` or `unknown` command is never blindly
// re-executed; its outcome is reconciled as `unknown` so Control holds `steer_unknown`
// rather than double-applying a side effect. When a concurrent caller loses the CAS
// while a live in-process winner is still executing, the loser NEVER overwrites the
// winner's `admitted` row to `unknown`.
func (r *Relay) ApplyCommand(ctx context.Context, payload json.RawMessage) error {
	command, err := decodeCommand(payload)
	if err != nil {
		return err
	}

	// P1-03: Separate read-only historical terminal receipt replay (allowed even after the
	// child exited or relay restarted so lost ACKs always replay persisted `applied_in_turn_id`!)
	// from live execution authorization (which requires the owning live process!).
	if turnStore, ok := r.store.(TurnAwareCursorStore); ok {
		storedState, storedTurn, found, dErr := turnStore.CommandReceiptDetail(ctx, command.RunID, command.CommandSeq, command.ID)
		if dErr != nil {
			return fmt.Errorf("lookup historical command receipt: %w", dErr)
		}
		if found && (storedState == "applied" || storedState == "rejected" || storedState == "unknown") {
			return r.sendAck(ctx, command, storedState, storedTurn)
		}
	} else if stateful, ok := r.store.(StatefulCursorStore); ok {
		storedState, found, dErr := stateful.CommandReceiptState(ctx, command.RunID, command.CommandSeq, command.ID)
		if dErr != nil {
			return fmt.Errorf("lookup historical command receipt: %w", dErr)
		}
		if found && (storedState == "applied" || storedState == "rejected" || storedState == "unknown") {
			return r.sendAck(ctx, command, storedState, "")
		}
	}

	// P1-01: Check local live-process ownership BEFORE acquiring the SQLite command row
	// or ACKing Control so an idle relay, concurrent readonly turn, or switch preflight
	// relay NEVER steals and rejects another live process's abort/steer/approve_tool!
	r.mu.Lock()
	ownsRun := r.ownsRun
	r.mu.Unlock()
	if ownsRun != nil && !ownsRun(command.RunID) {
		return nil
	}

	// P1-06: Reject any dequeued command whose covered_room_seq or payload references a
	// durably persisted quarantine tombstone before executing or admitting it, and FAIL CLOSED
	// on ANY SQLite tombstone lookup error!
	if qStore, ok := r.store.(QuarantineStore); ok {
		if command.CoveredSeq != nil && *command.CoveredSeq > 0 {
			quarantined, qErr := qStore.IsSequenceOrEventQuarantined(ctx, r.workroomID, *command.CoveredSeq, "")
			if qErr != nil {
				return fmt.Errorf("check quarantine tombstone for command %s: %w", command.ID, qErr)
			}
			if quarantined {
				return nil
			}
		}
		if len(command.Payload) > 0 {
			ids, qErr := qStore.ListQuarantinedEventIDs(ctx, r.workroomID)
			if qErr != nil {
				return fmt.Errorf("list quarantine tombstones for command %s: %w", command.ID, qErr)
			}
			rawPayload := string(command.Payload)
			for _, id := range ids {
				if id != "" && strings.Contains(rawPayload, id) {
					return nil
				}
			}
		}
	}

	cmdKey := command.RunID + ":" + fmt.Sprintf("%d", command.CommandSeq) + ":" + command.ID

	// P1-07: Acquire an OS-kernel-managed exclusive advisory lock BEFORE checking or
	// mutating SQLite so a second Relay (even in another process!) observing an `admitted`
	// row knows with 100% kernel certainty whether a live winner is actively executing
	// (skip/defer without sending a false `unknown` crash ACK!) vs a genuinely crashed
	// owner whose OS lock was automatically released by the kernel!
	var osLock *oslock.Lock
	if r.lockDir != "" {
		lock, lockErr := oslock.Acquire(oslock.KeyPath(r.lockDir, "command-exec-locks", cmdKey), oslock.NonBlocking)
		if errors.Is(lockErr, oslock.ErrHeld) {
			return nil
		}
		if lockErr != nil {
			return fmt.Errorf("acquire command execution OS lock: %w", lockErr)
		}
		osLock = lock
		defer osLock.Release()
	} else {
		r.mu.Lock()
		_, liveInFlight := r.inFlightCmds[cmdKey]
		if liveInFlight {
			r.mu.Unlock()
			return nil
		}
		r.inFlightCmds[cmdKey] = struct{}{}
		r.mu.Unlock()
		defer func() {
			r.mu.Lock()
			delete(r.inFlightCmds, cmdKey)
			r.mu.Unlock()
		}()
	}

	// P1-07: Prefer atomic single-winner CAS (`INSERT OR IGNORE`) when supported by the store.
	if admitter, ok := r.store.(AtomicCommandAdmitter); ok {
		won, existingState, err := admitter.AdmitCommandReceipt(ctx, command.RunID, command.CommandSeq, command.ID)
		if err != nil {
			return err
		}
		if !won {
			if existingState == "admitted" {
				// We hold the exclusive OS lock for cmdKey, so no live executor exists anywhere
				// on this host: the previous winner genuinely crashed mid-command!
				_, _ = r.store.RecordCommandReceipt(ctx, command.RunID, command.CommandSeq, command.ID, "unknown")
				return r.sendAck(ctx, command, "unknown", "")
			}
			// P1-03: Replay the persisted `applied_in_turn_id` verbatim on lost-ACK reconnect!
			replayedTurnID := ""
			if turnStore, ok := r.store.(TurnAwareCursorStore); ok {
				if _, storedTurn, found, dErr := turnStore.CommandReceiptDetail(ctx, command.RunID, command.CommandSeq, command.ID); dErr == nil && found {
					replayedTurnID = storedTurn
				}
			}
			return r.sendAck(ctx, command, existingState, replayedTurnID)
		}
	} else if stateful, ok := r.store.(StatefulCursorStore); ok {
		var state, replayedTurnID string
		var found bool
		if turnStore, ok := r.store.(TurnAwareCursorStore); ok {
			state, replayedTurnID, found, err = turnStore.CommandReceiptDetail(ctx, command.RunID, command.CommandSeq, command.ID)
			if err != nil {
				return err
			}
		} else {
			state, found, err = stateful.CommandReceiptState(ctx, command.RunID, command.CommandSeq, command.ID)
			if err != nil {
				return err
			}
		}
		if found {
			if state == "admitted" {
				_, _ = r.store.RecordCommandReceipt(ctx, command.RunID, command.CommandSeq, command.ID, "unknown")
				return r.sendAck(ctx, command, "unknown", "")
			}
			return r.sendAck(ctx, command, state, replayedTurnID)
		}
		if _, err := r.store.RecordCommandReceipt(ctx, command.RunID, command.CommandSeq, command.ID, "admitted"); err != nil {
			return err
		}
	} else {
		matched, err := r.store.CommandReceiptMatches(ctx, command.RunID, command.CommandSeq, command.ID)
		if err != nil {
			return err
		}
		if matched {
			return r.sendAck(ctx, command, "applied", "")
		}
		if _, err := r.store.RecordCommandReceipt(ctx, command.RunID, command.CommandSeq, command.ID, "admitted"); err != nil {
			return err
		}
	}

	if r.onCommandTurn == nil && r.onCommand == nil {
		return errors.New("no command handler installed")
	}

	r.mu.Lock()
	verifyCmd := r.verifyCommand
	r.mu.Unlock()
	if verifyCmd != nil {
		if vErr := verifyCmd(ctx, command); vErr != nil {
			_, _ = r.store.RecordCommandReceipt(ctx, command.RunID, command.CommandSeq, command.ID, "rejected")
			_ = r.sendAck(ctx, command, "rejected", "")
			return nil
		}
	}

	commandCtx, cancel := context.WithTimeout(ctx, r.commandTimeout)
	defer cancel()
	var appliedTurnID string
	var execErr error
	if r.onCommandTurn != nil {
		appliedTurnID, execErr = r.onCommandTurn(commandCtx, command)
	} else {
		execErr = r.onCommand(commandCtx, command)
	}
	if execErr != nil {
		if errors.Is(execErr, context.DeadlineExceeded) ||
			errors.Is(commandCtx.Err(), context.DeadlineExceeded) ||
			errors.Is(execErr, ErrTransportUncertain) {
			// P1-03: Timeout OR stream EOF/transport loss after writing the steer does NOT prove
			// non-application: classify as `unknown` instead of definite `rejected`!
			_, _ = r.store.RecordCommandReceipt(ctx, command.RunID, command.CommandSeq, command.ID, "unknown")
			_ = r.sendAck(ctx, command, "unknown", "")
			return fmt.Errorf("execute command %s (outcome unknown): %w", command.ID, execErr)
		}
		_, _ = r.store.RecordCommandReceipt(ctx, command.RunID, command.CommandSeq, command.ID, "rejected")
		_ = r.sendAck(ctx, command, "rejected", "")
		return fmt.Errorf("execute command %s: %w", command.ID, execErr)
	}

	if turnStore, ok := r.store.(TurnAwareCursorStore); ok {
		if _, err := turnStore.RecordCommandReceiptWithTurn(ctx, command.RunID, command.CommandSeq, command.ID, "applied", appliedTurnID); err != nil {
			return err
		}
	} else if _, err := r.store.RecordCommandReceipt(ctx, command.RunID, command.CommandSeq, command.ID, "applied"); err != nil {
		return err
	}
	return r.sendAck(ctx, command, "applied", appliedTurnID)
}

func (r *Relay) sendAck(ctx context.Context, command Command, outcome, appliedTurnID string) error {
	if r.ackTurnOutcome != nil {
		return r.ackTurnOutcome(ctx, command, outcome, appliedTurnID)
	}
	if r.ackOutcome != nil {
		return r.ackOutcome(ctx, command, outcome)
	}
	if r.ackCommand != nil {
		return r.ackCommand(ctx, command)
	}
	return nil
}

func (r *Relay) applyLocked(ctx context.Context, event Event) error {
	if event.Seq <= r.cursor {
		return nil
	}

	if event.Seq == r.cursor+1 {
		r.emitEvent(ctx, event)
		r.cursor = event.Seq
		for {
			next, ok := r.pending[r.cursor+1]
			if !ok {
				break
			}
			delete(r.pending, r.cursor+1)
			r.emitEvent(ctx, next)
			r.cursor = next.Seq
		}
		return nil
	}

	if len(r.pending) >= 64 {
		return ErrGap
	}
	r.pending[event.Seq] = event
	return nil
}

func (r *Relay) emitEvent(ctx context.Context, event Event) {
	// Live redaction_applied advances the durable redaction epoch and evicts the target
	// payload from the sink via Tombstone (P1-06).
	if event.Kind == "redaction_applied" && len(event.Payload) > 0 {
		var redaction struct {
			TargetEventID    string `json:"target_event_id"`
			TargetSeq        int64  `json:"target_seq"`
			RedactionVersion int64  `json:"redaction_version"`
		}
		if err := json.Unmarshal(event.Payload, &redaction); err == nil {
			if redaction.RedactionVersion > r.redaction {
				r.redaction = redaction.RedactionVersion
			}
			if redaction.TargetSeq > 0 {
				r.pendingTombs = append(r.pendingTombs, state.QuarantineTombstone{
					EventSeq:        redaction.TargetSeq,
					RedactedEventID: redaction.TargetEventID,
				})
			}
			if r.sink != nil && redaction.TargetSeq > 0 && redaction.TargetEventID != "" {
				r.sink.Tombstone(ctx, redaction.TargetSeq, redaction.TargetEventID)
			}
			if r.onQuarantine != nil && redaction.TargetSeq > 0 {
				r.onQuarantine(redaction.TargetSeq, redaction.TargetEventID)
			}
		}
	}

	// Finalize active turn and chunk state on durable settlement events (P2-03).
	if (event.Kind == "message" || event.Kind == "held_draft" || event.Kind == "system_notice") &&
		event.SourceRunID != "" && event.SourceTurn != "" {
		key := event.SourceRunID + ":" + event.SourceTurn
		delete(r.active, key)
		delete(r.lastChunk, key)
		delete(r.chunkInc, key)
	}

	if r.sink == nil {
		return
	}
	if event.Kind == "quarantined_tombstone" {
		if event.Seq > 0 {
			r.pendingTombs = append(r.pendingTombs, state.QuarantineTombstone{
				EventSeq:        event.Seq,
				RedactedEventID: event.Redacted,
			})
		}
		r.sink.Tombstone(ctx, event.Seq, event.Redacted)
		if r.onQuarantine != nil {
			r.onQuarantine(event.Seq, event.Redacted)
		}
		return
	}
	r.sink.Event(ctx, event)
}

func (r *Relay) pruneInactiveChunkMarksLocked() {
	for key := range r.lastChunk {
		if _, ok := r.active[key]; !ok {
			delete(r.lastChunk, key)
			delete(r.chunkInc, key)
		}
	}
}

func (r *Relay) persist(ctx context.Context) error {
	if r.store == nil {
		r.pendingTombs = nil
		return nil
	}
	// P1-06: Persist tombstones and cursor/redaction_version atomically in ONE SQLite
	// transaction (never discarding SQLite write errors!).
	if len(r.pendingTombs) > 0 {
		if atomicStore, ok := r.store.(AtomicQuarantineCursorStore); ok {
			if err := atomicStore.SaveWorkroomCursorWithTombstones(ctx, r.workroomID, r.cursor, r.redaction, r.pendingTombs); err != nil {
				return err
			}
			r.pendingTombs = nil
			return nil
		}
		if qStore, ok := r.store.(QuarantineStore); ok {
			for _, tb := range r.pendingTombs {
				if err := qStore.RecordQuarantineTombstone(ctx, r.workroomID, tb.EventSeq, tb.RedactedEventID); err != nil {
					return err
				}
			}
		}
		r.pendingTombs = nil
	}
	return r.store.SaveWorkroomCursor(ctx, r.workroomID, r.cursor, r.redaction)
}

func turnSet(turns []Turn) map[string]Turn {
	set := make(map[string]Turn, len(turns))
	for _, turn := range turns {
		set[turn.RunID+":"+turn.TurnID] = turn
	}
	return set
}

// ActiveTurns returns the authoritative active set sorted by identity.
func (r *Relay) ActiveTurns() []Turn {
	r.mu.Lock()
	defer r.mu.Unlock()
	turns := make([]Turn, 0, len(r.active))
	for _, turn := range r.active {
		turns = append(turns, turn)
	}
	sort.Slice(turns, func(i, j int) bool {
		if turns[i].RunID == turns[j].RunID {
			return turns[i].TurnID < turns[j].TurnID
		}
		return turns[i].RunID < turns[j].RunID
	})
	return turns
}
