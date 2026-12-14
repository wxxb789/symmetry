package collector

// PollBudget is the explicit local read budget shared by every provider page
// within one Engine.Sync poll for a source. A nil budget means a fresh default
// budget (64 MiB per page and the isolated-oversized single-line exception
// still applies). When bytes were already consumed, a later page never takes
// the isolated >64 MiB single-line exception and stops cleanly instead.
type PollBudget struct {
	limit    int64
	consumed int64
}

// NewPollBudget creates one per-Sync page budget. A non-positive limit uses the
// default 64 MiB local read threshold.
func NewPollBudget(limit int64) *PollBudget {
	if limit <= 0 {
		limit = MaxLocalReadBytes
	}
	return &PollBudget{limit: limit}
}

// Consumed reports how many bytes this poll already committed.
func (b *PollBudget) Consumed() int64 {
	if b == nil {
		return 0
	}
	return b.consumed
}

// Started reports whether a page already consumed source bytes in this poll.
func (b *PollBudget) Started() bool { return b != nil && b.consumed > 0 }

// Remaining reports the bytes still available in this poll.
func (b *PollBudget) Remaining() int64 {
	if b == nil {
		return MaxLocalReadBytes
	}
	remaining := b.limit - b.consumed
	if remaining < 0 {
		return 0
	}
	return remaining
}

// Add accounts for bytes committed by one page.
func (b *PollBudget) Add(bytes int64) {
	if b == nil || bytes <= 0 {
		return
	}
	b.consumed += bytes
}
