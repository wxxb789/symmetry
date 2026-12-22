// Package cutover owns read-only, non-destructive, WAL-aware daemon attestation
// and the fail-closed fleet cutover gate for Goal 0035b.
package cutover

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/localipc"
	"github.com/wxxb789/symmetry/daemon/internal/oslock"
	"github.com/wxxb789/symmetry/daemon/internal/resident"
	"github.com/wxxb789/symmetry/daemon/internal/sqlitecfg"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	_ "modernc.org/sqlite"
)

const (
	// AttestationSchemaVersion identifies one read-only daemon cutover attestation.
	AttestationSchemaVersion = "symmetry.v2.cutover_daemon_attestation"
	// GateVerdictSchemaVersion identifies one fail-closed fleet cutover gate verdict.
	GateVerdictSchemaVersion = "symmetry.v2.cutover_gate_verdict"
)

var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// Blocker records one machine-readable reason why attestation or cutover cannot proceed.
type Blocker struct {
	Code       string `json:"code"`
	Detail     string `json:"detail"`
	InstanceID string `json:"instance_id,omitempty"`
}

// LocalLockDiagnostic exposes the exact local_worktree_locks fields required by operators
// (including both launch_state and state) without mutating SQLite.
type LocalLockDiagnostic struct {
	WorktreeID     string `json:"worktree_id"`
	OwnerRunID     string `json:"owner_run_id"`
	OwnerSessionID string `json:"owner_session_id"`
	LaunchID       string `json:"launch_id"`
	LaunchState    string `json:"launch_state"`
	State          string `json:"state"`
}

// ReleaseDiagnostic summarizes one unacknowledged or evidence-pending worktree_releases row.
type ReleaseDiagnostic struct {
	WorktreeID      string `json:"worktree_id"`
	OwnerRunID      string `json:"owner_run_id"`
	LaunchID        string `json:"launch_id"`
	ReceiptID       string `json:"receipt_id"`
	ReadyForRelease int    `json:"ready_for_release"`
	Acknowledged    bool   `json:"acknowledged"`
}

// OutboxDiagnostic summarizes one unacknowledged outbox row.
type OutboxDiagnostic struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	CreatedAt string `json:"created_at"`
	Attempts  int    `json:"attempts"`
}

// DBMetadata captures tamper-evident file and SQLite state metadata at attestation time so
// any subsequent write, restart, or WAL mutation invalidates the earlier attestation.
type DBMetadata struct {
	StatePath             string `json:"state_path"`
	StateSizeBytes        int64  `json:"state_size_bytes"`
	StateSHA256           string `json:"state_sha256,omitempty"`
	WALPresent            bool   `json:"wal_present"`
	WALSizeBytes          int64  `json:"wal_size_bytes"`
	WALSHA256             string `json:"wal_sha256,omitempty"`
	JournalMode           string `json:"journal_mode,omitempty"`
	SchemaVersion         int64  `json:"schema_version"`
	ChangeCounter         uint32 `json:"change_counter"`
	ServeBootGeneration   string `json:"serve_boot_generation,omitempty"`
	ResidentLockPath      string `json:"resident_lock_path"`
	ResidentLockPresent   bool   `json:"resident_lock_present"`
	ResidentLockMtimeNano string `json:"resident_lock_mtime_nano"`
	Fingerprint           string `json:"fingerprint"`
}

// Counts records the exact observed residual row counts on the daemon host.
type Counts struct {
	UnacknowledgedReleases  int `json:"unacknowledged_releases"`
	EvidencePendingReleases int `json:"evidence_pending_releases"`
	LocalWorktreeLocks      int `json:"local_worktree_locks"`
	UnacknowledgedOutbox    int `json:"unacknowledged_outbox"`
}

