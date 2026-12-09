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
)

const (
	teamScrubCustodyTTL     = 24 * time.Hour
	teamScrubCustodyMaxVals = 64
	teamScrubFilePrefix     = "scrub-custody-"
)

type scrubCustodyEntry struct {
	Value     string    `json:"v"`
	ExpiresAt time.Time `json:"e"`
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
	mu      sync.Mutex
	path    string
	key     [32]byte
	entries []scrubCustodyEntry
	now     func() time.Time
}

var (
	inProcCustodyMu sync.Mutex
	inProcCustody   = map[string]*scrubCustody{}
)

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
	if c == nil {
		return nil
	}
	if ttl <= 0 {
		ttl = teamScrubCustodyTTL
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.now()
	merged := c.loadLocked(now)
	exp := now.Add(ttl)
	for _, val := range values {
		if val == "" {
			continue
		}
		merged = upsertScrubEntry(merged, scrubCustodyEntry{Value: val, ExpiresAt: exp})
	}
	merged = pruneScrubEntries(merged, now)
	c.entries = merged
	return c.saveLocked(merged)
}

// ActiveValues returns all non-expired exact-match credential values across
// both in-process memory and the encrypted owner-only custody file.
func (c *scrubCustody) ActiveValues() ([]string, error) {
	if c == nil {
		return nil, nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	now := c.now()
	entries := c.loadLocked(now)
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
	c.entries = nil
	if err := os.Remove(c.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (c *scrubCustody) loadLocked(now time.Time) []scrubCustodyEntry {
	merged := pruneScrubEntries(c.entries, now)
	raw, err := os.ReadFile(c.path)
	if err != nil {
		return merged
	}
	plaintext, err := openSealedCustody(c.key, raw)
	if err != nil {
		return merged
	}
	var payload scrubCustodyPayload
	if err := json.Unmarshal(plaintext, &payload); err != nil {
		return merged
	}
	for _, entry := range payload.Entries {
		if entry.Value == "" || !entry.ExpiresAt.After(now) {
			continue
		}
		merged = upsertScrubEntry(merged, entry)
	}
	return pruneScrubEntries(merged, now)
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

func upsertScrubEntry(entries []scrubCustodyEntry, item scrubCustodyEntry) []scrubCustodyEntry {
	for i := range entries {
		if entries[i].Value == item.Value {
			if item.ExpiresAt.After(entries[i].ExpiresAt) {
				entries[i].ExpiresAt = item.ExpiresAt
			}
			return entries
		}
	}
	return append(entries, item)
}

func pruneScrubEntries(entries []scrubCustodyEntry, now time.Time) []scrubCustodyEntry {
	out := make([]scrubCustodyEntry, 0, len(entries))
	for _, entry := range entries {
		if entry.Value == "" || !entry.ExpiresAt.After(now) {
			continue
		}
		out = upsertScrubEntry(out, entry)
	}
	if len(out) > teamScrubCustodyMaxVals {
		out = out[len(out)-teamScrubCustodyMaxVals:]
	}
	return out
}
