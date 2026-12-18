package workroom

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/contracts"
	"github.com/wxxb789/symmetry/daemon/internal/inproc"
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

// ErrTransportUncertain marks a steer/command delivery error where the request was written
// to the child's transport before EOF/pipe-loss occurred (so outcome MUST be classified as
// `unknown`, NEVER definite `rejected`) (P1-03).
var ErrTransportUncertain = errors.New("command outcome uncertain after transport write")

// CommandHandler executes one supervisory command.
type CommandHandler func(ctx context.Context, command Command) error

// CommandAcknowledger sends a durable command ack to control.
type CommandAcknowledger func(ctx context.Context, command Command) error

// OutcomeCommandAcknowledger sends a correlated ACK carrying the settled outcome.
type OutcomeCommandAcknowledger func(ctx context.Context, command Command, outcome string) error

// TurnOutcomeCommandAcknowledger sends a correlated ACK carrying both settled outcome
// and the daemon-verified turn ID for abort/approve_tool settlement (P1-03).
type TurnOutcomeCommandAcknowledger func(ctx context.Context, command Command, outcome, turnID string) error

// CommandResultHandler executes one supervisory command and returns the verified turn ID
// in which a native command (such as `steer`) was applied (P1-03).
type CommandResultHandler func(ctx context.Context, command Command) (turnID string, err error)

// Steer settlement outcomes settled only through the idempotent HTTP steer endpoints.
const (
	SteerOutcomeApplied    = "applied"
	SteerOutcomeNotApplied = "not_applied_proven"
	SteerOutcomeUnknown    = "unknown"
)

// SteerSettlement carries the exact fenced identity required to settle one steer command.
type SteerSettlement struct {
	RunID          string
	CommandID      string
	CommandSeq     int64
	TurnID         string
	CoveredRoomSeq int64
	ClaimID        string
	Generation     int64
	RuntimeEpoch   int64
}

// SteerSettleFunc settles one steer outcome over Control's HTTP steer endpoints.
type SteerSettleFunc func(ctx context.Context, outcome string, settlement SteerSettlement) error

// Store is the complete durable surface one Relay requires. The resident
// daemon is the only writer of local state, so every capability is mandatory
// and no optional-interface fallback exists.
type Store interface {
	SaveWorkroomCursor(ctx context.Context, workroomID string, afterSeq, redactionVersion int64) error
	SaveWorkroomCursorWithTombstones(ctx context.Context, workroomID string, afterSeq, redactionVersion int64, tombstones []state.QuarantineTombstone) error
	AdmitCommandReceipt(ctx context.Context, runID string, commandSeq int64, commandID string) (won bool, existingState string, err error)
	RecordCommandReceipt(ctx context.Context, runID string, commandSeq int64, commandID, state string) (bool, error)
	RecordCommandReceiptWithTurn(ctx context.Context, runID string, commandSeq int64, commandID, state, appliedTurnID string) (bool, error)
	CommandReceiptDetail(ctx context.Context, runID string, commandSeq int64, commandID string) (state, appliedTurnID string, found bool, err error)
	IsSequenceOrEventQuarantined(ctx context.Context, workroomID string, seq int64, eventID string) (bool, error)
	ListQuarantinedEventIDs(ctx context.Context, workroomID string) ([]string, error)
}

// FencedCommandStore is an optional extension implemented by *state.Store that persists the
// authoritative RunFence atomically at command admission time before any side effect runs.
type FencedCommandStore interface {
	AdmitCommandReceiptWithFence(ctx context.Context, runID string, commandSeq int64, commandID, claimID string, generation, runtimeEpoch int64) (won bool, existingState string, err error)
}

// FencedCommandReceiptReader is an optional extension implemented by *state.Store that
// reads the exact fence persisted for one command receipt row.
type FencedCommandReceiptReader interface {
	CommandReceiptFenceFor(ctx context.Context, runID string, commandSeq int64, commandID string) (claimID string, generation, runtimeEpoch int64, ok bool)
}

// commandExecGuard serializes one command attempt across every relay in this
// process. Holding it proves no live in-process executor owns the attempt.
var commandExecGuard = inproc.NewGuard()

