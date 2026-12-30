package outbox

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/state"
)

// Policy says what an unresolved row means for the rest of a drain.
type Policy int

const (
	// HaltOnFailure stops at the first unresolved row and checkpoints the WAL
	// after a complete walk. The one-shot `recover` command uses it.
	HaltOnFailure Policy = iota
	// SkipOnFailure keeps delivering unrelated rows and holds back only the
	// lane of the unresolved row. The resident serve tick uses it.
	SkipOnFailure
)

// Report says how much of the durable queue one drain resolved.
type Report struct {
	Acknowledged   int
	Replayed       int
	Pending        int
	Deferred       int
	CheckpointBusy bool
}

const pageSize = 100

// Drain walks the pending rows once, forward only, in durable sequence order.
// Rows appended by a settlement are reached by the same walk.
func (o *Outbox) Drain(ctx context.Context, policy Policy) (Report, error) {
	var report Report
	if o.Store == nil || o.Client == nil || o.Token == "" {
		return report, errors.New("outbox: store, control client and instance token are required")
	}
	var (
		cursor   int64
		failures []error
		closed   = map[string]bool{}
	)
	finish := func(errs ...error) (Report, error) {
		count, err := o.Store.PendingOutboxCount(ctx)
		if err != nil {
			errs = append(errs, fmt.Errorf("count pending outbox: %w", err))
		} else {
			report.Pending = count
		}
		return report, errors.Join(append(failures, errs...)...)
	}

	for {
		items, err := o.Store.PendingOutboxAfter(ctx, cursor, pageSize)
		if err != nil {
			return finish(fmt.Errorf("read pending outbox: %w", err))
		}
		if len(items) == 0 {
			break
		}
		for _, item := range items {
			cursor = item.Seq
			r, rule, ok := parseRow(item.ID, item.Kind, item.Payload)
			if !ok {
				report.Deferred++
				failures = append(failures, fmt.Errorf("unsupported outbox effect kind %q (item %s)", item.Kind, item.ID))
				continue
			}
			lane := ""
			if rule.lane != nil {
				lane = rule.lane(r)
			}
			if closed[lane] {
				continue
			}

			sent, sendErr := rule.send(ctx, o, o.Token, r)
			delivery, outcome, err := o.resolve(ctx, r, rule, sent, sendErr)
			if delivery.Retired && !delivery.Rejected {
				report.Acknowledged++
				if delivery.Replayed {
					report.Replayed++
				}
				o.announce(item.Kind, r, delivery)
			}
			switch {
			case err == nil:
			case outcome == refused && delivery.Retired:
				// An obsolete turn row leaves the queue without a diagnostic.
			case outcome == held:
				report.Deferred++
				failures = append(failures, fmt.Errorf("unresolved %s: %w", item.ID, err))
			case outcome == rejected && delivery.Retired:
				failures = append(failures, fmt.Errorf("retired permanently rejected %s: %w", item.ID, err))
			case policy == HaltOnFailure:
				return finish(fmt.Errorf("replay %s: %w", item.ID, err))
			default:
				failures = append(failures, fmt.Errorf("replay %s: %w", item.ID, err))
				if rule.holds {
					closed[lane] = true
				}
			}
		}
	}

	if policy == HaltOnFailure {
		var checkpointErr error
		if _, err := o.Store.Checkpoint(ctx); err != nil {
			report.CheckpointBusy = errors.Is(err, state.ErrCheckpointBusy)
			checkpointErr = fmt.Errorf("checkpoint after replay: %w", err)
		}
		return finish(checkpointErr)
	}
	return finish()
}

// resolve turns one send result into the row's next state.
func (o *Outbox) resolve(ctx context.Context, r row, rule kindRule, delivery Delivery, sendErr error) (Delivery, verdict, error) {
	outcome := unresolved
	if sendErr != nil {
		if err := o.Store.RecordDeliveryAttempt(ctx, r.id); err != nil {
			return delivery, unresolved, errors.Join(sendErr, fmt.Errorf("record delivery attempt %s: %w", r.id, err))
		}
		outcome = rule.classify(sendErr)
		switch outcome {
		case unresolved, held:
			return delivery, outcome, sendErr
		case settledElsewhere:
			delivery.settledElsewhere, sendErr = true, nil
		case rejected:
			delivery.Rejected = true
		}
	}

	if rule.settle != nil && outcome != refused {
		if err := rule.settle(ctx, o, r, !delivery.Rejected); err != nil {
			return delivery, unresolved, errors.Join(sendErr, fmt.Errorf("settle %s before ack: %w", r.id, err))
		}
	}
	// A failed ack leaves the row pending; the replay is idempotent.
	if err := o.Store.AckOutbox(ctx, r.id); err != nil {
		return delivery, unresolved, errors.Join(sendErr, fmt.Errorf("ack %s: %w", r.id, err))
	}
	delivery.Retired = true
	return delivery, outcome, sendErr
}

func (o *Outbox) announce(kind string, r row, delivery Delivery) {
	if o.Out == nil || !strings.HasPrefix(kind, kindTerminal+":") {
		return
	}
	verb, outcome := "replayed", "accepted"
	switch {
	case delivery.settledElsewhere:
		verb, outcome = "settled", "settled"
	case delivery.Replayed:
		outcome = "replayed"
	}
	_, _ = fmt.Fprintf(o.Out, "%s %s (%s %s) as %s\n", verb, r.id, r.subject, r.sub, outcome)
}
