package workroom

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"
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

// Relay enforces contiguous replay and monotonic streaming chunks.
type Relay struct {
	mu             sync.Mutex
	workroomID     string
	store          CursorStore
	sink           Sink
	onCommand      CommandHandler
	ackCommand     CommandAcknowledger
	cursor         int64
	redaction      int64
	active         map[string]Turn
	lastChunk      map[string]int64
	pending        map[int64]Event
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
		commandTimeout: 10 * time.Second,
	}
}

// SetCommandHandler installs the command executor.
func (r *Relay) SetCommandHandler(handler CommandHandler) { r.onCommand = handler }

// SetCommandAcknowledger installs the ack transport.
func (r *Relay) SetCommandAcknowledger(ack CommandAcknowledger) { r.ackCommand = ack }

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
					event := Event{Seq: wire.Seq, ID: wire.ID, Kind: wire.Kind, Payload: wire.Payload, Redacted: wire.Redacted}
					r.emitEvent(ctx, event)
				}
			}
		}
		return r.persist(ctx)
	}

	r.redaction = response.RedactionVersion
	r.active = turnSet(response.ActiveTurns)
	if r.sink != nil {
		r.sink.ActiveTurns(ctx, response.ActiveTurns)
	}

	for _, wire := range response.Events {
		event := Event{Seq: wire.Seq, ID: wire.ID, Kind: wire.Kind, Payload: wire.Payload, Redacted: wire.Redacted}
		if err := r.applyLocked(ctx, event); err != nil {
			return err
		}
	}

	return r.persist(ctx)
}

// ApplyRoomEvent applies one live `room:event` payload.
func (r *Relay) ApplyRoomEvent(ctx context.Context, payload json.RawMessage) error {
	var envelope struct {
		Event json.RawMessage `json:"event"`
	}
	if err := json.Unmarshal(payload, &envelope); err != nil {
		return fmt.Errorf("decode room event envelope: %w", err)
	}
	event, err := decodeEvent(envelope.Event)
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
	var chunk struct {
		RunID    string `json:"run_id"`
		TurnID   string `json:"turn_id"`
		ChunkSeq int64  `json:"chunk_seq"`
		Text     string `json:"text"`
	}
	if err := json.Unmarshal(payload, &chunk); err != nil {
		return fmt.Errorf("decode token chunk: %w", err)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	key := chunk.RunID + ":" + chunk.TurnID
	if _, ok := r.active[key]; !ok {
		return ErrInactiveTurn
	}
	last := r.lastChunk[key]
	if chunk.ChunkSeq <= last {
		return nil
	}
	if last != 0 && chunk.ChunkSeq != last+1 {
		return ErrChunkGap
	}
	r.lastChunk[key] = chunk.ChunkSeq
	if r.sink != nil {
		r.sink.Chunk(ctx, chunk.RunID, chunk.TurnID, chunk.ChunkSeq, chunk.Text)
	}
	return nil
}

// TurnStarted admits one fenced turn announcement.
func (r *Relay) TurnStarted(ctx context.Context, payload json.RawMessage) error {
	var started Turn
	if err := json.Unmarshal(payload, &started); err != nil {
		return fmt.Errorf("decode turn start: %w", err)
	}
	if started.RunID == "" || started.TurnID == "" {
		return errors.New("turn start is missing identity")
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.active[started.RunID+":"+started.TurnID] = started
	r.lastChunk[started.RunID+":"+started.TurnID] = 0
	if r.sink != nil {
		r.sink.TurnStarted(ctx, started.RunID, started.TurnID)
	}
	return nil
}

// ApplyCommand executes and acknowledges one supervisory command exactly once.
func (r *Relay) ApplyCommand(ctx context.Context, payload json.RawMessage) error {
	var command Command
	if err := json.Unmarshal(payload, &command); err != nil {
		return fmt.Errorf("decode run command: %w", err)
	}
	if command.RunID == "" || command.CommandSeq < 1 || command.ID == "" {
		return errors.New("run command is missing identity")
	}

	matched, err := r.store.CommandReceiptMatches(ctx, command.RunID, command.CommandSeq, command.ID)
	if err != nil {
		return err
	}
	if matched {
		if r.ackCommand != nil {
			return r.ackCommand(ctx, command)
		}
		return nil
	}

	if r.onCommand == nil {
		return errors.New("no command handler installed")
	}

	commandCtx, cancel := context.WithTimeout(ctx, r.commandTimeout)
	defer cancel()
	if err := r.onCommand(commandCtx, command); err != nil {
		return fmt.Errorf("execute command %s: %w", command.ID, err)
	}

	if _, err := r.store.RecordCommandReceipt(ctx, command.RunID, command.CommandSeq, command.ID, "applied"); err != nil {
		return err
	}
	if r.ackCommand != nil {
		if err := r.ackCommand(ctx, command); err != nil {
			return err
		}
	}
	return nil
}

func (r *Relay) applyLocked(ctx context.Context, event Event) error {
	if event.Seq <= r.cursor {
		if event.Seq == r.cursor {
			return nil
		}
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
	if r.sink == nil {
		return
	}
	if event.Kind == "quarantined_tombstone" {
		r.sink.Tombstone(ctx, event.Seq, event.Redacted)
		return
	}
	r.sink.Event(ctx, event)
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