// Relay enforces contiguous replay and monotonic streaming chunks.
type Relay struct {
	mu             sync.Mutex
	workroomID     string
	store          Store
	sink           Sink
	onCommand      CommandHandler
	onCommandTurn  CommandResultHandler
	ownsRun        CommandOwnershipChecker
	runFence       func(runID string) (claimID string, generation int64, runtimeEpoch int64, ok bool)
	ackCommand     CommandAcknowledger
	ackOutcome     OutcomeCommandAcknowledger
	ackTurnOutcome TurnOutcomeCommandAcknowledger
	settleSteer    SteerSettleFunc
	onQuarantine   func(seq int64, redactedID string)
	verifyCommand  func(ctx context.Context, cmd Command) error
	cursor         int64
	redaction      int64
	active         map[string]Turn
	lastChunk      map[string]int64
	chunkInc       map[string]int64
	pending        map[int64]Event
	pendingTombs   []state.QuarantineTombstone
	commandTimeout time.Duration
}

// NewRelay builds a relay starting from the persisted cursor.
func NewRelay(workroomID string, store Store, sink Sink) *Relay {
	return &Relay{
		workroomID:     workroomID,
		store:          store,
		sink:           sink,
		active:         map[string]Turn{},
		lastChunk:      map[string]int64{},
		chunkInc:       map[string]int64{},
		pending:        map[int64]Event{},
		commandTimeout: 10 * time.Second,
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

// SetRunFenceLookup provides the owning run's fence so Relay persists it atomically with command admission.
func (r *Relay) SetRunFenceLookup(fn func(runID string) (claimID string, generation int64, runtimeEpoch int64, ok bool)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.runFence = fn
}

// SetCommandAcknowledger installs the ack transport.
func (r *Relay) SetCommandAcknowledger(ack CommandAcknowledger) { r.ackCommand = ack }

// SetOutcomeCommandAcknowledger installs the correlated outcome ack transport.
func (r *Relay) SetOutcomeCommandAcknowledger(ack OutcomeCommandAcknowledger) { r.ackOutcome = ack }

// SetTurnOutcomeCommandAcknowledger installs the turn-bound correlated outcome ack transport (P1-03).
func (r *Relay) SetTurnOutcomeCommandAcknowledger(ack TurnOutcomeCommandAcknowledger) {
	r.ackTurnOutcome = ack
}

// SetSteerSettler installs the HTTP steer settlement transport.
func (r *Relay) SetSteerSettler(fn SteerSettleFunc) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.settleSteer = fn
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
			if response.RedactionVersion == r.redaction && response.RoomSeq < r.cursor {
				return nil
			}
		}
		r.cursor = response.RoomSeq
		r.redaction = response.RedactionVersion
		r.pending = map[int64]Event{}
		r.active = turnSet(response.ActiveTurns)
		r.lastChunk = map[string]int64{}
		r.chunkInc = map[string]int64{}

		if r.sink != nil {
			r.sink.Reset(ctx, response.RoomSeq, response.RedactionVersion, response.ActiveTurns)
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
	if isPull && response.RedactionVersion == r.redaction && response.RoomSeq < r.cursor {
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

	// Verify delta contiguity reached room_seq before advancing the durable cursor (P2-02).
	if len(r.pending) > 0 || r.cursor < response.RoomSeq {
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
//
// `run:command_ack` is the channel delivery acknowledgement for every command kind; only
// abort/approve_tool carry an outcome there. Steer outcomes settle exclusively through
// Control's idempotent HTTP steer endpoints.
func (r *Relay) ApplyCommand(ctx context.Context, payload json.RawMessage) error {
	command, err := decodeCommand(payload)
	if err != nil {
		return err
	}
	if command.Kind == "steer" {
		return r.applySteerCommand(ctx, command)
	}
	return r.applySettledCommand(ctx, command)
}

func (r *Relay) applySettledCommand(ctx context.Context, command Command) error {
	// P1-03: Read-only historical terminal receipt replay (allowed even after the child
	// exited or relay restarted so lost ACKs always replay the persisted turn proof).
	storedState, storedTurn, found, dErr := r.store.CommandReceiptDetail(ctx, command.RunID, command.CommandSeq, command.ID)
	if dErr != nil {
		return fmt.Errorf("lookup historical command receipt: %w", dErr)
	}
	if found && isTerminalReceiptState(storedState) {
		return r.sendSettlementAck(ctx, command, storedState, storedTurn)
	}

	// P1-01: Check local live-process ownership BEFORE acquiring the SQLite command row
	// or ACKing Control so an idle relay, concurrent readonly turn, or switch preflight
	// relay NEVER steals and rejects another live process's abort/steer/approve_tool!
	if ownsRun := r.ownsRunChecker(); ownsRun != nil && !ownsRun(command.RunID) {
		return nil
	}

	quarantined, qErr := r.commandQuarantined(ctx, command)
	if qErr != nil {
		return qErr
	}
	if quarantined {
		return nil
	}

	cmdKey := command.RunID + ":" + fmt.Sprintf("%d", command.CommandSeq) + ":" + command.ID

	// P1-07: Claim the process-wide in-flight guard BEFORE checking or mutating
	// SQLite. A live winner in this process makes the loser skip silently; an
	// `admitted` row with no live holder proves the previous executor crashed.
	release, claimed := commandExecGuard.TryAcquire(cmdKey)
	if !claimed {
		return nil
	}
	defer release()

	won, existingState, err := r.admitCommandReceipt(ctx, command)
	if err != nil {
		return err
	}
	if !won {
		if existingState == "admitted" {
			// We hold the exclusive in-process guard for cmdKey, so no live executor
			// exists in this process: the previous winner crashed mid-command.
			if _, recErr := r.store.RecordCommandReceipt(ctx, command.RunID, command.CommandSeq, command.ID, "unknown"); recErr != nil {
				return recErr
			}
			return r.sendSettlementAck(ctx, command, "unknown", "")
		}
		replayedTurnID := ""
		if _, stored, found, dErr := r.store.CommandReceiptDetail(ctx, command.RunID, command.CommandSeq, command.ID); dErr == nil && found {
			replayedTurnID = stored
		}
		return r.sendSettlementAck(ctx, command, existingState, replayedTurnID)
	}

	if r.onCommandTurn == nil && r.onCommand == nil {
		return errors.New("no command handler installed")
	}

	r.mu.Lock()
	verifyCmd := r.verifyCommand
	r.mu.Unlock()
	if verifyCmd != nil {
		if vErr := verifyCmd(ctx, command); vErr != nil {
			if _, recErr := r.store.RecordCommandReceipt(ctx, command.RunID, command.CommandSeq, command.ID, "rejected"); recErr != nil {
				return recErr
			}
			_ = r.sendSettlementAck(ctx, command, "rejected", "")
			return nil
		}
	}

	commandCtx, cancel := context.WithTimeout(ctx, r.commandTimeout)
	defer cancel()
	turnID, execErr := r.executeCommand(commandCtx, command)
	if execErr != nil {
		if isUnknownCommandOutcome(execErr, commandCtx) {
			// P1-03: Timeout OR stream EOF/transport loss after writing does NOT prove
			// non-application: classify as `unknown` instead of definite `rejected`!
			if _, recErr := r.store.RecordCommandReceipt(ctx, command.RunID, command.CommandSeq, command.ID, "unknown"); recErr != nil {
				return recErr
			}
			_ = r.sendSettlementAck(ctx, command, "unknown", "")
			return fmt.Errorf("execute command %s (outcome unknown): %w", command.ID, execErr)
		}
		if _, recErr := r.store.RecordCommandReceipt(ctx, command.RunID, command.CommandSeq, command.ID, "rejected"); recErr != nil {
			return recErr
		}
		_ = r.sendSettlementAck(ctx, command, "rejected", "")
		return fmt.Errorf("execute command %s: %w", command.ID, execErr)
	}

	if _, err := r.store.RecordCommandReceiptWithTurn(ctx, command.RunID, command.CommandSeq, command.ID, "applied", turnID); err != nil {
		return err
	}
	return r.sendSettlementAck(ctx, command, "applied", turnID)
}

func (r *Relay) applySteerCommand(ctx context.Context, command Command) error {
	storedState, storedTurn, found, dErr := r.store.CommandReceiptDetail(ctx, command.RunID, command.CommandSeq, command.ID)
	if dErr != nil {
		return fmt.Errorf("lookup historical steer receipt: %w", dErr)
	}
	if found && isTerminalReceiptState(storedState) {
		return r.replaySteerSettlement(ctx, command, storedState, storedTurn)
	}

	if ownsRun := r.ownsRunChecker(); ownsRun != nil && !ownsRun(command.RunID) {
		return nil
	}

	quarantined, qErr := r.commandQuarantined(ctx, command)
	if qErr != nil {
		return qErr
	}
	if quarantined {
		return nil
	}

	cmdKey := command.RunID + ":" + fmt.Sprintf("%d", command.CommandSeq) + ":" + command.ID
	release, claimed := commandExecGuard.TryAcquire(cmdKey)
	if !claimed {
		return nil
	}
	defer release()

	won, existingState, err := r.admitCommandReceipt(ctx, command)
	if err != nil {
		return err
	}
	if !won {
		if existingState == "admitted" {
			// Crash-reconciled: the previous executor died after recording `admitted`.
			targetTurn := steerTargetTurnID(command)
			if _, recErr := r.store.RecordCommandReceiptWithTurn(ctx, command.RunID, command.CommandSeq, command.ID, "unknown", targetTurn); recErr != nil {
				return recErr
			}
			ackErr := r.sendDeliveryAck(ctx, command)
			settleErr := r.settleSteerCommand(ctx, command, SteerOutcomeUnknown, targetTurn)
			return errors.Join(settleErr, ackErr)
		}
		replayedState, replayedTurn, found, detailErr := r.store.CommandReceiptDetail(ctx, command.RunID, command.CommandSeq, command.ID)
		if detailErr != nil {
			return detailErr
		}
		if !found {
			return fmt.Errorf("steer receipt for command %s vanished after admission loss", command.ID)
		}
		return r.replaySteerSettlement(ctx, command, replayedState, replayedTurn)
	}

	if r.onCommandTurn == nil && r.onCommand == nil {
		return errors.New("no command handler installed")
	}

	r.mu.Lock()
	verifyCmd := r.verifyCommand
	r.mu.Unlock()
	if verifyCmd != nil {
		if vErr := verifyCmd(ctx, command); vErr != nil {
			targetTurn := steerTargetTurnID(command)
			if _, recErr := r.store.RecordCommandReceiptWithTurn(ctx, command.RunID, command.CommandSeq, command.ID, "rejected", targetTurn); recErr != nil {
				return recErr
			}
			ackErr := r.sendDeliveryAck(ctx, command)
			settleErr := r.settleSteerCommand(ctx, command, SteerOutcomeNotApplied, targetTurn)
			return errors.Join(settleErr, ackErr)
		}
	}

	commandCtx, cancel := context.WithTimeout(ctx, r.commandTimeout)
	defer cancel()
	turnID, execErr := r.executeCommand(commandCtx, command)
	if execErr != nil {
		outcome := SteerOutcomeNotApplied
		recordState := "rejected"
		if isUnknownCommandOutcome(execErr, commandCtx) {
			outcome = SteerOutcomeUnknown
			recordState = "unknown"
		}
		settlementTurn := turnID
		if settlementTurn == "" {
			settlementTurn = steerTargetTurnID(command)
		}
		if _, recErr := r.store.RecordCommandReceiptWithTurn(ctx, command.RunID, command.CommandSeq, command.ID, recordState, settlementTurn); recErr != nil {
			return recErr
		}
		ackErr := r.sendDeliveryAck(ctx, command)
		settleErr := r.settleSteerCommand(ctx, command, outcome, settlementTurn)
		return errors.Join(fmt.Errorf("execute command %s (outcome %s): %w", command.ID, outcome, execErr), settleErr, ackErr)
	}

	if turnID == "" {
		turnID = steerTargetTurnID(command)
	}
	if _, recErr := r.store.RecordCommandReceiptWithTurn(ctx, command.RunID, command.CommandSeq, command.ID, "applied", turnID); recErr != nil {
		return recErr
	}
	ackErr := r.sendDeliveryAck(ctx, command)
	settleErr := r.settleSteerCommand(ctx, command, SteerOutcomeApplied, turnID)
	return errors.Join(settleErr, ackErr)
}

func (r *Relay) replaySteerSettlement(ctx context.Context, command Command, storedState, storedTurn string) error {
	outcome, ok := steerOutcomeForState(storedState)
	if !ok {
		return fmt.Errorf("unexpected steer receipt state %q for command %s", storedState, command.ID)
	}
	turnID := storedTurn
	if turnID == "" {
		turnID = steerTargetTurnID(command)
	}
	ackErr := r.sendDeliveryAck(ctx, command)
	settleErr := r.settleSteerCommand(ctx, command, outcome, turnID)
	return errors.Join(settleErr, ackErr)
}

func (r *Relay) admitCommandReceipt(ctx context.Context, command Command) (bool, string, error) {
	claimID, generation, runtimeEpoch, hasFence := r.commandFence(ctx, command)
	if fencedStore, ok := r.store.(FencedCommandStore); ok && hasFence && claimID != "" {
		return fencedStore.AdmitCommandReceiptWithFence(ctx, command.RunID, command.CommandSeq, command.ID, claimID, generation, runtimeEpoch)
	}
	return r.store.AdmitCommandReceipt(ctx, command.RunID, command.CommandSeq, command.ID)
}

func (r *Relay) commandFence(ctx context.Context, command Command) (string, int64, int64, bool) {
	if reader, ok := r.store.(FencedCommandReceiptReader); ok {
		if claimID, generation, runtimeEpoch, ok := reader.CommandReceiptFenceFor(ctx, command.RunID, command.CommandSeq, command.ID); ok && claimID != "" {
			return claimID, generation, runtimeEpoch, true
		}
	}
	r.mu.Lock()
	lookup := r.runFence
	r.mu.Unlock()
	if lookup == nil {
		return "", 0, 0, false
	}
	return lookup(command.RunID)
}

func (r *Relay) ownsRunChecker() CommandOwnershipChecker {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.ownsRun
}

func (r *Relay) commandQuarantined(ctx context.Context, command Command) (bool, error) {
	// P1-06: Reject any dequeued command whose covered_room_seq or payload references a
	// durably persisted quarantine tombstone before executing or admitting it, and FAIL CLOSED
	// on ANY SQLite tombstone lookup error!
	if command.CoveredSeq != nil && *command.CoveredSeq > 0 {
		quarantined, qErr := r.store.IsSequenceOrEventQuarantined(ctx, r.workroomID, *command.CoveredSeq, "")
		if qErr != nil {
			return false, fmt.Errorf("check quarantine tombstone for command %s: %w", command.ID, qErr)
		}
		if quarantined {
			return true, nil
		}
	}
	if len(command.Payload) > 0 {
		ids, qErr := r.store.ListQuarantinedEventIDs(ctx, r.workroomID)
		if qErr != nil {
			return false, fmt.Errorf("list quarantine tombstones for command %s: %w", command.ID, qErr)
		}
		rawPayload := string(command.Payload)
		for _, id := range ids {
			if id != "" && strings.Contains(rawPayload, id) {
				return true, nil
			}
		}
	}
	return false, nil
}

func (r *Relay) executeCommand(commandCtx context.Context, command Command) (string, error) {
	if r.onCommandTurn != nil {
		return r.onCommandTurn(commandCtx, command)
	}
	return "", r.onCommand(commandCtx, command)
}

func (r *Relay) settleSteerCommand(ctx context.Context, command Command, outcome, turnID string) error {
	r.mu.Lock()
	settle := r.settleSteer
	r.mu.Unlock()
	if settle == nil {
		return nil
	}
	if turnID == "" {
		turnID = steerTargetTurnID(command)
	}
	if turnID == "" {
		return fmt.Errorf("steer command %s settlement requires turn_id", command.ID)
	}
	claimID, generation, runtimeEpoch, ok := r.commandFence(ctx, command)
	if !ok || claimID == "" {
		return fmt.Errorf("steer command %s settlement requires run fence", command.ID)
	}
	covered := int64(0)
	if command.CoveredSeq != nil {
		covered = *command.CoveredSeq
	}
	if outcome == SteerOutcomeApplied && covered <= 0 {
		return fmt.Errorf("steer command %s applied settlement requires covered_room_seq", command.ID)
	}
	return settle(ctx, outcome, SteerSettlement{
		RunID:          command.RunID,
		CommandID:      command.ID,
		CommandSeq:     command.CommandSeq,
		TurnID:         turnID,
		CoveredRoomSeq: covered,
		ClaimID:        claimID,
		Generation:     generation,
		RuntimeEpoch:   runtimeEpoch,
	})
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
		if err := r.store.SaveWorkroomCursorWithTombstones(ctx, r.workroomID, r.cursor, r.redaction, r.pendingTombs); err != nil {
			return err
		}
		r.pendingTombs = nil
		return nil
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
