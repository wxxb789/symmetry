package workroom

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/contracts"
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

// Relay enforces contiguous replay and monotonic streaming chunks.
type Relay struct {
	mu             sync.Mutex
	workroomID     string
	store          CursorStore
	sink           Sink
	onCommand      CommandHandler
	ackCommand     CommandAcknowledger
	ackOutcome     OutcomeCommandAcknowledger
	cursor         int64
	redaction      int64
	active         map[string]Turn
	lastChunk      map[string]int64
	pending        map[int64]Event
	inFlightCmds   map[string]struct{}
	commandTimeout time.Duration
}

// NewRelay builds a relay starting from the persisted cursor.
func NewRelay(workroomID string, store CursorStore, sink Sink) *Relay {
	return &Relay{
		workroomID:     workroomID,
		store:          store,
		sink:           sink,
		active:         map[string]Turn{},
		lastChunk:      map[string]int64{},
		pending:        map[int64]Event{},
		inFlightCmds:   map[string]struct{}{},
		commandTimeout: 10 * time.Second,
	}
}

// SetCommandHandler installs the command executor.
func (r *Relay) SetCommandHandler(handler CommandHandler) { r.onCommand = handler }

// SetCommandAcknowledger installs the ack transport.
func (r *Relay) SetCommandAcknowledger(ack CommandAcknowledger) { r.ackCommand = ack }

// SetOutcomeCommandAcknowledger installs the correlated outcome ack transport.
func (r *Relay) SetOutcomeCommandAcknowledger(ack OutcomeCommandAcknowledger) { r.ackOutcome = ack }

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
	response, err := decodeJoin(payload)
	if err != nil {
		return err
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if response.Mode == "snapshot" {
		r.cursor = response.CutSeq
		r.redaction = response.RedactionVersion
		r.pending = map[int64]Event{}
		r.active = turnSet(response.ActiveTurns)
		r.lastChunk = map[string]int64{}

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

	r.redaction = response.RedactionVersion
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
	runID, turnID, chunkSeq, text, err := decodeChunk(payload)
	if err != nil {
		return err
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	key := runID + ":" + turnID
	if _, ok := r.active[key]; !ok {
		return ErrInactiveTurn
	}
	last := r.lastChunk[key]
	if chunkSeq <= last {
		return nil
	}
	if last != 0 && chunkSeq != last+1 {
		return ErrChunkGap
	}
	r.lastChunk[key] = chunkSeq
	if r.sink != nil {
		r.sink.Chunk(ctx, runID, turnID, chunkSeq, text)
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
	}
	if r.sink != nil {
		r.sink.TurnStarted(ctx, started.RunID, started.TurnID)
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

	cmdKey := command.RunID + ":" + fmt.Sprintf("%d", command.CommandSeq) + ":" + command.ID
	r.mu.Lock()
	_, liveInFlight := r.inFlightCmds[cmdKey]
	r.mu.Unlock()
	if liveInFlight {
		// A live winner in this process is actively executing this exact command; do not
		// corrupt its durable `admitted` state or race its ACK.
		return nil
	}

	// P1-07: Prefer atomic single-winner CAS (`INSERT OR IGNORE`) when supported by the store.
	if admitter, ok := r.store.(AtomicCommandAdmitter); ok {
		won, existingState, err := admitter.AdmitCommandReceipt(ctx, command.RunID, command.CommandSeq, command.ID)
		if err != nil {
			return err
		}
		if !won {
			if existingState == "admitted" {
				// P1-07: Never let a concurrent CAS loser corrupt a live winner's `admitted` row!
				// Leave the winner's `admitted` row intact in SQLite; only report `unknown`
				// when no live in-process winner holds cmdKey.
				r.mu.Lock()
				_, stillLive := r.inFlightCmds[cmdKey]
				r.mu.Unlock()
				if stillLive {
					return nil
				}
				return r.sendAck(ctx, command, "unknown")
			}
			return r.sendAck(ctx, command, existingState)
		}
	} else if stateful, ok := r.store.(StatefulCursorStore); ok {
		state, found, err := stateful.CommandReceiptState(ctx, command.RunID, command.CommandSeq, command.ID)
		if err != nil {
			return err
		}
		if found {
			if state == "admitted" {
				r.mu.Lock()
				_, stillLive := r.inFlightCmds[cmdKey]
				r.mu.Unlock()
				if stillLive {
					return nil
				}
				return r.sendAck(ctx, command, "unknown")
			}
			return r.sendAck(ctx, command, state)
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
			return r.sendAck(ctx, command, "applied")
		}
		if _, err := r.store.RecordCommandReceipt(ctx, command.RunID, command.CommandSeq, command.ID, "admitted"); err != nil {
			return err
		}
	}

	r.mu.Lock()
	r.inFlightCmds[cmdKey] = struct{}{}
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.inFlightCmds, cmdKey)
		r.mu.Unlock()
	}()

	if r.onCommand == nil {
		return errors.New("no command handler installed")
	}

	commandCtx, cancel := context.WithTimeout(ctx, r.commandTimeout)
	defer cancel()
	if err := r.onCommand(commandCtx, command); err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(commandCtx.Err(), context.DeadlineExceeded) {
			// Timeout does not prove non-application: mark unknown instead of re-executing.
			_, _ = r.store.RecordCommandReceipt(ctx, command.RunID, command.CommandSeq, command.ID, "unknown")
			_ = r.sendAck(ctx, command, "unknown")
			return fmt.Errorf("execute command %s (outcome unknown): %w", command.ID, err)
		}
		_, _ = r.store.RecordCommandReceipt(ctx, command.RunID, command.CommandSeq, command.ID, "rejected")
		_ = r.sendAck(ctx, command, "rejected")
		return fmt.Errorf("execute command %s: %w", command.ID, err)
	}

	if _, err := r.store.RecordCommandReceipt(ctx, command.RunID, command.CommandSeq, command.ID, "applied"); err != nil {
		return err
	}
	return r.sendAck(ctx, command, "applied")
}

func (r *Relay) sendAck(ctx context.Context, command Command, outcome string) error {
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
			if r.sink != nil && redaction.TargetSeq > 0 && redaction.TargetEventID != "" {
				r.sink.Tombstone(ctx, redaction.TargetSeq, redaction.TargetEventID)
			}
		}
	}

	// Finalize active turn and chunk state on durable settlement events (P2-03).
	if (event.Kind == "message" || event.Kind == "held_draft" || event.Kind == "system_notice") &&
		event.SourceRunID != "" && event.SourceTurn != "" {
		key := event.SourceRunID + ":" + event.SourceTurn
		delete(r.active, key)
		delete(r.lastChunk, key)
	}

	if r.sink == nil {
		return
	}
	if event.Kind == "quarantined_tombstone" {
		r.sink.Tombstone(ctx, event.Seq, event.Redacted)
		return
	}
	r.sink.Event(ctx, event)
}

func (r *Relay) pruneInactiveChunkMarksLocked() {
	for key := range r.lastChunk {
		if _, ok := r.active[key]; !ok {
			delete(r.lastChunk, key)
		}
	}
}

func (r *Relay) persist(ctx context.Context) error {
	if r.store == nil {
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
