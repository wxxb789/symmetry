package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/config"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/egress"
	"github.com/wxxb789/symmetry/daemon/internal/harnesssync"
	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
	"github.com/wxxb789/symmetry/daemon/internal/secrets"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

// daemonRuntime binds the durable store, the Control client, and the single
// mandatory scrubbing boundary every content-bearing egress path writes through.
type daemonRuntime struct {
	client     *control.Client
	store      *state.Store
	enrollment *state.Enrollment
	token      string
	boundary   *egress.Boundary
	custody    *scrubCustody
	// prReviewPreferReadback alternates `prefer=readback` / `prefer=fresh` across
	// consecutive Mode 3 poster polls at limit=1 so transient errors never starve the other queue (R3-P1-01).
	prReviewPreferReadback bool
}

func openRuntime(ctx context.Context) (*daemonRuntime, error) {
	return openRuntimeAt(ctx, "")
}

// openRuntimeAt opens the runtime against an explicit state path, used by
// recovery so it replays effects from the database it was pointed at.
func openRuntimeAt(ctx context.Context, statePath string) (*daemonRuntime, error) {
	loaded, err := config.Load()
	if err != nil {
		return nil, err
	}
	if statePath != "" {
		loaded.StatePath = statePath
	}

	store, err := state.Open(loaded.StatePath)
	if err != nil {
		return nil, err
	}

	enrollment, err := store.Enrollment(ctx)
	if err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("read enrollment: %w", err)
	}
	if enrollment == nil {
		_ = store.Close()
		return nil, errors.New("daemon is not enrolled")
	}
	if err := store.AdoptEnrollmentScope(ctx, enrollment.Scope()); err != nil {
		_ = store.Close()
		return nil, err
	}

	client, err := control.New(loaded.ControlURL)
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	if strings.TrimRight(loaded.ControlURL, "/") != strings.TrimRight(enrollment.ControlURL, "/") {
		_ = store.Close()
		return nil, fmt.Errorf("control URL %q does not match enrolled control URL %q", loaded.ControlURL, enrollment.ControlURL)
	}

	token, err := enrollmentToken(ctx, enrollment)
	if err != nil {
		_ = store.Close()
		return nil, err
	}

	boundary := egress.New(scrubber.NewRegistry())
	if boundary == nil {
		_ = store.Close()
		return nil, egress.ErrUnavailable
	}
	custody, err := openScrubCustody(loaded.StatePath, enrollment.Scope(), token)
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	custody.activeRunIDs = activeRunIDsLoader(store)
	// The durable instance credential is itself a bearer secret; preload it
	// alongside any active/recent team credentials from the runtime scrub custody.
	// Fail closed if the custody file exists on disk and cannot be decrypted/parsed.
	initialSecrets := []string{token}
	activeTeamSecrets, err := custody.ActiveValues()
	if err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("load runtime scrub custody: %w", err)
	}
	initialSecrets = append(initialSecrets, activeTeamSecrets...)
	if err := boundary.Register(initialSecrets); err != nil {
		_ = store.Close()
		return nil, err
	}
	client.SetScrubber(func(raw []byte) ([]byte, error) {
		scrubbed, _, err := boundary.Envelope(raw)
		return scrubbed, err
	})
	// Enforce the scrubbing boundary structurally on every outbox insertion
	// through this runtime's store so raw bytes cannot bypass scrubbing.
	store.SetOutboxScrubber(func(raw []byte) ([]byte, error) {
		if scrubbed, _, err := boundary.Envelope(raw); err == nil {
			return scrubbed, nil
		}
		scrubbed, _, err := boundary.StructuredPayload(raw)
		return scrubbed, err
	})

	return &daemonRuntime{
		client:     client,
		store:      store,
		enrollment: enrollment,
		token:      token,
		boundary:   boundary,
		custody:    custody,
	}, nil
}

func (r *daemonRuntime) close() error {
	if r == nil || r.store == nil {
		return nil
	}
	return r.store.Close()
}

func (r *daemonRuntime) instanceID() string { return r.enrollment.InstanceID }

