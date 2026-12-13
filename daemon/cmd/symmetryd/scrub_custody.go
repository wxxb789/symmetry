package main

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/oslock"
)

const (
	teamScrubCustodyTTL     = 7 * 24 * time.Hour
	teamScrubCustodyMaxVals = 4096
	teamScrubFilePrefix     = "scrub-custody-"
)

type scrubCustodyEntry struct {
	Value      string    `json:"v"`
	ExpiresAt  time.Time `json:"e"`
	RunID      string    `json:"r,omitempty"`
	RunIDs     []string  `json:"rs,omitempty"`
	RecordedAt time.Time `json:"t,omitempty"`
}

type scrubCustodyPayload struct {
	Entries []scrubCustodyEntry `json:"entries"`
}

// scrubCustody shares active and recently rotated team_credential exact-match
// values across concurrent in-process runtimes (`serve`) AND across separate
// CLI invocations (`symmetryd launch` -> `symmetryd collect` / `serve`) without
// ever writing plaintext credentials to SQLite, logs, or world-readable files.
//
// Cross-process handoff uses an owner-only (0600 inside 0700) ephemeral file
// encrypted with AES-256-GCM keyed from the OS-keychain-backed instance token
// and enrollment scope (which never live in SQLite). Expired entries are
// evicted automatically on every load/store, and the file is removed once no
// live entries remain.
type scrubCustody struct {
	mu           sync.Mutex
	path         string
	key          [32]byte
	entries      []scrubCustodyEntry
	now          func() time.Time
	activeRunIDs func() (map[string]struct{}, error)
}

var (
	inProcCustodyMu sync.Mutex
	inProcCustody   = map[string]*scrubCustody{}
)

// acquireScrubCustodyLock serializes read/merge/rename across concurrent
// `symmetryd launch`, `collect`, and `serve` processes.
func acquireScrubCustodyLock(custodyPath string) (*oslock.Lock, error) {
	lock, err := oslock.Acquire(custodyPath+".lock", oslock.Blocking)
	if err != nil {
		return nil, fmt.Errorf("lock scrub custody: %w", err)
	}
	return lock, nil
}

func openScrubCustody(statePath, scope, instanceToken string) (*scrubCustody, error) {
	if statePath == "" || scope == "" || instanceToken == "" {
		return nil, errors.New("scrub custody requires state path, enrollment scope, and instance token")
	}
	dir := filepath.Join(filepath.Dir(statePath), "runtime")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create scrub custody directory: %w", err)
	}
	_ = os.Chmod(dir, 0o700)

	path := filepath.Join(dir, teamScrubFilePrefix+scope+".enc")
	key := deriveScrubCustodyKey(scope, instanceToken)

	inProcCustodyMu.Lock()
	defer inProcCustodyMu.Unlock()
	if existing, ok := inProcCustody[path]; ok && existing.key == key {
		return existing, nil
	}
	c := &scrubCustody{
		path: path,
		key:  key,
		now:  utcNow,
	}
	inProcCustody[path] = c
	return c, nil
}

