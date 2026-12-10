package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/replay"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

type gddStageDisposition int

const (
	gddStageFailed gddStageDisposition = iota
	gddStageSucceeded
	gddStageDeferred
)

// gddSettlementKeyPrefix isolates deferred GDD run settlement records from publication's
// `StoreJournal` rows (which are keyed by bare `action_key`) so readback/reconcile updates
// in `Publisher.reconcileFound` can NEVER overwrite deferred run settlement metadata (P1-01).
const gddSettlementKeyPrefix = "gdd_settlement:"

func gddSettlementKey(actionKey string) string {
	return gddSettlementKeyPrefix + actionKey
}

type deferredGddRunSettlement struct {
	RunID        string `json:"run_id"`
	ClaimID      string `json:"claim_id"`
	Generation   int64  `json:"generation"`
	RuntimeEpoch int64  `json:"runtime_epoch"`
}

// isPermanentClientRejection reports whether Control definitively rejected a receipt at
// the business/schema layer (including wrong-instance `403 unauthorized_credential_class`,
// excluding refreshable auth/revalidation denials and 408/429 transient responses).
func isPermanentClientRejection(err error) bool {
	return replay.IsPermanentClientRejection(err)
}

// isKnownNotAdmitted reports whether the first AdmitGddIntent response proves Control did
// NOT commit admission (any HTTP 4xx response, including pre-controller 401/403 auth or
// revalidation denials as well as 400/404/409/422 business/schema rejections). Only an
// ambiguous first outcome (transport error, timeout, or HTTP 5xx) may have committed
// server-side before the reply was lost and therefore requires retry/reconciliation.
func isKnownNotAdmitted(err error) bool {
	var apiErr *control.APIError
	return errors.As(err, &apiErr) && apiErr.Status >= 400 && apiErr.Status < 500
}

// deferGddStageSettlement durably records the run-to-effect settlement binding under the
// dedicated `gdd_settlement:<actionKey>` namespace BEFORE enqueuing the effect outbox row
// and BEFORE attempting initial HTTP delivery (P1-01).
func deferGddStageSettlement(ctx context.Context, rt *daemonRuntime, actionKey string, admitted *control.AdmittedRun) error {
	if rt == nil || rt.store == nil || admitted == nil || actionKey == "" {
		return errors.New("gdd: cannot defer run settlement without store, admitted run, and action key")
	}
	meta, err := json.Marshal(deferredGddRunSettlement{
		RunID:        admitted.RunID,
		ClaimID:      admitted.ClaimID,
		Generation:   admitted.Generation,
		RuntimeEpoch: admitted.RuntimeEpoch,
	})
	if err != nil {
		return err
	}
	return rt.store.UpsertExternalEffectJournal(ctx, state.ExternalEffectJournal{
		ActionKey:       gddSettlementKey(actionKey),
		Kind:            "gdd_stage_settlement",
		Phase:           "pending_receipt",
		State:           "pending",
		DestinationJSON: string(meta),
	})
}

func markGddSettlementSettled(ctx context.Context, store *state.Store, actionKey, termState, destJSON string) error {
	if store == nil || actionKey == "" {
		return nil
	}
	return store.UpsertExternalEffectJournal(ctx, state.ExternalEffectJournal{
		ActionKey:       gddSettlementKey(actionKey),
		Kind:            "gdd_stage_settlement",
		Phase:           state.EffectPhaseSettled,
		State:           termState,
		DestinationJSON: destJSON,
	})
}

// gddDeferredTerminalID derives a deterministic transition_id (valid against
// `^[A-Za-z0-9:_-]{8,128}$`) from `(actionKey, runID, termState)` so crash retries between
// terminal outbox enqueue and effect ACK re-enqueue the exact same idempotent outbox row.
func gddDeferredTerminalID(actionKey, runID, termState string) string {
	sum := sha256.Sum256([]byte(actionKey + "|" + runID + "|" + termState))
	return "gdd-term-" + hex.EncodeToString(sum[:16])
}

