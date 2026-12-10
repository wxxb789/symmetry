package collector

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"time"
)

func isUncertainUploadOutcome(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrUploadOutcomeUncertain) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}

func (e *Engine) persistOutboxBlock(ctx context.Context, stage OutboxStage, batchID string, uploadErr error) {
	bs, ok := e.cursors.(OutboxBlockStore)
	if !ok {
		return
	}
	block := OutboxBlock{
		Kind:      "terminal_reject",
		BatchID:   batchID,
		Message:   truncateUTF8(uploadErr.Error(), 256),
		BlockedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if errors.Is(uploadErr, ErrUploadUnauthorized) {
		block.Kind = "auth_rejected"
	}
	var rejection *UploadRejection
	if errors.As(uploadErr, &rejection) {
		block.Status = rejection.Status
		block.Code = rejection.Code
	}
	if err := bs.MarkOutboxBlocked(ctx, stage.SourceID, stage.StageID, block); err != nil {
		e.onError(fmt.Errorf("source %s: persist outbox block: %w", stage.SourceID, err))
	}
}

func (e *Engine) clearInFlightMarker(ctx context.Context, stage *OutboxStage) {
	if stage.InFlightBatch == nil {
		return
	}
	if ifs, ok := e.cursors.(OutboxInFlightStore); ok {
		if err := ifs.ClearOutboxInFlight(ctx, stage.SourceID, stage.StageID); err != nil {
			e.onError(fmt.Errorf("source %s: clear outbox in-flight: %w", stage.SourceID, err))
			return
		}
	}
	stage.InFlightBatch = nil
}

func (e *Engine) persistUnresolvedAcceptanceBlock(ctx context.Context, stage OutboxStage) {
	bs, ok := e.cursors.(OutboxBlockStore)
	if !ok {
		return
	}
	if stage.Blocked != nil && stage.Blocked.Kind == "unresolved_in_flight_revoked" {
		return
	}
	batchID := ""
	if stage.InFlightBatch != nil {
		batchID = stage.InFlightBatch.BatchID
	}
	block := OutboxBlock{
		Kind:      "unresolved_in_flight_revoked",
		BatchID:   batchID,
		Message:   "provenance revoked while batch upload outcome was unresolved; stage quarantined without re-uploading",
		BlockedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if err := bs.MarkOutboxBlocked(ctx, stage.SourceID, stage.StageID, block); err != nil {
		e.onError(fmt.Errorf("source %s: persist unresolved acceptance block: %w", stage.SourceID, err))
	}
}
