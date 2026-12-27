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
	"sync"
	"sync/atomic"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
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
	custody    *scrubRegistry
	// refs counts live holders of a resident-owned runtime. The resident daemon
	// creates the single instance; every command that opens it receives another
	// reference and the store closes only after the last holder releases.
	refs atomic.Int32
	// preferMu guards the in-memory poster preference fallback shared by
	// concurrent workrooms in the resident process.
	preferMu sync.Mutex
	// prReviewPreferReadback alternates `prefer=readback` / `prefer=fresh` across
	// consecutive Mode 3 poster polls at limit=1 so transient errors never starve the other queue (R3-P1-01).
	prReviewPreferReadback bool
	// collectorLocks serializes each collector source's lifecycle across every
	// engine this resident process builds: background collection and on-demand
	// `collect --once` can never upload or advance the same source concurrently.
	collectorLocksMu sync.Mutex
	collectorLocks   *collector.SourceLockSet
}

// collectorSourceLocks returns the process-wide collector source lock set,
// creating it on first use so every engine built from this runtime shares it.
func (r *daemonRuntime) collectorSourceLocks() *collector.SourceLockSet {
	if r == nil {
		return nil
	}
	r.collectorLocksMu.Lock()
	defer r.collectorLocksMu.Unlock()
	if r.collectorLocks == nil {
		r.collectorLocks = collector.NewSourceLockSet()
	}
	return r.collectorLocks
}

// runtimeContextKey binds the resident-owned runtime to every command it
// executes, so a handler never opens a second writer of the same database.
type runtimeContextKey struct{}

func withRuntime(ctx context.Context, runtime *daemonRuntime) context.Context {
	return context.WithValue(ctx, runtimeContextKey{}, runtime)
}

func boundRuntime(ctx context.Context) (*daemonRuntime, bool) {
	if ctx == nil {
		return nil, false
	}
	bound, ok := ctx.Value(runtimeContextKey{}).(*daemonRuntime)
	return bound, ok && bound != nil
}

func openRuntime(ctx context.Context) (*daemonRuntime, error) {
	return openRuntimeAt(ctx, "")
}

// openRuntimeAt opens (or references) the runtime for an explicit state path.
// Inside `symmetryd serve` this returns the resident owner's single runtime; a
// command that names a different state database fails closed instead of opening
// a competing writer.
func openRuntimeAt(ctx context.Context, statePath string) (*daemonRuntime, error) {
	if bound, ok := boundRuntime(ctx); ok {
		return bound.retain(statePath)
	}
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
	custody := processScrubRegistry
	custody.bindActiveRunIDs(activeRunIDsLoader(store))
	// The durable instance credential is itself a bearer secret; preload it
	// alongside every active or recently rotated team credential the resident
	// registry still holds.
	initialSecrets := []string{token}
	initialSecrets = append(initialSecrets, custody.ActiveValues()...)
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

	runtime := &daemonRuntime{
		client:     client,
		store:      store,
		enrollment: enrollment,
		token:      token,
		boundary:   boundary,
		custody:    custody,
	}
	runtime.refs.Store(1)
	return runtime, nil
}

// retain returns the resident runtime with one more reference. A command that
// names another state database is rejected instead of opening a second writer.
func (r *daemonRuntime) retain(statePath string) (*daemonRuntime, error) {
	if r == nil || r.store == nil {
		return nil, errors.New("resident runtime is unavailable")
	}
	if statePath != "" && !sameStatePath(statePath, r.store.Path()) {
		return nil, fmt.Errorf("state database %q is owned by the running symmetryd serve (%q); run this command against that state or stop serve", statePath, r.store.Path())
	}
	r.refs.Add(1)
	return r, nil
}

func sameStatePath(first, second string) bool {
	left, err := filepath.Abs(first)
	if err != nil {
		return false
	}
	right, err := filepath.Abs(second)
	if err != nil {
		return false
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(left, right)
	}
	return left == right
}

func (r *daemonRuntime) close() error {
	if r == nil || r.store == nil {
		return nil
	}
	remaining := r.refs.Add(-1)
	if remaining > 0 {
		return nil
	}
	if remaining < 0 {
		r.refs.Store(0)
		return nil
	}
	return r.store.Close()
}

func (r *daemonRuntime) prReviewPrefer() bool {
	r.preferMu.Lock()
	defer r.preferMu.Unlock()
	return r.prReviewPreferReadback
}

func (r *daemonRuntime) setPRReviewPrefer(value bool) {
	r.preferMu.Lock()
	r.prReviewPreferReadback = value
	r.preferMu.Unlock()
}

func (r *daemonRuntime) instanceID() string { return r.enrollment.InstanceID }

// registerTeamSecret records a decrypted team_credential in the resident
// process's scrubbing registry so every concurrent command redacts exact
// occurrences of active or recently rotated team credentials without persisting
// plaintext secrets to SQLite, a log, or a custody file.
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
		r.custody.RecordForRun(runID, []string{secretValue}, teamScrubRegistryTTL)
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
// exact-match values from the resident scrub registry into this runtime's boundary.
func (r *daemonRuntime) refreshScrubRegistry() error {
	if r == nil || r.boundary == nil {
		return egress.ErrUnavailable
	}
	values := make([]string, 0, 8)
	if r.token != "" {
		values = append(values, r.token)
	}
	if r.custody != nil {
		values = append(values, r.custody.ActiveValues()...)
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

// journalPreScrubbedOutbox persists one payload that already passed through the
// mandatory egress boundary without re-scrubbing, so the journaled bytes stay
// byte-for-byte identical to the body sent on the initial attempt and replay.
func (r *daemonRuntime) journalPreScrubbedOutbox(ctx context.Context, id, kind string, payload []byte) error {
	if r == nil || r.boundary == nil || r.store == nil {
		return egress.ErrUnavailable
	}
	return r.store.EnqueuePreScrubbedOutbox(ctx, state.OutboxItem{ID: id, Kind: kind, Payload: payload})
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