// buildGddTerminalPayload builds and scrubs the strict `symmetry.v2.terminal_transition`
// payload for a GDD run terminal transition.
func buildGddTerminalPayload(
	rt *daemonRuntime,
	admitted *control.AdmittedRun,
	transitionID string,
	termState string,
	exitCode int,
) ([]byte, error) {
	termRaw, err := json.Marshal(gddTerminalBody{
		SchemaVersion: "symmetry.v2.terminal_transition",
		Generation:    admitted.Generation,
		ClaimID:       admitted.ClaimID,
		TransitionID:  transitionID,
		State:         termState,
		RuntimeEpoch:  admitted.RuntimeEpoch,
		Outcome:       gddTerminalOutcome{ExitCode: exitCode},
	})
	if err != nil {
		return nil, err
	}
	if rt != nil && rt.boundary != nil {
		scrubbed, sErr := rt.scrubStructured(termRaw)
		if sErr != nil {
			return nil, fmt.Errorf("scrub gdd terminal transition: %w", sErr)
		}
		return scrubbed, nil
	}
	return termRaw, nil
}

// prepareDeferredGddRunTerminal durably enqueues the matching `run_terminal` outbox row
// BEFORE the caller may acknowledge or retire the `external_effect` outbox row (P1-01).
// If enqueueing fails, it returns an error without mutating the deferred settlement row so
// neither the effect row nor the settlement metadata is lost across a crash.
func prepareDeferredGddRunTerminal(
	ctx context.Context,
	rt *daemonRuntime,
	actionKey string,
	accepted bool,
) (meta *deferredGddRunSettlement, transitionID, outboxID, termState, destJSON string, payload []byte, err error) {
	if rt == nil || rt.store == nil || actionKey == "" {
		return nil, "", "", "", "", nil, nil
	}
	row, err := rt.store.GetExternalEffectJournal(ctx, gddSettlementKey(actionKey))
	if err != nil || row == nil || row.Kind != "gdd_stage_settlement" || row.Phase != "pending_receipt" || row.DestinationJSON == "" {
		return nil, "", "", "", "", nil, err
	}
	var parsed deferredGddRunSettlement
	if err := json.Unmarshal([]byte(row.DestinationJSON), &parsed); err != nil {
		return nil, "", "", "", "", nil, err
	}
	termState, exitCode := "failed", 1
	if accepted {
		termState, exitCode = "succeeded", 0
	}
	admitted := &control.AdmittedRun{
		RunID:        parsed.RunID,
		ClaimID:      parsed.ClaimID,
		Generation:   parsed.Generation,
		RuntimeEpoch: parsed.RuntimeEpoch,
	}
	transitionID = gddDeferredTerminalID(actionKey, parsed.RunID, termState)
	payload, err = buildGddTerminalPayload(rt, admitted, transitionID, termState, exitCode)
	if err != nil {
		return nil, "", "", "", "", nil, err
	}
	outboxID = "gdd-term:" + parsed.RunID + ":" + transitionID
	if jErr := rt.journalOutbox(ctx, outboxID, replay.TerminalKind(parsed.RunID, transitionID), payload); jErr != nil {
		return nil, "", "", "", "", nil, fmt.Errorf("journal deferred gdd terminal transition: %w", jErr)
	}
	return &parsed, transitionID, outboxID, termState, row.DestinationJSON, payload, nil
}

// settleGddEffectForRunner is the unified `replay.EffectDispositionHook` used by BOTH
// `symmetryd recover` (`replay.Runner`) and automated replay so an `external_effect` row
// is NEVER acknowledged/retired before its matching `run_terminal` outbox row is durably
// persisted in SQLite (P1-01).
func settleGddEffectForRunner(rt *daemonRuntime) replay.EffectDispositionHook {
	return func(ctx context.Context, actionKey string, accepted bool) error {
		meta, _, _, _, _, _, err := prepareDeferredGddRunTerminal(ctx, rt, actionKey, accepted)
		if err != nil || meta == nil {
			return err
		}
		return nil
	}
}

func completeGddSettlementAfterAck(rt *daemonRuntime) replay.EffectDispositionHook {
	return func(ctx context.Context, actionKey string, accepted bool) error {
		if rt == nil || rt.store == nil || actionKey == "" {
			return nil
		}
		row, err := rt.store.GetExternalEffectJournal(ctx, gddSettlementKey(actionKey))
		if err != nil || row == nil || row.Kind != "gdd_stage_settlement" || row.Phase != "pending_receipt" {
			return err
		}
		termState := "failed"
		if accepted {
			termState = "succeeded"
		}
		return markGddSettlementSettled(ctx, rt.store, actionKey, termState, row.DestinationJSON)
	}
}