// Attestation is the signed-by-fingerprint read-only output of `symmetryd cutover attest`.
type Attestation struct {
	SchemaVersion      string                `json:"schema_version"`
	DrainID            string                `json:"drain_id"`
	AttestedAt         string                `json:"attested_at"`
	Passed             bool                  `json:"passed"`
	StatePath          string                `json:"state_path"`
	InstanceID         string                `json:"instance_id"`
	ControlURL         string                `json:"control_url"`
	StoredScope        string                `json:"stored_scope"`
	ExpectedScope      string                `json:"expected_scope"`
	ScopeVerified      bool                  `json:"scope_verified"`
	ResidentStopped    bool                  `json:"resident_stopped"`
	Counts             Counts                `json:"counts"`
	LocalWorktreeLocks []LocalLockDiagnostic `json:"local_worktree_locks"`
	PendingReleases    []ReleaseDiagnostic   `json:"pending_releases"`
	PendingOutbox      []OutboxDiagnostic    `json:"pending_outbox"`
	DBMetadata         DBMetadata            `json:"db_metadata"`
	Blockers           []Blocker             `json:"blockers"`
	AttestationDigest  string                `json:"attestation_digest"`
}

// AttestOptions configures one read-only daemon attestation.
type AttestOptions struct {
	StatePath          string
	DrainID            string
	ExpectedControlURL string
	Now                func() time.Time
}

// Attest inspects state.db (including any committed-but-uncheckpointed `-wal` frames)
// in strict read-only mode without opening a write transaction, migrating schema, or
// invoking AdoptEnrollmentScope.
func Attest(ctx context.Context, opts AttestOptions) (*Attestation, error) {
	return attestWithBeforePostMetadataHook(ctx, opts, nil)
}

func attestWithBeforePostMetadataHook(ctx context.Context, opts AttestOptions, beforePostMetadata func(absPath string)) (*Attestation, error) {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	att := &Attestation{
		SchemaVersion:      AttestationSchemaVersion,
		DrainID:            strings.TrimSpace(opts.DrainID),
		AttestedAt:         nowFn().UTC().Format(time.RFC3339Nano),
		LocalWorktreeLocks: []LocalLockDiagnostic{},
		PendingReleases:    []ReleaseDiagnostic{},
		PendingOutbox:      []OutboxDiagnostic{},
		Blockers:           []Blocker{},
	}

	if !uuidPattern.MatchString(att.DrainID) {
		att.addBlocker("invalid_drain_id", fmt.Sprintf("drain_id %q is not a valid UUID", att.DrainID), "")
	}
	rawPath := strings.TrimSpace(opts.StatePath)
	if rawPath == "" {
		att.addBlocker("state_db_missing", "state database path is empty", "")
		att.finalize()
		return att, nil
	}
	absPath, err := filepath.Abs(rawPath)
	if err != nil {
		att.addBlocker("state_db_unreadable", fmt.Sprintf("resolve state path: %v", err), "")
		att.finalize()
		return att, nil
	}
	info, err := os.Stat(absPath)
	if err != nil {
		att.StatePath = absPath
		att.DBMetadata.StatePath = absPath
		att.DBMetadata.ResidentLockPath = residentLockPath(absPath)
		if errors.Is(err, os.ErrNotExist) {
			att.addBlocker("state_db_missing", fmt.Sprintf("state database %s does not exist", absPath), "")
		} else {
			att.addBlocker("state_db_unreadable", fmt.Sprintf("stat state database %s: %v", absPath, err), "")
		}
		att.finalize()
		return att, nil
	}
	// Resolve symlinks to the canonical real path BEFORE deriving `-wal`, resident lock,
	// and IPC endpoint paths so a symlink alias in another directory can never bypass WAL
	// or running-serve detection.
	rawAbsPath := absPath
	if resolved, evalErr := filepath.EvalSymlinks(absPath); evalErr == nil && strings.TrimSpace(resolved) != "" {
		absPath = resolved
	} else if evalErr != nil {
		att.StatePath = absPath
		att.DBMetadata.StatePath = absPath
		att.DBMetadata.ResidentLockPath = residentLockPath(absPath)
		att.addBlocker("state_db_unreadable", fmt.Sprintf("resolve symlinks for %s: %v", absPath, evalErr), "")
		att.finalize()
		return att, nil
	}
	probePaths := []string{absPath}
	if rawAbsPath != absPath {
		probePaths = append(probePaths, rawAbsPath)
	}
	att.StatePath = absPath
	att.DBMetadata.StatePath = absPath
	att.DBMetadata.ResidentLockPath = residentLockPath(absPath)
	if info.IsDir() {
		att.addBlocker("state_db_unreadable", fmt.Sprintf("state database path %s is a directory", absPath), "")
		att.finalize()
		return att, nil
	}

	// Capture file metadata and resident-stopped status BEFORE opening SQLite so
	// read-only inspection can never create lock files or mutate DB timestamps.
	if err := captureFileMetadata(absPath, &att.DBMetadata); err != nil {
		att.addBlocker("state_db_unreadable", err.Error(), "")
		att.finalize()
		return att, nil
	}

	stopped, residentDetail := probeResidentStoppedPaths(ctx, probePaths)
	att.ResidentStopped = stopped
	if !stopped {
		att.addBlocker("resident_serve_running", residentDetail, "")
	}

	inspectSQLiteReadOnly(ctx, absPath, strings.TrimSpace(opts.ExpectedControlURL), att)
	if beforePostMetadata != nil {
		beforePostMetadata(absPath)
	}

	// Re-check both resident-stopped status AND file metadata after reading SQLite:
	// if serve started (acquiring the lock before writing boot generation) or any
	// writer modified DB/WAL concurrently during read, fail closed.
	postStopped, postResidentDetail := probeResidentStoppedPaths(ctx, probePaths)
	if !postStopped {
		att.ResidentStopped = false
		att.addBlocker("resident_serve_running", postResidentDetail, att.InstanceID)
	}
	var postMeta DBMetadata
	postMeta.StatePath = absPath
	postMeta.ResidentLockPath = att.DBMetadata.ResidentLockPath
	if err := captureFileMetadata(absPath, &postMeta); err != nil {
		att.addBlocker("state_db_unreadable", fmt.Sprintf("post-read metadata check failed: %v", err), "")
	} else if postMeta.StateSHA256 != att.DBMetadata.StateSHA256 ||
		postMeta.WALPresent != att.DBMetadata.WALPresent ||
		postMeta.WALSHA256 != att.DBMetadata.WALSHA256 ||
		postMeta.ChangeCounter != att.DBMetadata.ChangeCounter ||
		postMeta.ResidentLockPresent != att.DBMetadata.ResidentLockPresent ||
		postMeta.ResidentLockMtimeNano != att.DBMetadata.ResidentLockMtimeNano {
		att.addBlocker("state_db_mutated_during_attestation", "state.db, WAL, or resident lock changed while reading", att.InstanceID)
	}

	att.finalize()
	return att, nil
}

