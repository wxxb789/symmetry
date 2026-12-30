package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/outbox"
)

type gddStageDisposition int

const (
	gddStageFailed gddStageDisposition = iota
	gddStageSucceeded
	gddStageDeferred
)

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
	admittedRun *control.AdmittedRun,
	binding gddStageBinding,
) (*control.GddIntentProjection, error) {
	admitted, err := rt.client.AdmitGddIntent(ctx, rt.token, intent.ID, admittedRun.RunID, admittedRun.ClaimID)
	if err == nil {
		return admitted, nil
	}
	if control.IsClientRejection(err) {
		return nil, err
	}
	// Ambiguous/lost HTTP response: retry admission idempotently on the SAME owning run.
	if retryAdmitted, retryErr := rt.client.AdmitGddIntent(ctx, rt.token, intent.ID, admittedRun.RunID, admittedRun.ClaimID); retryErr == nil {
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

// submitDurableStageReceipt validates the scrubbed GDD stage receipt against the
// embedded `receipts` schema, journals it in the outbox and delivers it. With a
// non-nil `deferredRun` the outbox settles that Run's terminal from Control's
// disposition of the receipt (P1-01).
//
// Returns `(err, disposition)`:
//   - `gddStageSucceeded` once Control accepted the receipt and the row retired.
//   - `gddStageDeferred` when the receipt is journaled but still pending; the
//     caller MUST NOT settle the run until replay resolves it.
//   - `gddStageFailed` on any local error before the receipt was journaled, or a
//     definitive Control rejection.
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
	payload, err := rt.scrubStructured(raw)
	if err != nil {
		return fmt.Errorf("scrub stage receipt %s: %w", actionKey, err), gddStageFailed
	}
	if err := validateStageReceiptSchema(payload); err != nil {
		return fmt.Errorf("validate stage receipt %s: %w", actionKey, err), gddStageFailed
	}
	message := outbox.Effect(actionKey, payload)
	if deferredRun != nil {
		message = message.Settling(deferredRun.RunID, deferredRun.ClaimID)
	}
	receipts := rt.outbox()
	entries, err := receipts.Journal(ctx, message)
	if err != nil {
		return fmt.Errorf("journal stage receipt %s: %w", actionKey, err), gddStageFailed
	}
	delivery, err := receipts.Send(ctx, entries[0])
	switch {
	case err == nil:
		return nil, gddStageSucceeded
	case delivery.Rejected && delivery.Retired:
		return fmt.Errorf("stage receipt %s permanently rejected: %w", actionKey, err), gddStageFailed
	default:
		return fmt.Errorf("submit stage receipt %s (journaled for replay): %w", actionKey, err), gddStageDeferred
	}
}