// admitGddIntentWithReconcile admits a GDD stage intent for runID, retrying once on an
// uncertain transport/5xx response on the exact same owning run (since AdmitGddIntent is
// idempotent for the owning run!). If admission still cannot be confirmed OR hits a 4xx
// rejection after an ambiguous first call (e.g. 409 ownership_lost), journals a bounded
// failed receipt for replay before returning so an intent whose commit response was lost
// is never stranded without durable recovery (P1-01).
func admitGddIntentWithReconcile(
	ctx context.Context,
	rt *daemonRuntime,
	sr control.PendingGddStageRequest,
	intent *control.GddIntentProjection,
	runID string,
	binding gddStageBinding,
) (*control.GddIntentProjection, error) {
	admitted, err := rt.client.AdmitGddIntent(ctx, rt.token, intent.ID, runID)
	if err == nil {
		return admitted, nil
	}
	if isKnownNotAdmitted(err) {
		return nil, err
	}
	// Ambiguous/lost HTTP response: retry admission idempotently on the SAME owning run.
	if retryAdmitted, retryErr := rt.client.AdmitGddIntent(ctx, rt.token, intent.ID, runID); retryErr == nil {
		return retryAdmitted, nil
	} else {
		err = retryErr
	}
	// Admission outcome remains uncertain after an ambiguous first call (Control may have
	// committed `dispatch_admitted` before the response dropped, or the lease may have
	// expired before the retry returned 409 ownership_lost): durably journal a failed
	// receipt for replay before settling the owning run as failed!
	if intent != nil && intent.ActionKey != "" {
		if recErr := submitFailedStageReceipt(ctx, rt, sr, intent.ActionKey, binding, nil, fmt.Errorf("admit intent response uncertain: %w", err)); recErr != nil {
			return nil, errors.Join(err, recErr)
		}
	}
	return nil, err
}