func residentLockPath(absStatePath string) string {
	return filepath.Join(filepath.Dir(absStatePath), "resident", "state.db.lock")
}

func probeResidentStoppedPaths(ctx context.Context, paths []string) (bool, string) {
	for _, p := range paths {
		if ok, detail := probeResidentStopped(ctx, p); !ok {
			return false, detail
		}
	}
	return true, ""
}

func probeResidentStopped(ctx context.Context, absStatePath string) (bool, string) {
	lockPath := residentLockPath(absStatePath)
	held, lockErr := oslock.ProbeHeld(lockPath)
	if lockErr != nil {
		return false, fmt.Sprintf("unable to verify resident lock %s: %v", lockPath, lockErr)
	}
	if held {
		return false, fmt.Sprintf("resident lock %s is held by a live symmetryd serve process", lockPath)
	}

	endpoint, err := localipc.Resolve(absStatePath, "serve")
	if err != nil {
		return false, fmt.Sprintf("resolve resident IPC endpoint: %v", err)
	}
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	health, healthErr := resident.CheckHealth(probeCtx, endpoint)
	if healthErr == nil {
		return false, fmt.Sprintf("resident symmetryd serve answered healthz (%s, pid %d, %s)", health.Status, health.PID, endpoint)
	}
	return true, ""
}

