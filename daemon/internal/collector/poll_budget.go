package collector

import "context"

type pollBudgetKey struct{}

// pollBudget tracks the remaining local read byte budget across parser pages
// within a single Engine.Sync poll for one source (P2-1).
// When consumed > 0, the poll has already committed bytes during this Sync, so
// the isolated >64 MiB single-line exception (Rule 2) no longer applies for
// subsequent pages in the same Sync poll — instead, any page that cannot fit
// another line within remaining stops cleanly with LocalBudgetStopped = true.
type pollBudget struct {
	limit    int64
	consumed int64
}

func withPollBudget(ctx context.Context, limit int64) (context.Context, *pollBudget) {
	if limit <= 0 {
		limit = MaxLocalReadBytes
	}
	b := &pollBudget{limit: limit}
	return context.WithValue(ctx, pollBudgetKey{}, b), b
}

func pollBudgetFromContext(ctx context.Context) *pollBudget {
	if ctx == nil {
		return nil
	}
	b, _ := ctx.Value(pollBudgetKey{}).(*pollBudget)
	return b
}

func (b *pollBudget) remaining() int64 {
	if b == nil {
		return MaxLocalReadBytes
	}
	rem := b.limit - b.consumed
	if rem < 0 {
		return 0
	}
	return rem
}

func (b *pollBudget) add(n int64) {
	if b == nil || n <= 0 {
		return
	}
	b.consumed += n
}
