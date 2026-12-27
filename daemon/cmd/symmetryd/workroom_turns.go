package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/replay"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

// journalAndSendTurn persists the exact scrubbed Start/Publish/Hold body in the
// 0041 sequenced outbox BEFORE the first HTTP attempt, sends it, and removes the
// row only after Control accepts or replays the immutable receipt. A definitively
// rejected request retires its row; an ambiguous/transport failure leaves it
// pending for recovery. When Control committed but the first response was lost,
// one immediate exact replay with the owning instance token recovers the stored
// result without repeating the work.
func journalAndSendTurn[T any](
	ctx context.Context,
	rt *daemonRuntime,
	admitted *control.AdmittedRun,
	kind, outboxID string,
	payload []byte,
	send func(context.Context, string) (T, error),
	supersedes string,
) (T, error) {
	var zero T
	if rt == nil || rt.client == nil || rt.store == nil {
		return zero, errors.New("turn outbox: daemon runtime is incomplete")
	}
	if admitted == nil || admitted.RunID == "" {
		return zero, errors.New("turn outbox: admitted run is missing")
	}

	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), launchStopGrace)
	defer cancel()

	var journalErr error
	if supersedes == "" {
		journalErr = rt.journalPreScrubbedOutbox(cleanupCtx, outboxID, kind, payload)
	} else {
		journalErr = rt.store.ReplaceTurnOutbox(cleanupCtx, supersedes, state.OutboxItem{ID: outboxID, Kind: kind, Payload: payload})
	}
	if journalErr != nil {
		return zero, fmt.Errorf("journal %s: %w", outboxID, journalErr)
	}

	token := strings.TrimSpace(admitted.RunToken)
	if token == "" {
		token = rt.token
	}
	result, err := send(cleanupCtx, token)
	if err != nil && control.IsAmbiguous(err) {
		if attemptErr := rt.store.RecordDeliveryAttempt(cleanupCtx, outboxID); attemptErr != nil {
			return zero, errors.Join(err, attemptErr)
		}
		instanceToken := strings.TrimSpace(rt.token)
		if instanceToken != "" {
			result, err = send(cleanupCtx, instanceToken)
		}
	}
	if err != nil {
		if attemptErr := rt.store.RecordDeliveryAttempt(cleanupCtx, outboxID); attemptErr != nil {
			return zero, errors.Join(err, attemptErr)
		}
		prefix, _, _, _ := replay.ParseTurnKind(kind)
		if replay.TurnRowRetired(err, prefix) {
			return zero, errors.Join(err, rt.store.AckOutbox(cleanupCtx, outboxID))
		}
		return zero, err
	}
	return result, rt.store.AckOutbox(cleanupCtx, outboxID)
}

func submitTurnStart(
	ctx context.Context,
	rt *daemonRuntime,
	admitted *control.AdmittedRun,
	turnID string,
	payload []byte,
) (*control.StartTurnReceipt, error) {
	outboxID := "turn_start:" + admitted.RunID + ":" + turnID
	return journalAndSendTurn(
		ctx,
		rt,
		admitted,
		replay.TurnStartKind(admitted.RunID, turnID),
		outboxID,
		payload,
		func(sendCtx context.Context, token string) (*control.StartTurnReceipt, error) {
			return rt.client.StartTurnBodyWithReceipt(sendCtx, token, admitted.RunID, payload)
		},
		"",
	)
}

func submitTurnPublish(
	ctx context.Context,
	rt *daemonRuntime,
	admitted *control.AdmittedRun,
	turnID string,
	payload []byte,
) (*control.RoomMessageAck, error) {
	outboxID := "turn_publish:" + admitted.RunID + ":" + turnID
	return journalAndSendTurn(
		ctx,
		rt,
		admitted,
		replay.TurnPublishKind(admitted.RunID, turnID),
		outboxID,
		payload,
		func(sendCtx context.Context, token string) (*control.RoomMessageAck, error) {
			return rt.client.PublishRoomMessageBody(sendCtx, token, admitted.RunID, payload)
		},
		"",
	)
}

func submitTurnHold(
	ctx context.Context,
	rt *daemonRuntime,
	admitted *control.AdmittedRun,
	turnID string,
	payload []byte,
) error {
	outboxID := "turn_hold:" + admitted.RunID + ":" + turnID
	_, err := journalAndSendTurn(
		ctx,
		rt,
		admitted,
		replay.TurnHoldKind(admitted.RunID, turnID),
		outboxID,
		payload,
		func(sendCtx context.Context, token string) (struct{}, error) {
			return struct{}{}, rt.client.HoldStaleReplyBody(sendCtx, token, admitted.RunID, payload)
		},
		"turn_publish:"+admitted.RunID+":"+turnID,
	)
	return err
}

// isStaleRoomSeqRefusal reports Control's definitive stale-room refusal for a
// Publish attempt that the daemon replaces with a Hold for the same turn. The
// refused Publish row is retired so it cannot block the Hold recovery row.
func isStaleRoomSeqRefusal(err error) bool {
	var apiErr *control.APIError
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusConflict && strings.HasPrefix(apiErr.Code, "stale_room_seq")
}

var errTurnReplayOrderBlocked = errors.New("unresolved turn delivery blocks later terminal replay")

// replayPendingTurnOutbox drains pending Start/Publish/Hold outbox rows under the
// resident serve automation tick so a restarted daemon converges without a manual
// recover command. Definitively refused rows retire; transient and refreshable
// rows stay pending for a later tick.
func replayPendingTurnOutbox(ctx context.Context, rt *daemonRuntime, limit int) (int, error) {
	if rt == nil || rt.store == nil || rt.client == nil {
		return 0, nil
	}
	if limit <= 0 {
		limit = 20
	}
	var (
		drained int
		errs    []error
		cursor  int64
	)
	for {
		items, err := rt.store.PendingOutboxAfter(ctx, cursor, limit)
		if err != nil {
			return drained, errors.Join(append(errs, errTurnReplayOrderBlocked, err)...)
		}
		if len(items) == 0 {
			break
		}
		for _, item := range items {
			cursor = item.Seq
			kind, runID, turnID, ok := replay.ParseTurnKind(item.Kind)
			if !ok {
				continue
			}
			_, sendErr := replay.SubmitTurnOutboxItem(ctx, rt.client, rt.token, item, kind, runID, turnID)
			if sendErr != nil {
				if attemptErr := rt.store.RecordDeliveryAttempt(ctx, item.ID); attemptErr != nil {
					return drained, errors.Join(append(errs, errTurnReplayOrderBlocked, sendErr, attemptErr)...)
				}
				if replay.TurnRowRetired(sendErr, kind) {
					if err := rt.store.AckOutbox(ctx, item.ID); err != nil {
						return drained, errors.Join(append(errs, errTurnReplayOrderBlocked, sendErr, err)...)
					}
					drained++
					continue
				}
				errs = append(errs, fmt.Errorf("replay %s: %w", item.ID, sendErr))
				if !replay.IsDefinitiveTurnRefusal(sendErr) {
					return drained, errors.Join(append(errs, errTurnReplayOrderBlocked)...)
				}
				continue
			}
			if err := rt.store.AckOutbox(ctx, item.ID); err != nil {
				return drained, errors.Join(append(errs, errTurnReplayOrderBlocked, err)...)
			}
			drained++
		}
		if len(items) < limit {
			break
		}
	}
	return drained, errors.Join(errs...)
}