func captureFileMetadata(absStatePath string, meta *DBMetadata) error {
	stateDigest, stateSize, header, err := hashFileAndHeader(absStatePath)
	if err != nil {
		return fmt.Errorf("read state database %s: %w", absStatePath, err)
	}
	meta.StateSizeBytes = stateSize
	meta.StateSHA256 = stateDigest
	if len(header) >= 28 {
		meta.ChangeCounter = uint32(header[24])<<24 | uint32(header[25])<<16 | uint32(header[26])<<8 | uint32(header[27])
	}

	walPath := absStatePath + "-wal"
	if walInfo, walErr := os.Stat(walPath); walErr == nil {
		if walInfo.IsDir() {
			return fmt.Errorf("wal path %s is a directory", walPath)
		}
		walDigest, walSize, _, err := hashFileAndHeader(walPath)
		if err != nil {
			return fmt.Errorf("read wal file %s: %w", walPath, err)
		}
		meta.WALPresent = true
		meta.WALSizeBytes = walSize
		meta.WALSHA256 = walDigest
	} else if !errors.Is(walErr, os.ErrNotExist) {
		return fmt.Errorf("stat wal file %s: %w", walPath, walErr)
	}

	lockPath := meta.ResidentLockPath
	if lockInfo, lockErr := os.Stat(lockPath); lockErr == nil {
		meta.ResidentLockPresent = true
		meta.ResidentLockMtimeNano = strconv.FormatInt(lockInfo.ModTime().UTC().UnixNano(), 10)
	} else if !errors.Is(lockErr, os.ErrNotExist) {
		return fmt.Errorf("stat resident lock %s: %w", lockPath, lockErr)
	}
	return nil
}

func hashFileAndHeader(path string) (digestHex string, size int64, header []byte, err error) {
	file, err := os.Open(path)
	if err != nil {
		return "", 0, nil, err
	}
	defer file.Close()

	hasher := sha256.New()
	headerBuf := make([]byte, 100)
	n, readErr := io.ReadFull(file, headerBuf)
	if readErr != nil && !errors.Is(readErr, io.EOF) && !errors.Is(readErr, io.ErrUnexpectedEOF) {
		return "", 0, nil, readErr
	}
	header = headerBuf[:n]
	if n > 0 {
		_, _ = hasher.Write(header)
		size += int64(n)
	}
	copied, err := io.Copy(hasher, file)
	if err != nil {
		return "", 0, nil, err
	}
	size += copied
	return hex.EncodeToString(hasher.Sum(nil)), size, header, nil
}

func copyFileReadOnly(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	return errors.Join(copyErr, closeErr)
}

