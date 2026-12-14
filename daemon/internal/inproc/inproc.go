// Package inproc owns process-wide keyed execution guards.
//
// The resident daemon is the only writer of local state, so mutual exclusion
// that used to need cross-process OS locks is now one in-process guard keyed by
// the same namespace/key pair. A guard never waits: a caller that loses the
// race observes the live winner and skips or reports the conflict.
package inproc

import (
	"sync"
)

// Guard is a set of exclusive keys held by live goroutines in this process.
type Guard struct {
	mu   sync.Mutex
	held map[string]struct{}
}

// NewGuard returns an empty guard.
func NewGuard() *Guard {
	return &Guard{held: map[string]struct{}{}}
}

// TryAcquire claims key and returns an idempotent release for the winner.
// The loser receives ok=false immediately instead of blocking.
func (g *Guard) TryAcquire(key string) (release func(), ok bool) {
	if g == nil {
		return func() {}, true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.held == nil {
		g.held = map[string]struct{}{}
	}
	if _, exists := g.held[key]; exists {
		return nil, false
	}
	g.held[key] = struct{}{}
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			delete(g.held, key)
			g.mu.Unlock()
		})
	}, true
}
