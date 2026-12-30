package outbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/contracts/gen"
	"github.com/wxxb789/symmetry/daemon/internal/control"
)

// Persisted outbox kind prefixes. The identity lives in the kind so the payload
// stays the exact body bytes.
const (
	kindTerminal         = "terminal_transition"
	kindStopProof        = "stop_proof"
	kindEffect           = "external_effect"
	kindSwitchCompletion = "switch_completion"
	kindSwitchResumed    = "switch_resumed"
	kindTurnStart        = "turn_start"
	kindTurnPublish      = "turn_publish"
	kindTurnHold         = "turn_hold"
)

// verdict is what a failed send means for its row.
type verdict int

const (
	// unresolved: the outcome is open; the row stays pending and the drain
	// policy decides what else may be sent.
	unresolved verdict = iota
	// held: Control refused this delivery, the row stays pending, and it does
	// not hold back later rows.
	held
	// settledElsewhere: the Run already has its terminal; retire as success.
	settledElsewhere
	// refused: the immutable body can never be accepted; retire it.
	refused
	// rejected: a definitive refusal that dependent local state must settle
	// before the row retires.
	rejected
)

// row is one parsed pending row. subject is the run, switch or action identity;
// sub is the transition or turn identity of a run-scoped kind.
type row struct {
	id, subject, sub string
	payload          []byte
}

// kindRule is everything that differs between kinds.
type kindRule struct {
	runScoped bool
	// lane groups rows that must not overtake an unresolved row of the lane;
	// holds marks the kinds whose unresolved rows close it.
	lane  func(row) string
	holds bool
	// replayAmbiguous allows Send one immediate exact replay.
	replayAmbiguous bool
	send            func(context.Context, *Outbox, string, row) (Delivery, error)
	classify        func(error) verdict
	// settle updates dependent local state before the row is acknowledged. It
	// must be idempotent: it repeats until the acknowledgement is durable.
	settle func(ctx context.Context, o *Outbox, r row, accepted bool) error
}

// turnLane orders Start, Publish and Hold, and keeps terminals behind them.
func turnLane(row) string     { return "turns" }
func switchLane(r row) string { return "switch:" + r.subject }

var kinds = map[string]kindRule{
	kindTerminal:    {runScoped: true, lane: turnLane, send: sendTerminal, classify: classifyTerminal},
	kindTurnStart:   turnRule(sendTurnStart, false),
	kindTurnPublish: turnRule(sendTurnPublish, true),
	kindTurnHold:    turnRule(sendTurnHold, true),
	kindStopProof:   {lane: switchLane, holds: true, send: sendStopProof, classify: keep, settle: settleSwitchStop},
	kindSwitchCompletion: {
		lane: switchLane, holds: true, send: sendSwitchCompletion, classify: keep, settle: settleSwitchStop,
	},
	kindSwitchResumed: {lane: switchLane, send: sendSwitchResumed, classify: keep},
	kindEffect:        {send: sendEffect, classify: classifyEffect, settle: settleEffect},
}

func parseRow(id, kind string, payload []byte) (row, kindRule, bool) {
	prefix, subject, found := strings.Cut(kind, ":")
	rule, known := kinds[prefix]
	if !found || !known {
		return row{}, kindRule{}, false
	}
	r := row{id: id, subject: subject, payload: payload}
	if rule.runScoped {
		r.subject, r.sub, _ = strings.Cut(subject, ":")
		if r.sub == "" {
			return row{}, kindRule{}, false
		}
	}
	return r, rule, r.subject != ""
}

func keep(error) verdict { return unresolved }

func sendTerminal(ctx context.Context, o *Outbox, token string, r row) (Delivery, error) {
	stored, err := o.Store.RecoveryReceipt(ctx, r.subject, r.sub)
	if err != nil {
		return Delivery{}, fmt.Errorf("read recovery receipt: %w", err)
	}
	if stored != nil && !bytes.Equal(stored, r.payload) {
		return Delivery{}, errors.New("persisted outbox payload and recovery receipt disagree")
	}
	receipt, err := o.Client.SubmitTerminal(ctx, token, r.subject, r.sub, r.payload)
	if err != nil {
		return Delivery{}, err
	}
	if receipt == nil || receipt.RunID != r.subject || receipt.TransitionID != r.sub {
		return Delivery{}, errors.New("control receipt identity mismatch")
	}
	return Delivery{Replayed: receipt.Replayed}, nil
}

func classifyTerminal(err error) verdict {
	switch {
	// A later switch-stop End owns the Run; this row is resolved.
	case hasConflictCode(err, "terminal_already_settled"):
		return settledElsewhere
	case IsTerminalGraceExpired(err):
		return held
	default:
		return unresolved
	}
}

// IsTerminalGraceExpired reports Control's definitive refusal of a terminal whose
// lease grace window has elapsed. The row stays pending as evidence.
func IsTerminalGraceExpired(err error) bool {
	return hasConflictCode(err, "terminal_grace_expired")
}