// registerTeamSecret records a decrypted team_credential in both this runtime's
// in-memory scrubbing boundary and the encrypted owner-only runtime scrub
// custody so concurrent and separately invoked collector passes redact exact
// occurrences of active/recently-rotated team credentials without persisting
// plaintext secrets to SQLite or logs.
func (r *daemonRuntime) registerTeamSecret(secretValue string) error {
	return r.registerTeamSecretForRun("", secretValue)
}

// registerTeamSecretForRun records a decrypted team_credential pinned to a
// specific runID so it is protected from TTL/cap eviction while the run's
// local writer lock remains active.
func (r *daemonRuntime) registerTeamSecretForRun(runID, secretValue string) error {
	if r == nil || r.boundary == nil {
		return egress.ErrUnavailable
	}
	if secretValue == "" {
		return errors.New("team secret value is empty")
	}
	if r.custody != nil {
		if err := r.custody.RecordForRun(runID, []string{secretValue}, teamScrubCustodyTTL); err != nil {
			return fmt.Errorf("record team credential in scrub custody: %w", err)
		}
	}
	return r.refreshScrubRegistry()
}

func activeRunIDsLoader(store *state.Store) func() (map[string]struct{}, error) {
	if store == nil {
		return nil
	}
	return func() (map[string]struct{}, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		locks, err := store.WorktreeLocks(ctx)
		if err != nil {
			return nil, err
		}
		if len(locks) == 0 {
			return nil, nil
		}
		active := make(map[string]struct{}, len(locks))
		for _, lock := range locks {
			if lock.OwnerRunID != "" && lock.LaunchState != state.LaunchStateStopped {
				active[lock.OwnerRunID] = struct{}{}
			}
		}
		return active, nil
	}
}

// refreshScrubRegistry reloads active and recently rotated team credential
// exact-match values from runtime scrub custody into this runtime's boundary.
func (r *daemonRuntime) refreshScrubRegistry() error {
	if r == nil || r.boundary == nil {
		return egress.ErrUnavailable
	}
	values := make([]string, 0, 8)
	if r.token != "" {
		values = append(values, r.token)
	}
	if r.custody != nil {
		active, err := r.custody.ActiveValues()
		if err != nil {
			return err
		}
		values = append(values, active...)
	}
	if len(values) == 0 {
		return nil
	}
	return r.boundary.Register(values)
}

// scrubStructured routes one complete HTTP transport envelope through the
// mandatory schema-preserving boundary. A missing boundary is an error, never a
// raw passthrough. Unlike ScrubStructuredPayload, Envelope never collapses a
// valid >16 KiB JSON object envelope into a bare JSON string placeholder.
func (r *daemonRuntime) scrubStructured(raw []byte) ([]byte, error) {
	if r == nil || r.boundary == nil {
		return nil, egress.ErrUnavailable
	}
	scrubbed, _, err := r.boundary.Envelope(raw)
	if err != nil {
		return nil, err
	}
	return scrubbed, nil
}

// scrubText routes one prose/diff/patch field through the mandatory boundary
// before local persistence or emission.
func (r *daemonRuntime) scrubText(raw []byte) ([]byte, error) {
	if r == nil || r.boundary == nil {
		return nil, egress.ErrUnavailable
	}
	scrubbed, _, err := r.boundary.Text(raw)
	if err != nil {
		return nil, err
	}
	return scrubbed, nil
}

// journalOutbox persists one scrubbed effect before any HTTP attempt.
func (r *daemonRuntime) journalOutbox(ctx context.Context, id, kind string, payload []byte) error {
	if r == nil || r.boundary == nil {
		return egress.ErrUnavailable
	}
	return r.boundary.EnqueueOutbox(ctx, r.store, id, kind, payload)
}

