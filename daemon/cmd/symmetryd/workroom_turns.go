package main

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/outbox"
	"github.com/wxxb789/symmetry/daemon/internal/supervise"
)

// deliverTurn journals one Start/Publish/Hold receipt and sends it, detached
// from command cancellation so a committed turn is never left unrecorded. The
// outbox owns retirement and the lost-response replay.
func deliverTurn(
	ctx context.Context,
	rt *daemonRuntime,
	admitted *control.AdmittedRun,
	message outbox.Message,
) (outbox.Delivery, error) {
	cleanupCtx, cancel := supervise.Detached(ctx)
	defer cancel()
	receipts := rt.outbox()
	entries, err := receipts.Journal(cleanupCtx, message.As(admitted.RunToken))
	if err != nil {
		return outbox.Delivery{}, err
	}
	return receipts.Send(cleanupCtx, entries[0])
}

// isStaleRoomSeqRefusal reports Control's definitive stale-room refusal for a
// Publish attempt that the daemon replaces with a Hold for the same turn. The
// refused Publish row is retired so it cannot block the Hold recovery row.
func isStaleRoomSeqRefusal(err error) bool {
	var apiErr *control.APIError
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusConflict && strings.HasPrefix(apiErr.Code, "stale_room_seq")
}