func hasConflictCode(err error, code string) bool {
	var apiErr *control.APIError
	return errors.As(err, &apiErr) && apiErr.Status == 409 && apiErr.Code == code
}

func turnRule(send func(context.Context, *Outbox, string, row) (Delivery, error), publishOrHold bool) kindRule {
	return kindRule{
		runScoped: true, lane: turnLane, holds: true, replayAmbiguous: true, send: send,
		classify: func(err error) verdict { return classifyTurn(err, publishOrHold) },
	}
}

// classifyTurn retires only a known, permanently refused body. Refresh,
// reconcile and ambiguous responses stay durable.
func classifyTurn(err error, publishOrHold bool) verdict {
	// The turn already closed: the persisted row is obsolete.
	if hasConflictCode(err, "turn_closed") {
		return refused
	}
	var apiErr *control.APIError
	if !errors.As(err, &apiErr) || !definitive(apiErr) {
		return unresolved
	}
	code := gen.ErrorCode(apiErr.Code)
	// A lost Publish/Hold receipt is unreconciled evidence, not successful
	// delivery: Control may have previously committed it before losing the ACK.
	if code == gen.ErrorTurnNotActive && publishOrHold {
		return held
	}
	if code == gen.ErrorRunNotActive {
		if publishOrHold {
			return held
		}
		return refused
	}
	// A conflicting immutable turn receipt cannot be fixed by resending this body.
	if code == gen.ErrorIdempotencyConflict || gen.ErrorRetry[code] == gen.RetryNever {
		return refused
	}
	return held
}

// definitive reports a non-ambiguous 4xx refusal that a credential refresh or
// backoff will not change.
func definitive(apiErr *control.APIError) bool {
	if apiErr.Status < 400 || apiErr.Status >= 500 || apiErr.Status == 408 ||
		apiErr.Status == 425 || apiErr.Status == 429 || apiErr.Refreshable() {
		return false
	}
	return apiErr.BodyReadErr == nil && !apiErr.AmbiguousResponse
}

func sendTurnStart(ctx context.Context, o *Outbox, token string, r row) (Delivery, error) {
	receipt, err := o.Client.StartTurnBodyWithReceipt(ctx, token, r.subject, r.payload)
	if err != nil {
		return Delivery{}, err
	}
	if receipt == nil || receipt.RunID != r.subject || receipt.TurnID != r.sub {
		return Delivery{}, errors.New("control turn-start receipt identity mismatch")
	}
	return Delivery{Replayed: receipt.Replayed, StartTurn: receipt}, nil
}

func sendTurnPublish(ctx context.Context, o *Outbox, token string, r row) (Delivery, error) {
	ack, err := o.Client.PublishRoomMessageBody(ctx, token, r.subject, r.payload)
	if err != nil {
		return Delivery{}, err
	}
	if ack == nil {
		return Delivery{}, errors.New("control publish receipt missing")
	}
	return Delivery{RoomMessage: ack}, nil
}

func sendTurnHold(ctx context.Context, o *Outbox, token string, r row) (Delivery, error) {
	return Delivery{}, o.Client.HoldStaleReplyBody(ctx, token, r.subject, r.payload)
}

func sendStopProof(ctx context.Context, o *Outbox, token string, r row) (Delivery, error) {
	return sendReceipt(ctx, o, token, kindStopProof, r)
}

func sendEffect(ctx context.Context, o *Outbox, token string, r row) (Delivery, error) {
	return sendReceipt(ctx, o, token, kindEffect, r)
}

func sendReceipt(ctx context.Context, o *Outbox, token, kind string, r row) (Delivery, error) {
	ack, err := o.Client.SubmitReceipt(ctx, token, kind, r.subject, r.payload)
	if err != nil {
		return Delivery{}, err
	}
	return Delivery{Replayed: ack.Replayed}, nil
}

func sendSwitchCompletion(ctx context.Context, o *Outbox, token string, r row) (Delivery, error) {
	ack, err := o.Client.SubmitSwitchCompletion(ctx, token, r.subject, r.payload)
	if err != nil {
		return Delivery{}, err
	}
	return Delivery{Replayed: ack.Replayed, Completion: ack}, nil
}

func sendSwitchResumed(ctx context.Context, o *Outbox, token string, r row) (Delivery, error) {
	return Delivery{}, o.Client.SubmitSwitchResumedBody(ctx, token, r.subject, r.payload)
}

func settleSwitchStop(ctx context.Context, o *Outbox, r row, _ bool) error {
	if o.SettleSwitchStop == nil {
		return errors.New("no switch stop settlement is configured")
	}
	return o.SettleSwitchStop(ctx, r.subject, r.payload)
}

// classifyEffect retires a definitively rejected external effect after its
// deferred Run terminal is queued as failed.
func classifyEffect(err error) verdict {
	if control.IsPermanentRejection(err) {
		return rejected
	}
	return unresolved
}