func deriveScrubCustodyKey(scope, instanceToken string) [32]byte {
	h := sha256.New()
	h.Write([]byte("symmetry.v2.scrub_custody.aes256gcm\x00"))
	h.Write([]byte(scope))
	h.Write([]byte{0})
	h.Write([]byte(instanceToken))
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// Record registers one or more active team credential values with TTL and
// persists the encrypted owner-only snapshot so separate collector processes
// pick them up immediately.
func (c *scrubCustody) Record(values []string, ttl time.Duration) error {
	return c.RecordForRun("", values, ttl)
}

// RecordForRun registers one or more active team credential values optionally
// pinned to a live runID so active run credentials cannot be evicted by TTL or
// cap while the run still holds a live worktree lock.
func (c *scrubCustody) RecordForRun(runID string, values []string, ttl time.Duration) error {
	if c == nil {
		return nil
	}
	if ttl <= 0 {
		ttl = teamScrubCustodyTTL
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	lock, err := acquireScrubCustodyLock(c.path)
	if err != nil {
		return err
	}
	defer lock.Release()

	now := c.now()
	activeRuns, activeKnown := c.currentActiveRuns()
	merged, err := c.loadLocked(now, activeRuns, activeKnown)
	if err != nil {
		return err
	}
	exp := now.Add(ttl)
	for _, val := range values {
		if val == "" {
			continue
		}
		entry := scrubCustodyEntry{
			Value:      val,
			ExpiresAt:  exp,
			RunID:      runID,
			RecordedAt: now,
		}
		if runID != "" {
			entry.RunIDs = []string{runID}
		}
		merged = upsertScrubEntry(merged, entry)
	}
	merged = pruneScrubEntries(merged, now, activeRuns, activeKnown)
	c.entries = merged
	return c.saveLocked(merged)
}

// ActiveValues returns all non-expired exact-match credential values across
// both in-process memory and the encrypted owner-only custody file.
// If the encrypted custody file exists on disk and cannot be read, decrypted,
// or parsed, ActiveValues fails closed with an explicit error so callers
// withhold transcript scrubbing/upload rather than silently running with an
// empty or stale registry.
func (c *scrubCustody) ActiveValues() ([]string, error) {
	if c == nil {
		return nil, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	lock, err := acquireScrubCustodyLock(c.path)
	if err != nil {
		return nil, err
	}
	defer lock.Release()

	now := c.now()
	activeRuns, activeKnown := c.currentActiveRuns()
	entries, err := c.loadLocked(now, activeRuns, activeKnown)
	if err != nil {
		return nil, err
	}
	c.entries = entries
	values := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.Value != "" {
			values = append(values, entry.Value)
		}
	}
	return values, nil
}

// Purge removes the encrypted custody file and clears in-memory entries.
func (c *scrubCustody) Purge() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	lock, err := acquireScrubCustodyLock(c.path)
	if err != nil {
		return err
	}
	defer lock.Release()

	c.entries = nil
	if err := os.Remove(c.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (c *scrubCustody) currentActiveRuns() (map[string]struct{}, bool) {
	if c.activeRunIDs == nil {
		return nil, true
	}
	active, err := c.activeRunIDs()
	if err != nil {
		// Fail closed on liveness read error: treat all run-pinned entries as
		// potentially active and suppress eviction rather than treating DB
		// errors as "no active runs".
		return nil, false
	}
	return active, true
}

func (c *scrubCustody) loadLocked(now time.Time, activeRuns map[string]struct{}, activeKnown bool) ([]scrubCustodyEntry, error) {
	merged := pruneScrubEntries(c.entries, now, activeRuns, activeKnown)
	raw, err := os.ReadFile(c.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return merged, nil
		}
		return nil, fmt.Errorf("read scrub custody %s: %w", c.path, err)
	}
	plaintext, err := openSealedCustody(c.key, raw)
	if err != nil {
		return nil, fmt.Errorf("decrypt scrub custody %s: %w", c.path, err)
	}
	var payload scrubCustodyPayload
	if err := json.Unmarshal(plaintext, &payload); err != nil {
		return nil, fmt.Errorf("parse scrub custody %s: %w", c.path, err)
	}
	for _, entry := range payload.Entries {
		if entry.Value == "" {
			continue
		}
		if activeKnown && !entry.ExpiresAt.After(now) && !isActiveRunEntry(entry, activeRuns, activeKnown) {
			continue
		}
		merged = upsertScrubEntry(merged, entry)
	}
	return pruneScrubEntries(merged, now, activeRuns, activeKnown), nil
}

func (c *scrubCustody) saveLocked(entries []scrubCustodyEntry) error {
	if len(entries) == 0 {
		if err := os.Remove(c.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	plaintext, err := json.Marshal(scrubCustodyPayload{Entries: entries})
	if err != nil {
		return err
	}
	sealed, err := sealCustody(c.key, plaintext)
	if err != nil {
		return err
	}
	dir := filepath.Dir(c.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".scrub-custody-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(sealed); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, c.path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

func sealCustody(key [32]byte, plaintext []byte) ([]byte, error) {
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	return gcm.Seal(nonce, nonce, plaintext, []byte("symmetry.v2.scrub_custody")), nil
}

func openSealedCustody(key [32]byte, sealed []byte) ([]byte, error) {
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	ns := gcm.NonceSize()
	if len(sealed) < ns+gcm.Overhead() {
		return nil, errors.New("truncated scrub custody blob")
	}
	return gcm.Open(nil, sealed[:ns], sealed[ns:], []byte("symmetry.v2.scrub_custody"))
}

func normalizeEntryRunIDs(entry *scrubCustodyEntry) {
	if entry.RunID != "" {
		entry.RunIDs = appendUniqueRunID(entry.RunIDs, entry.RunID)
	}
	if len(entry.RunIDs) > 0 && entry.RunID == "" {
		entry.RunID = entry.RunIDs[0]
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

func upsertScrubEntry(entries []scrubCustodyEntry, item scrubCustodyEntry) []scrubCustodyEntry {
	normalizeEntryRunIDs(&item)
	for i := range entries {
		if entries[i].Value == item.Value {
			normalizeEntryRunIDs(&entries[i])
			if item.ExpiresAt.After(entries[i].ExpiresAt) {
				entries[i].ExpiresAt = item.ExpiresAt
			}
			for _, id := range item.RunIDs {
				entries[i].RunIDs = appendUniqueRunID(entries[i].RunIDs, id)
			}
			if item.RunID != "" {
				entries[i].RunID = item.RunID
			}
			if item.RecordedAt.After(entries[i].RecordedAt) {
				entries[i].RecordedAt = item.RecordedAt
			}
			return entries
		}
	}
	return append(entries, item)
}

func isActiveRunEntry(entry scrubCustodyEntry, activeRuns map[string]struct{}, activeKnown bool) bool {
	if !activeKnown {
		return true
	}
	if len(activeRuns) == 0 {
		return false
	}
	if entry.RunID != "" {
		if _, ok := activeRuns[entry.RunID]; ok {
			return true
		}
	}
	for _, id := range entry.RunIDs {
		if _, ok := activeRuns[id]; ok {
			return true
		}
	}
	return false
}

func pruneScrubEntries(entries []scrubCustodyEntry, now time.Time, activeRuns map[string]struct{}, activeKnown bool) []scrubCustodyEntry {
	out := make([]scrubCustodyEntry, 0, len(entries))
	for _, entry := range entries {
		if entry.Value == "" {
			continue
		}
		if activeKnown && !entry.ExpiresAt.After(now) && !isActiveRunEntry(entry, activeRuns, activeKnown) {
			continue
		}
		out = upsertScrubEntry(out, entry)
	}
	if !activeKnown {
		// Fail closed: never evict entries when active-run liveness is unavailable.
		return out
	}
	if len(out) <= teamScrubCustodyMaxVals {
		return out
	}
	// Never evict credentials pinned to active runs; only prune oldest inactive
	// entries if inactive count exceeds the remaining budget.
	active := make([]scrubCustodyEntry, 0, len(out))
	inactive := make([]scrubCustodyEntry, 0, len(out))
	for _, entry := range out {
		if isActiveRunEntry(entry, activeRuns, activeKnown) {
			active = append(active, entry)
		} else {
			inactive = append(inactive, entry)
		}
	}
	budget := teamScrubCustodyMaxVals - len(active)
	if budget < 0 {
		budget = 0
	}
	if len(inactive) > budget {
		inactive = inactive[len(inactive)-budget:]
	}
	return append(active, inactive...)
}
