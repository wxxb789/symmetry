package main

import (
	"sort"
	"sync"
	"time"
)

const (
	teamScrubRegistryTTL       = 7 * 24 * time.Hour
	teamScrubRegistryMaxValues = 4096
)

// scrubEntry is one active or recently rotated team_credential exact-match value.
type scrubEntry struct {
	value      string
	expiresAt  time.Time
	recordedAt time.Time
	runIDs     []string
}

// scrubRegistry holds the active and recently rotated team_credential
// exact-match values the resident daemon redacts from every egress path.
//
// The resident process is the only writer of local state, so this registry is
// plain process memory: no plaintext credential ever reaches SQLite, a log, or
// a custody file. Values pinned to a live Supervised Run survive TTL and cap
// eviction; a failed liveness read while pruning fails closed.
type scrubRegistry struct {
	mu           sync.Mutex
	entries      map[string]*scrubEntry
	now          func() time.Time
	activeRunIDs func() (map[string]struct{}, error)
}

// processScrubRegistry is the resident process's single scrubbing registry.
var processScrubRegistry = newScrubRegistry()

func newScrubRegistry() *scrubRegistry {
	return &scrubRegistry{entries: map[string]*scrubEntry{}, now: utcNow}
}

// bindActiveRunIDs installs the liveness reader for the resident store.
func (r *scrubRegistry) bindActiveRunIDs(loader func() (map[string]struct{}, error)) {
	if r == nil || loader == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.activeRunIDs = loader
}

// Record registers active team credential values with a TTL.
func (r *scrubRegistry) Record(values []string, ttl time.Duration) {
	r.RecordForRun("", values, ttl)
}

// RecordForRun registers values, optionally pinned to a live run id.
func (r *scrubRegistry) RecordForRun(runID string, values []string, ttl time.Duration) {
	if r == nil {
		return
	}
	if ttl <= 0 {
		ttl = teamScrubRegistryTTL
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	activeRuns, activeKnown := r.activeRunsLocked()
	r.pruneLocked(now, activeRuns, activeKnown)
	expires := now.Add(ttl)
	for _, value := range values {
		if value == "" {
			continue
		}
		entry, exists := r.entries[value]
		if !exists {
			entry = &scrubEntry{value: value}
			r.entries[value] = entry
		}
		if expires.After(entry.expiresAt) {
			entry.expiresAt = expires
		}
		if now.After(entry.recordedAt) {
			entry.recordedAt = now
		}
		entry.runIDs = appendUniqueRunID(entry.runIDs, runID)
	}
	r.enforceCapLocked(activeRuns, activeKnown)
}

// ActiveValues returns every non-expired, run-pinned, or fail-closed value in
// stable order for deterministic boundary registration.
func (r *scrubRegistry) ActiveValues() []string {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	activeRuns, activeKnown := r.activeRunsLocked()
	r.pruneLocked(now, activeRuns, activeKnown)
	values := make([]string, 0, len(r.entries))
	for value := range r.entries {
		values = append(values, value)
	}
	sort.Strings(values)
	return values
}

// Purge drops every registered value.
func (r *scrubRegistry) Purge() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries = map[string]*scrubEntry{}
}

func (r *scrubRegistry) activeRunsLocked() (map[string]struct{}, bool) {
	if r.activeRunIDs == nil {
		return nil, true
	}
	active, err := r.activeRunIDs()
	if err != nil {
		// Fail closed: treat every run-pinned value as possibly live rather
		// than reading a database error as "no active runs".
		return nil, false
	}
	return active, true
}

func (r *scrubRegistry) pruneLocked(now time.Time, activeRuns map[string]struct{}, activeKnown bool) {
	for value, entry := range r.entries {
		if entry.value == "" {
			delete(r.entries, value)
			continue
		}
		if activeKnown && !entry.expiresAt.After(now) && !isActiveRunEntry(entry, activeRuns, activeKnown) {
			delete(r.entries, value)
		}
	}
}

func (r *scrubRegistry) enforceCapLocked(activeRuns map[string]struct{}, activeKnown bool) {
	if !activeKnown || len(r.entries) <= teamScrubRegistryMaxValues {
		return
	}
	active := make([]*scrubEntry, 0, len(r.entries))
	inactive := make([]*scrubEntry, 0, len(r.entries))
	for _, entry := range r.entries {
		if isActiveRunEntry(entry, activeRuns, activeKnown) {
			active = append(active, entry)
		} else {
			inactive = append(inactive, entry)
		}
	}
	budget := teamScrubRegistryMaxValues - len(active)
	if budget < 0 {
		budget = 0
	}
	if len(inactive) <= budget {
		return
	}
	sort.Slice(inactive, func(i, j int) bool {
		if inactive[i].recordedAt.Equal(inactive[j].recordedAt) {
			return inactive[i].value < inactive[j].value
		}
		return inactive[i].recordedAt.Before(inactive[j].recordedAt)
	})
	for _, entry := range inactive[:len(inactive)-budget] {
		delete(r.entries, entry.value)
	}
}

func appendUniqueRunID(ids []string, id string) []string {
	if id == "" {
		return ids
	}
	for _, existing := range ids {
		if existing == id {
			return ids
		}
	}
	return append(ids, id)
}

func isActiveRunEntry(entry *scrubEntry, activeRuns map[string]struct{}, activeKnown bool) bool {
	if entry == nil {
		return false
	}
	if !activeKnown {
		return true
	}
	for _, id := range entry.runIDs {
		if _, ok := activeRuns[id]; ok {
			return true
		}
	}
	return false
}
