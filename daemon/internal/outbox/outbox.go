// Package outbox owns the whole life of a durable daemon receipt: scrub and
// journal it, send it, record delivery attempts, settle the local state that
// depends on Control's answer, and retire the row.
//
// Every row is journaled before its first HTTP attempt. Send delivers one
// journaled row immediately; Drain replays the pending rows in durable sequence
// order. Both apply the same per-kind rules. A row is acknowledged only after
// its local settlement succeeded, so any failure (including a failed
// acknowledgement) leaves it pending and the next delivery repeats it with the
// identical bytes, which Control answers from its stored receipt.
package outbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

// Outbox binds the durable store to one enrolled instance's Control client.
// It holds no state of its own; the SQLite rows are the only authority.
type Outbox struct {
	Store  *state.Store
	Client *control.Client
	// Token is the durable instance credential used by replay.
	Token string
	// SettleSwitchStop releases the local writer claim proven by an accepted
	// switch stop proof or completion body. It must be idempotent; an error
	// keeps the row pending.
	SettleSwitchStop func(ctx context.Context, switchID string, body []byte) error
	// Out, when set, receives one line per replayed terminal receipt.
	Out io.Writer
}

// Message is one receipt to journal. Build it with a kind constructor.
type Message struct {
	id, kind   string
	payload    []byte
	token      string
	supersedes string
	settles    *runBinding
	validate   func(payload []byte) error
}

// Validated makes Journal check the scrubbed bytes it is about to persist and
// send; a refused payload is never journaled.
func (m Message) Validated(validate func(payload []byte) error) Message {
	m.validate = validate
	return m
}

// As prefers the run credential for the immediate send. Replay always uses the
// instance credential.
func (m Message) As(runToken string) Message {
	m.token = runToken
	return m
}

// Terminal is one fenced Run terminal transition.
func Terminal(runID, transitionID string, body []byte) Message {
	return Message{id: "run_terminal:" + runID + ":" + transitionID, kind: join(kindTerminal, runID, transitionID), payload: body}
}

// TurnStart is one immutable StartTurn receipt.
func TurnStart(runID, turnID string, body []byte) Message {
	return selfKeyed(join(kindTurnStart, runID, turnID), body)
}

// TurnPublish is one immutable Publish receipt.
func TurnPublish(runID, turnID string, body []byte) Message {
	return selfKeyed(join(kindTurnPublish, runID, turnID), body)
}

// TurnHold is the immutable Hold receipt that replaces a refused Publish of the
// same turn; journaling it retires the Publish row in the same transaction.
func TurnHold(runID, turnID string, body []byte) Message {
	m := selfKeyed(join(kindTurnHold, runID, turnID), body)
	m.supersedes = join(kindTurnPublish, runID, turnID)
	return m
}

// StopProof is one switch stop-proof receipt.
func StopProof(switchID string, body []byte) Message {
	return selfKeyed(join(kindStopProof, switchID), body)
}

// SwitchCompletion is the final completion receipt of one switch.
func SwitchCompletion(switchID string, body []byte) Message {
	return selfKeyed(join(kindSwitchCompletion, switchID), body)
}

// SwitchResumed is the post-launch native resume projection of one switch.
func SwitchResumed(switchID string, body []byte) Message {
	return selfKeyed(join(kindSwitchResumed, switchID), body)
}

func selfKeyed(kind string, body []byte) Message {
	return Message{id: kind, kind: kind, payload: body}
}

func join(parts ...string) string { return strings.Join(parts, ":") }

// Entry is a journaled row that Send may deliver.
type Entry struct {
	id, kind string
	payload  []byte
	token    string
}