// submitDurableStageReceipt validates the GDD stage receipt against the embedded Draft 7
// `receipts` schema, scrubs it through the mandatory egress boundary, journals it into the
// durable SQLite outbox BEFORE HTTP PUT, and delivers it to Control (P1-01). When
// `deferredRun` is non-nil (for positive stage receipts whose run terminal must wait for
// Control acceptance), the `gdd_settlement:<actionKey>` binding is persisted BEFORE the
// effect outbox row and BEFORE HTTP PUT so a crash at any point remains recoverable!
//
// Returns `(err, disposition)`:
//   - `(nil, gddStageSucceeded)` ONLY on immediate 2xx Control acceptance.
//   - `(err, gddStageDeferred)` ONLY when a validated, scrubbed receipt is durably journaled
//     in SQLite and HTTP delivery hit a retryable transport/5xx error — caller MUST NOT
//     settle the run `succeeded` until replay delivers and Control accepts the receipt!
//   - `(err, gddStageFailed)` on ANY local error (marshal/scrub/schema_invalid/journal failure)
//     OR definitive HTTP 4xx rejection (retiring the permanently rejected outbox row).
func submitDurableStageReceipt(
	ctx context.Context,
	rt *daemonRuntime,
	actionKey string,
	receipt map[string]any,
	deferredRun *control.AdmittedRun,
) (error, gddStageDisposition) {
	raw, err := json.Marshal(receipt)
	if err != nil {
		return err, gddStageFailed
	}
	payload := raw
	if rt != nil && rt.boundary != nil {
		scrubbed, sErr := rt.scrubStructured(raw)
		if sErr != nil {
			return fmt.Errorf("scrub stage receipt %s: %w", actionKey, sErr), gddStageFailed
		}
		payload = scrubbed
	}
	if vErr := validateStageReceiptSchema(payload); vErr != nil {
		return fmt.Errorf("validate stage receipt %s: %w", actionKey, vErr), gddStageFailed
	}
	deferredPersisted := false
	if deferredRun != nil && rt != nil && rt.store != nil {
		if dErr := deferGddStageSettlement(ctx, rt, actionKey, deferredRun); dErr != nil {
			return fmt.Errorf("persist deferred settlement %s: %w", actionKey, dErr), gddStageFailed
		}
		deferredPersisted = true
	}
	outboxID := "gdd-effect:" + actionKey
	journaled := false
	if rt != nil && rt.store != nil && rt.boundary != nil {
		if jErr := rt.journalOutbox(ctx, outboxID, replay.EffectKind(actionKey), payload); jErr != nil {
			if deferredPersisted {
				_ = markGddSettlementSettled(ctx, rt.store, actionKey, "failed", "")
			}
			return fmt.Errorf("journal stage receipt %s: %w", actionKey, jErr), gddStageFailed
		}
		journaled = true
	}
	if _, err := rt.client.SubmitReceipt(ctx, rt.token, "external_effect", actionKey, payload); err != nil {
		if isPermanentClientRejection(err) {
			if journaled {
				_ = rt.store.RecordDeliveryAttempt(ctx, outboxID)
				if deferredPersisted {
					// Durably enqueue the `failed` terminal outbox row BEFORE retiring
					// the effect row so a crash right after 4xx never loses the terminal!
					if _, _, _, termState, destJSON, _, prepErr := prepareDeferredGddRunTerminal(ctx, rt, actionKey, false); prepErr != nil {
						return fmt.Errorf("stage receipt %s permanently rejected (deferred terminal not queued): %w", actionKey, errors.Join(err, prepErr)), gddStageDeferred
					} else {
						_ = rt.store.AckOutbox(ctx, outboxID)
						_ = markGddSettlementSettled(ctx, rt.store, actionKey, termState, destJSON)
					}
				} else {
					_ = rt.store.AckOutbox(ctx, outboxID)
				}
			} else if deferredPersisted {
				_ = markGddSettlementSettled(ctx, rt.store, actionKey, "failed", "")
			}
			return fmt.Errorf("stage receipt %s permanently rejected: %w", actionKey, err), gddStageFailed
		}
		if journaled {
			return fmt.Errorf("submit stage receipt %s (journaled=true): %w", actionKey, err), gddStageDeferred
		}
		if deferredPersisted {
			_ = markGddSettlementSettled(ctx, rt.store, actionKey, "failed", "")
		}
		return fmt.Errorf("submit stage receipt %s (journaled=false): %w", actionKey, err), gddStageFailed
	}
	if journaled && deferredPersisted {
		// Durably enqueue the `succeeded` terminal outbox row BEFORE acknowledging the
		// effect row so a crash between 2xx effect ACK and immediate terminal delivery
		// never leaves the run unsettled without a durable terminal outbox row!
		if _, _, _, termState, destJSON, _, prepErr := prepareDeferredGddRunTerminal(ctx, rt, actionKey, true); prepErr != nil {
			return fmt.Errorf("stage receipt %s accepted but terminal outbox enqueue failed: %w", actionKey, prepErr), gddStageDeferred
		} else {
			_ = rt.store.AckOutbox(ctx, outboxID)
			_ = markGddSettlementSettled(ctx, rt.store, actionKey, termState, destJSON)
		}
	} else if journaled {
		_ = rt.store.AckOutbox(ctx, outboxID)
	} else if deferredPersisted {
		_ = markGddSettlementSettled(ctx, rt.store, actionKey, "succeeded", "")
	}
	return nil, gddStageSucceeded
}

// replayPendingGddEffectOutbox drains journaled `external_effect:*` outbox rows using
// keyset cursor pagination so transient errors never head-of-line-block later receipts,
// retires permanently rejected (HTTP 4xx) rows immediately as terminal, AND settles any
// deferred run terminal transition (`succeeded` on 2xx acceptance, `failed` on permanent 4xx)
// using crash-safe ordering: durably enqueue the `run_terminal` outbox row FIRST, and ONLY
// AFTER it is durably persisted in SQLite acknowledge the `external_effect` row and mark
// the deferred settlement settled (P1-01).
func replayPendingGddEffectOutbox(ctx context.Context, rt *daemonRuntime, limit int) (int, error) {
	if rt == nil || rt.store == nil || rt.client == nil {
		return 0, nil
	}
	if limit <= 0 {
		limit = 20
	}
	var (
		cursorTime time.Time
		cursorID   string
		drained    int
		errs       []error
	)
	for {
		items, err := rt.store.PendingOutboxByKindPrefixAfter(ctx, replay.EffectKindPrefix+":", cursorTime, cursorID, limit)
		if err != nil {
			return drained, errors.Join(append(errs, err)...)
		}
		if len(items) == 0 {
			break
		}
		for _, item := range items {
			cursorTime = item.CreatedAt
			cursorID = item.ID
			prefix, actionKey, ok := replay.ParseReceiptKind(item.Kind)
			if !ok || prefix != replay.EffectKindPrefix {
				continue
			}
			if _, err := rt.client.SubmitReceipt(ctx, rt.token, prefix, actionKey, item.Payload); err != nil {
				_ = rt.store.RecordDeliveryAttempt(ctx, item.ID)
				if isPermanentClientRejection(err) {
					if settleErr := finalizeDeferredEffectOutboxItem(ctx, rt, item.ID, actionKey, false); settleErr != nil {
						errs = append(errs, settleErr)
					}
				}
				errs = append(errs, fmt.Errorf("replay effect receipt %s: %w", actionKey, err))
				continue
			}
			if settleErr := finalizeDeferredEffectOutboxItem(ctx, rt, item.ID, actionKey, true); settleErr != nil {
				errs = append(errs, settleErr)
				continue
			}
			drained++
		}
		if len(items) < limit {
			break
		}
	}
	return drained, errors.Join(errs...)
}