// journalCanonicalOutboxPair scrubs each payload ONCE through the mandatory
// boundary, atomically persists both exact scrubbed byte slices into SQLite in
// one transaction, and returns those exact canonical byte slices so initial HTTP
// send and replay send byte-for-byte identical payloads (P1-06, P1-09).
func (r *daemonRuntime) journalCanonicalOutboxPair(
	ctx context.Context,
	id1, kind1 string, raw1 []byte,
	id2, kind2 string, raw2 []byte,
) ([]byte, []byte, error) {
	if r == nil || r.boundary == nil {
		return nil, nil, egress.ErrUnavailable
	}
	s1, err := r.scrubStructured(raw1)
	if err != nil {
		return nil, nil, err
	}
	s2, err := r.scrubStructured(raw2)
	if err != nil {
		return nil, nil, err
	}
	if err := r.store.EnqueuePreScrubbedOutboxPair(ctx,
		state.OutboxItem{ID: id1, Kind: kind1, Payload: s1},
		state.OutboxItem{ID: id2, Kind: kind2, Payload: s2},
	); err != nil {
		return nil, nil, err
	}
	return s1, s2, nil
}

// enrollmentToken verifies the persisted keychain reference and token digest
// before the daemon presents itself to Control.
func enrollmentToken(ctx context.Context, enrollment *state.Enrollment) (string, error) {
	if enrollment.SecretRef == "" {
		return "", errors.New("enrollment predates the keychain; re-run symmetryd enroll")
	}
	expected := secrets.Ref(enrollment.ControlURL, enrollment.InstanceID)
	if enrollment.SecretRef != expected {
		return "", fmt.Errorf("enrollment secret ref %q does not match bound ref", enrollment.SecretRef)
	}

	token, found, err := secrets.Default().Get(ctx, enrollment.SecretRef)
	if err != nil {
		return "", fmt.Errorf("read instance credential: %w", err)
	}
	if !found {
		return "", errors.New("instance credential is missing from the OS credential store; re-run symmetryd enroll")
	}
	digest := sha256.Sum256([]byte(token))
	if !bytes.Equal(digest[:], enrollment.TokenSHA256) {
		return "", errors.New("instance credential does not match the enrolled identity")
	}
	return token, nil
}

// harnessDataRoot resolves the Symmetry-owned harness directory.
func harnessDataRoot() (string, error) {
	if explicit := strings.TrimSpace(os.Getenv("SYMMETRY_DATA_DIR")); explicit != "" {
		return explicit, nil
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); xdg != "" {
		return filepath.Join(xdg, "symmetry"), nil
	}
	if runtime.GOOS == "windows" {
		if local := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); local != "" {
			return filepath.Join(local, "Symmetry"), nil
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", errors.New("cannot resolve a harness data directory: set XDG_DATA_HOME or SYMMETRY_DATA_DIR")
	}
	return filepath.Join(home, ".local", "share", "symmetry"), nil
}

// harnessEngine builds a harnesssync engine bound to the daemon's durable
// approval set and to the exact enrollment namespace, so a replacement
// enrollment can never project the previous one's managed roots.
func harnessEngine(ctx context.Context, store *state.Store, enrollment *state.Enrollment, now func() time.Time) (*harnesssync.Engine, error) {
	if enrollment == nil {
		return nil, errors.New("harness engine requires an enrollment namespace")
	}
	root, err := harnessDataRoot()
	if err != nil {
		return nil, err
	}
	namespace := enrollment.Scope()

	approvals, err := store.Approvals(ctx)
	if err != nil {
		return nil, fmt.Errorf("read approvals: %w", err)
	}
	records := make([]harnesssync.ExecutableApprovalRecord, 0, len(approvals))
	for _, approval := range approvals {
		records = append(records, harnesssync.ExecutableApprovalRecord{
			ArtifactID:       approval.ArtifactID,
			ContentSHA256:    approval.ContentSHA256,
			ApprovedByUserID: approval.ApprovedByUserID,
			ApprovedAt:       approval.ApprovedAt,
		})
	}

	return &harnesssync.Engine{
		ManagedRoot: filepath.Join(root, "harness", namespace),
		BundleRoot:  filepath.Join(root, "bundles", namespace),
		Approvals:   records,
		Now:         now,
	}, nil
}

func utcNow() time.Time { return time.Now().UTC() }