func inspectSQLiteReadOnly(ctx context.Context, absPath, expectedControlURL string, att *Attestation) {
	// Copy state.db and (if present) state.db-wal — deliberately NOT copying any
	// potentially stale or absent host -shm file — into a private ephemeral 0700
	// temp directory, then open the snapshot with query_only=ON. SQLite rebuilds
	// the ephemeral -shm index cleanly from the actual -wal frames, guaranteeing:
	// (1) zero filesystem side effects on the real daemon directory, and
	// (2) faithful observation of committed-but-uncheckpointed WAL frames even
	// when -shm is missing (crash/backup) or stale on disk.
	snapDir, err := os.MkdirTemp("", "symmetry-cutover-ro-*")
	if err != nil {
		att.addBlocker("state_db_unreadable", fmt.Sprintf("create read-only snapshot dir: %v", err), "")
		return
	}
	defer func() { _ = os.RemoveAll(snapDir) }()

	snapPath := filepath.Join(snapDir, "state.db")
	if err := copyFileReadOnly(absPath, snapPath); err != nil {
		att.addBlocker("state_db_unreadable", fmt.Sprintf("snapshot state.db for read-only inspection: %v", err), "")
		return
	}
	walSrc := absPath + "-wal"
	if _, statErr := os.Stat(walSrc); statErr == nil {
		if err := copyFileReadOnly(walSrc, snapPath+"-wal"); err != nil {
			att.addBlocker("state_db_unreadable", fmt.Sprintf("snapshot state.db-wal for read-only inspection: %v", err), "")
			return
		}
		if err := verifyWALIntegrity(snapPath + "-wal"); err != nil {
			att.addBlocker("state_db_wal_corrupt", fmt.Sprintf("uncheckpointed state.db-wal failed integrity verification: %v", err), "")
			return
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		att.addBlocker("state_db_unreadable", fmt.Sprintf("stat state.db-wal: %v", statErr), "")
		return
	}
	// Fail closed on a non-empty legacy rollback journal (-journal) from a crash or manual rollback-mode backup.
	journalSrc := absPath + "-journal"
	if jInfo, jErr := os.Stat(journalSrc); jErr == nil {
		if jInfo.IsDir() || jInfo.Size() > 0 {
			att.addBlocker("state_db_hot_journal", fmt.Sprintf("non-empty rollback journal %s exists (%d bytes); cannot prove unrecovered DB clean", journalSrc, jInfo.Size()), "")
			return
		}
	} else if !errors.Is(jErr, os.ErrNotExist) {
		att.addBlocker("state_db_unreadable", fmt.Sprintf("stat state.db-journal: %v", jErr), "")
		return
	}

	db, err := sql.Open("sqlite", sqlitecfg.SnapshotReadOnlyDSN(snapPath))
	if err != nil {
		att.addBlocker("state_db_corrupt", fmt.Sprintf("open sqlite read-only: %v", err), "")
		return
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	conn, err := db.Conn(ctx)
	if err != nil {
		att.addBlocker("state_db_corrupt", fmt.Sprintf("connect sqlite read-only: %v", err), "")
		return
	}
	defer conn.Close()

	// Verify file integrity and SQLite readability inside a single read-only snapshot.
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		att.addBlocker("state_db_corrupt", fmt.Sprintf("begin read-only transaction: %v", err), "")
		return
	}
	defer func() { _ = tx.Rollback() }()

	var quickCheck string
	if err := tx.QueryRowContext(ctx, `PRAGMA quick_check(1)`).Scan(&quickCheck); err != nil {
		att.addBlocker("state_db_corrupt", fmt.Sprintf("sqlite quick_check failed: %v", err), "")
		return
	}
	if quickCheck != "ok" {
		att.addBlocker("state_db_corrupt", fmt.Sprintf("sqlite quick_check returned %q", quickCheck), "")
		return
	}

	_ = tx.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&att.DBMetadata.JournalMode)
	_ = tx.QueryRowContext(ctx, `PRAGMA schema_version`).Scan(&att.DBMetadata.SchemaVersion)

	tables, err := existingTables(ctx, tx)
	if err != nil {
		att.addBlocker("state_db_corrupt", fmt.Sprintf("list sqlite tables: %v", err), "")
		return
	}

	if !tables["enrollment"] {
		att.addBlocker("enrollment_missing", "enrollment table does not exist in state.db", "")
	} else {
		inspectEnrollment(ctx, tx, expectedControlURL, att)
	}

	if !tables["worktree_releases"] {
		att.addBlocker("state_db_schema_incomplete", "required table worktree_releases is missing from state.db", att.InstanceID)
	} else {
		inspectWorktreeReleases(ctx, tx, att)
	}
	if !tables["local_worktree_locks"] {
		att.addBlocker("state_db_schema_incomplete", "required table local_worktree_locks is missing from state.db", att.InstanceID)
	} else {
		inspectLocalWorktreeLocks(ctx, tx, att)
	}
	if !tables["outbox"] {
		att.addBlocker("state_db_schema_incomplete", "required table outbox is missing from state.db", att.InstanceID)
	} else {
		inspectOutbox(ctx, tx, att)
	}
	if tables["meta"] {
		var bootGen string
		if err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'serve_boot_generation'`).Scan(&bootGen); err == nil {
			att.DBMetadata.ServeBootGeneration = strings.TrimSpace(bootGen)
		}
	}
}

func existingTables(ctx context.Context, tx *sql.Tx) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'table'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tables := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		tables[name] = true
	}
	return tables, rows.Err()
}

func tableColumns(ctx context.Context, tx *sql.Tx, table string) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols := make(map[string]bool)
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			return nil, err
		}
		cols[name] = true
	}
	return cols, rows.Err()
}

func inspectEnrollment(ctx context.Context, tx *sql.Tx, expectedControlURL string, att *Attestation) {
	cols, err := tableColumns(ctx, tx, "enrollment")
	if err != nil {
		att.addBlocker("state_db_corrupt", fmt.Sprintf("inspect enrollment columns: %v", err), "")
		return
	}
	if !cols["instance_id"] || !cols["control_url"] {
		att.addBlocker("enrollment_corrupt", "enrollment table is missing required instance_id/control_url columns", "")
		return
	}
	hasScope := cols["scope"]

	var instanceID, controlURL, storedScope string
	if hasScope {
		err = tx.QueryRowContext(ctx, `SELECT instance_id, control_url, scope FROM enrollment WHERE id = 1`).
			Scan(&instanceID, &controlURL, &storedScope)
	} else {
		err = tx.QueryRowContext(ctx, `SELECT instance_id, control_url FROM enrollment WHERE id = 1`).
			Scan(&instanceID, &controlURL)
	}
	if errors.Is(err, sql.ErrNoRows) {
		att.addBlocker("enrollment_missing", "enrollment row (id = 1) is absent", "")
		return
	}
	if err != nil {
		att.addBlocker("enrollment_corrupt", fmt.Sprintf("read enrollment row: %v", err), "")
		return
	}

	// Compare EXACT raw persisted values (never TrimSpace) so pre-recover inspection
	// matches Store.AdoptEnrollmentScope byte-for-byte: trailing whitespace in stored
	// scope would trigger AdoptEnrollmentScope table deletion during `symmetryd recover`!
	att.InstanceID = instanceID
	att.ControlURL = controlURL
	att.StoredScope = storedScope
	if att.InstanceID == "" || strings.TrimSpace(att.InstanceID) != att.InstanceID {
		att.addBlocker("enrollment_invalid", fmt.Sprintf("enrollment.instance_id %q is empty or has surrounding whitespace", att.InstanceID), "")
		return
	}
	if att.ControlURL == "" || strings.TrimSpace(att.ControlURL) != att.ControlURL {
		att.addBlocker("enrollment_invalid", fmt.Sprintf("enrollment.control_url %q is empty or has surrounding whitespace", att.ControlURL), att.InstanceID)
		return
	}
	expectedScope := state.EnrollmentScope(att.ControlURL, att.InstanceID)
	att.ExpectedScope = expectedScope

	if !hasScope || att.StoredScope == "" {
		att.addBlocker(
			"enrollment_scope_empty",
			fmt.Sprintf("enrollment.scope is empty (expected %s); do NOT run symmetryd recover before backing up and inspecting SQLite", expectedScope),
			att.InstanceID,
		)
	} else if att.StoredScope != expectedScope {
		att.addBlocker(
			"enrollment_scope_mismatch",
			fmt.Sprintf("enrollment.scope %q does not match EnrollmentScope(%q, %q) = %q", att.StoredScope, att.ControlURL, att.InstanceID, expectedScope),
			att.InstanceID,
		)
	} else {
		att.ScopeVerified = true
	}

	if expectedControlURL != "" && normalizeControlURL(att.ControlURL) != normalizeControlURL(expectedControlURL) {
		att.addBlocker(
			"control_url_mismatch",
			fmt.Sprintf("enrolled control_url %q does not match expected %q", att.ControlURL, expectedControlURL),
			att.InstanceID,
		)
	}
}

func inspectWorktreeReleases(ctx context.Context, tx *sql.Tx, att *Attestation) {
	cols, err := tableColumns(ctx, tx, "worktree_releases")
	if err != nil {
		att.addBlocker("state_db_corrupt", fmt.Sprintf("inspect worktree_releases columns: %v", err), att.InstanceID)
		return
	}

	selectLaunch := "''"
	if cols["launch_id"] {
		selectLaunch = "launch_id"
	}
	selectReceipt := "''"
	if cols["receipt_id"] {
		selectReceipt = "receipt_id"
	}
	selectReady := "1"
	if cols["ready_for_release"] {
		selectReady = "ready_for_release"
	}

	query := fmt.Sprintf(`
SELECT worktree_id, owner_run_id, %s, %s, COALESCE(%s, 0), acknowledged_at
FROM worktree_releases
WHERE acknowledged_at IS NULL OR TRIM(acknowledged_at) = '' OR COALESCE(%s, 0) != 1
ORDER BY worktree_id ASC, owner_run_id ASC`, selectLaunch, selectReceipt, selectReady, selectReady)

	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		att.addBlocker("state_db_corrupt", fmt.Sprintf("query worktree_releases: %v", err), att.InstanceID)
		return
	}
	defer rows.Close()

	for rows.Next() {
		var item ReleaseDiagnostic
		var ack sql.NullString
		if err := rows.Scan(
			&item.WorktreeID,
			&item.OwnerRunID,
			&item.LaunchID,
			&item.ReceiptID,
			&item.ReadyForRelease,
			&ack,
		); err != nil {
			att.addBlocker("state_db_corrupt", fmt.Sprintf("scan worktree_releases: %v", err), att.InstanceID)
			return
		}
		item.Acknowledged = ack.Valid && strings.TrimSpace(ack.String) != ""
		if !item.Acknowledged {
			att.Counts.UnacknowledgedReleases++
		}
		if item.ReadyForRelease != 1 {
			att.Counts.EvidencePendingReleases++
		}
		att.PendingReleases = append(att.PendingReleases, item)
	}
	if err := rows.Err(); err != nil {
		att.addBlocker("state_db_corrupt", fmt.Sprintf("iterate worktree_releases: %v", err), att.InstanceID)
		return
	}

	if att.Counts.UnacknowledgedReleases > 0 {
		att.addBlocker(
			"pending_worktree_releases",
			fmt.Sprintf("%d unacknowledged worktree_releases row(s) present", att.Counts.UnacknowledgedReleases),
			att.InstanceID,
		)
	}
	if att.Counts.EvidencePendingReleases > 0 {
		att.addBlocker(
			"evidence_pending_worktree_releases",
			fmt.Sprintf("%d worktree_releases row(s) have ready_for_release != 1", att.Counts.EvidencePendingReleases),
			att.InstanceID,
		)
	}
}

func inspectLocalWorktreeLocks(ctx context.Context, tx *sql.Tx, att *Attestation) {
	cols, err := tableColumns(ctx, tx, "local_worktree_locks")
	if err != nil {
		att.addBlocker("state_db_corrupt", fmt.Sprintf("inspect local_worktree_locks columns: %v", err), att.InstanceID)
		return
	}

	selectLaunchID := "''"
	if cols["launch_id"] {
		selectLaunchID = "launch_id"
	}
	selectLaunchState := "''"
	if cols["launch_state"] {
		selectLaunchState = "launch_state"
	}
	selectState := "''"
	if cols["state"] {
		selectState = "state"
	}

	query := fmt.Sprintf(`
SELECT worktree_id, owner_run_id, owner_session_id, %s, %s, %s
FROM local_worktree_locks
ORDER BY worktree_id ASC`, selectLaunchID, selectLaunchState, selectState)

	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		att.addBlocker("state_db_corrupt", fmt.Sprintf("query local_worktree_locks: %v", err), att.InstanceID)
		return
	}
	defer rows.Close()

	for rows.Next() {
		var item LocalLockDiagnostic
		if err := rows.Scan(
			&item.WorktreeID,
			&item.OwnerRunID,
			&item.OwnerSessionID,
			&item.LaunchID,
			&item.LaunchState,
			&item.State,
		); err != nil {
			att.addBlocker("state_db_corrupt", fmt.Sprintf("scan local_worktree_locks: %v", err), att.InstanceID)
			return
		}
		att.Counts.LocalWorktreeLocks++
		att.LocalWorktreeLocks = append(att.LocalWorktreeLocks, item)
	}
	if err := rows.Err(); err != nil {
		att.addBlocker("state_db_corrupt", fmt.Sprintf("iterate local_worktree_locks: %v", err), att.InstanceID)
		return
	}

	if att.Counts.LocalWorktreeLocks > 0 {
		parts := make([]string, 0, len(att.LocalWorktreeLocks))
		for _, lock := range att.LocalWorktreeLocks {
			parts = append(parts, fmt.Sprintf("%s(run=%s,launch_state=%s,state=%s)", lock.WorktreeID, lock.OwnerRunID, lock.LaunchState, lock.State))
		}
		att.addBlocker(
			"local_worktree_locks_present",
			fmt.Sprintf("%d local_worktree_locks row(s) present: %s", att.Counts.LocalWorktreeLocks, strings.Join(parts, ", ")),
			att.InstanceID,
		)
	}
}

func inspectOutbox(ctx context.Context, tx *sql.Tx, att *Attestation) {
	rows, err := tx.QueryContext(ctx, `
SELECT id, kind, created_at, attempts
FROM outbox
WHERE acked_at IS NULL OR TRIM(acked_at) = ''
ORDER BY created_at ASC, id ASC`)
	if err != nil {
		att.addBlocker("state_db_corrupt", fmt.Sprintf("query outbox: %v", err), att.InstanceID)
		return
	}
	defer rows.Close()

	for rows.Next() {
		var item OutboxDiagnostic
		if err := rows.Scan(&item.ID, &item.Kind, &item.CreatedAt, &item.Attempts); err != nil {
			att.addBlocker("state_db_corrupt", fmt.Sprintf("scan outbox: %v", err), att.InstanceID)
			return
		}
		att.Counts.UnacknowledgedOutbox++
		att.PendingOutbox = append(att.PendingOutbox, item)
	}
	if err := rows.Err(); err != nil {
		att.addBlocker("state_db_corrupt", fmt.Sprintf("iterate outbox: %v", err), att.InstanceID)
		return
	}

	if att.Counts.UnacknowledgedOutbox > 0 {
		att.addBlocker(
			"pending_outbox_effects",
			fmt.Sprintf("%d unacknowledged outbox row(s) present", att.Counts.UnacknowledgedOutbox),
			att.InstanceID,
		)
	}
}

func (a *Attestation) addBlocker(code, detail, instanceID string) {
	a.Blockers = append(a.Blockers, Blocker{
		Code:       code,
		Detail:     detail,
		InstanceID: instanceID,
	})
}

func (a *Attestation) finalize() {
	a.DBMetadata.Fingerprint = computeDBMetadataFingerprint(a.DBMetadata)
	sort.SliceStable(a.Blockers, func(i, j int) bool {
		if a.Blockers[i].Code != a.Blockers[j].Code {
			return a.Blockers[i].Code < a.Blockers[j].Code
		}
		return a.Blockers[i].Detail < a.Blockers[j].Detail
	})
	a.Passed = len(a.Blockers) == 0 &&
		a.ScopeVerified &&
		a.ResidentStopped &&
		a.Counts.UnacknowledgedReleases == 0 &&
		a.Counts.EvidencePendingReleases == 0 &&
		a.Counts.LocalWorktreeLocks == 0 &&
		a.Counts.UnacknowledgedOutbox == 0
	a.AttestationDigest = computeAttestationDigest(*a)
}

func computeDBMetadataFingerprint(meta DBMetadata) string {
	copyMeta := meta
	copyMeta.Fingerprint = ""
	raw, _ := json.Marshal(copyMeta)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func computeAttestationDigest(att Attestation) string {
	copyAtt := att
	copyAtt.AttestationDigest = ""
	raw, _ := json.Marshal(copyAtt)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// VerifyAttestationDigest checks that an attestation JSON payload has not been altered
// after generation.
func VerifyAttestationDigest(att Attestation) bool {
	if att.AttestationDigest == "" || att.DBMetadata.Fingerprint == "" {
		return false
	}
	if computeDBMetadataFingerprint(att.DBMetadata) != att.DBMetadata.Fingerprint {
		return false
	}
	return computeAttestationDigest(att) == att.AttestationDigest
}

// NormalizeControlURL canonicalizes scheme/host/trailing-slash for deterministic comparisons.
func normalizeControlURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return strings.TrimRight(trimmed, "/")
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	parsed.Host = strings.ToLower(parsed.Host)
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	return parsed.String()
}