// Journal scrubs and durably persists one message, or two atomically, before any
// HTTP attempt. Sequence order is argument order. Each payload passes the
// store's mandatory scrubber once; those bytes are both journaled and sent.
func (o *Outbox) Journal(ctx context.Context, messages ...Message) ([]Entry, error) {
	if o.Store == nil {
		return nil, errors.New("outbox: store is required")
	}
	if len(messages) == 0 || len(messages) > 2 {
		return nil, fmt.Errorf("outbox: cannot journal %d messages atomically", len(messages))
	}
	items := make([]state.OutboxItem, len(messages))
	entries := make([]Entry, len(messages))
	for i, m := range messages {
		scrubbed, err := o.Store.ScrubOutbox(m.payload)
		if err != nil {
			return nil, fmt.Errorf("scrub %s: %w", m.id, err)
		}
		if m.validate != nil {
			if err := m.validate(scrubbed); err != nil {
				return nil, fmt.Errorf("validate %s: %w", m.id, err)
			}
		}
		items[i] = state.OutboxItem{ID: m.id, Kind: m.kind, Payload: scrubbed}
		entries[i] = Entry{id: m.id, kind: m.kind, payload: scrubbed, token: m.token}
	}
	if len(messages) == 2 {
		if messages[0].supersedes != "" || messages[1].supersedes != "" || messages[0].settles != nil || messages[1].settles != nil {
			return nil, errors.New("outbox: a paired message cannot supersede a row or bind a run")
		}
		if err := o.Store.EnqueuePreScrubbedOutboxPair(ctx, items[0], items[1]); err != nil {
			return nil, fmt.Errorf("journal %s and %s: %w", items[0].ID, items[1].ID, err)
		}
		return entries, nil
	}

	m := messages[0]
	// The run binding is durable before the row whose disposition settles it.
	if m.settles != nil {
		if err := o.bindRun(ctx, *m.settles); err != nil {
			return nil, fmt.Errorf("persist deferred settlement %s: %w", m.id, err)
		}
	}
	var err error
	if m.supersedes == "" {
		err = o.Store.EnqueuePreScrubbedOutbox(ctx, items[0])
	} else {
		err = o.Store.ReplaceTurnOutbox(ctx, m.supersedes, items[0])
	}
	if err != nil {
		err = fmt.Errorf("journal %s: %w", m.id, err)
		if m.settles != nil {
			err = errors.Join(err, o.closeBinding(ctx, m.settles.actionKey, "failed", ""))
		}
		return nil, err
	}
	return entries, nil
}

// Delivery reports what happened to one row and carries Control's reply.
type Delivery struct {
	// Retired means the row is acknowledged and will not be sent again.
	Retired bool
	// Rejected means Control definitively refused an external effect.
	Rejected bool
	// Replayed means Control answered from its stored receipt.
	Replayed bool

	StartTurn   *control.StartTurnReceipt
	RoomMessage *control.RoomMessageAck
	Completion  *control.SwitchCompletionAck

	// settledElsewhere marks a terminal that another transition already settled.
	settledElsewhere bool
}

// Send delivers one journaled row now. A nil error means Control accepted it (or
// had already settled the Run) and the row is retired. Otherwise Retired tells
// whether the row was refused for good or stays pending for Drain.
func (o *Outbox) Send(ctx context.Context, entry Entry) (Delivery, error) {
	if o.Store == nil || o.Client == nil {
		return Delivery{}, errors.New("outbox: store and control client are required")
	}
	r, rule, ok := parseRow(entry.id, entry.kind, entry.payload)
	if !ok {
		return Delivery{}, fmt.Errorf("outbox: unsupported kind %q (item %s)", entry.kind, entry.id)
	}
	token := entry.token
	if strings.TrimSpace(token) == "" {
		token = o.Token
	}
	delivery, err := rule.send(ctx, o, token, r)
	// Control may have committed a turn receipt whose response was lost: one
	// immediate exact replay under the instance credential recovers it.
	if err != nil && rule.replayAmbiguous && control.IsAmbiguous(err) && strings.TrimSpace(o.Token) != "" {
		if attemptErr := o.Store.RecordDeliveryAttempt(ctx, r.id); attemptErr != nil {
			return Delivery{}, errors.Join(err, attemptErr)
		}
		delivery, err = rule.send(ctx, o, o.Token, r)
	}
	delivery, _, err = o.resolve(ctx, r, rule, delivery, err)
	return delivery, err
}
