package phx

import (
	"context"
	"time"
)

// Backoff is the reconnect policy shared by every Phoenix consumer.
type Backoff struct {
	Min          time.Duration
	Max          time.Duration
	HealthyAfter time.Duration
}

const defaultHealthyAfter = 10 * time.Second

// Normalize fills missing bounds with defaults so Min <= Max always holds.
func (b Backoff) Normalize(defaultMin, defaultMax time.Duration) Backoff {
	if b.Min <= 0 {
		b.Min = defaultMin
	}
	if b.Max < b.Min {
		b.Max = defaultMax
		if b.Max < b.Min {
			b.Max = b.Min
		}
	}
	if b.HealthyAfter <= 0 {
		b.HealthyAfter = defaultHealthyAfter
	}
	return b
}

// Next doubles current up to Max.
func (b Backoff) Next(current time.Duration) time.Duration {
	next := current * 2
	if next > b.Max {
		return b.Max
	}
	if next < b.Min {
		return b.Min
	}
	return next
}

// Delay reports the wait before the next attempt. A session that stayed joined
// for at least HealthyAfter resets to Min; shorter sessions keep backing off.
func (b Backoff) Delay(current, joinedFor time.Duration) time.Duration {
	if joinedFor >= b.HealthyAfter {
		return b.Min
	}
	return b.Next(current)
}

// Attempt runs one connection attempt and reports how long it stayed joined.
type Attempt func(ctx context.Context) (joinedFor time.Duration, err error)

// Run reconnects with exponential backoff until ctx is canceled.
func Run(ctx context.Context, policy Backoff, attempt Attempt) error {
	backoff := policy.Min
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		joinedFor, _ := attempt(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		delay := policy.Delay(backoff, joinedFor)
		if joinedFor >= policy.HealthyAfter {
			backoff = policy.Min
		} else {
			backoff = policy.Next(backoff)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