// finalizeDeferredEffectOutboxItem enforces crash-safe ordering:
//  1. FIRST durably enqueue the `run_terminal` outbox row in SQLite (if a deferred
//     settlement exists for actionKey). Abort WITHOUT acknowledging `itemID` or marking
//     settlement done if enqueueing fails!
//  2. ONLY AFTER the terminal outbox row is durably persisted, acknowledge `itemID` AND
//     mark `gdd_settlement:<actionKey>` settled.
//  3. Attempt immediate delivery of the newly-queued `run_terminal` row (leaving it in
//     the SQLite outbox for normal terminal replay if HTTP delivery fails transiently).
func finalizeDeferredEffectOutboxItem(
	ctx context.Context,
	rt *daemonRuntime,
	itemID string,
	actionKey string,
	accepted bool,
) error {
	meta, transitionID, termOutboxID, termState, destJSON, payload, err := prepareDeferredGddRunTerminal(ctx, rt, actionKey, accepted)
	if err != nil {
		return err
	}
	if ackErr := rt.store.AckOutbox(ctx, itemID); ackErr != nil {
		return ackErr
	}
	if meta == nil {
		return nil
	}
	if markErr := markGddSettlementSettled(ctx, rt.store, actionKey, termState, destJSON); markErr != nil {
		return markErr
	}
	if _, submitErr := rt.client.SubmitTerminal(ctx, rt.token, meta.RunID, transitionID, payload); submitErr != nil {
		return fmt.Errorf("settle gdd run %s (journaled for replay): %w", meta.RunID, submitErr)
	}
	_ = rt.store.AckOutbox(ctx, termOutboxID)
	return nil
}

// replayPendingGddTerminalOutbox drains any pending `terminal_transition:*` outbox rows
// on automation ticks so deferred terminals whose initial HTTP delivery failed transiently
// also converge automatically under `symmetryd serve` (not only under `symmetryd recover`).
func replayPendingGddTerminalOutbox(ctx context.Context, rt *daemonRuntime, limit int) (int, error) {
	if rt == nil || rt.store == nil || rt.client == nil {
		return 0, nil
	}
	if limit <= 0 {
		limit = 20
	}
	var (
		cursorTime time.Time
		cursorID   string
		drained    int
		errs       []error
	)
	for {
		items, err := rt.store.PendingOutboxByKindPrefixAfter(ctx, replay.TerminalKindPrefix+":", cursorTime, cursorID, limit)
		if err != nil {
			return drained, errors.Join(append(errs, err)...)
		}
		if len(items) == 0 {
			break
		}
		for _, item := range items {
			cursorTime = item.CreatedAt
			cursorID = item.ID
			runID, transitionID, ok := replay.ParseTerminalKind(item.Kind)
			if !ok {
				continue
			}
			receipt, err := rt.client.SubmitTerminal(ctx, rt.token, runID, transitionID, item.Payload)
			if err != nil {
				_ = rt.store.RecordDeliveryAttempt(ctx, item.ID)
				errs = append(errs, fmt.Errorf("replay terminal %s: %w", item.ID, err))
				continue
			}
			if receipt == nil || receipt.RunID != runID || receipt.TransitionID != transitionID {
				errs = append(errs, fmt.Errorf("replay terminal %s: control receipt identity mismatch", item.ID))
				continue
			}
			_ = rt.store.AckOutbox(ctx, item.ID)
			drained++
		}
		if len(items) < limit {
			break
		}
	}
	return drained, errors.Join(errs...)
}
