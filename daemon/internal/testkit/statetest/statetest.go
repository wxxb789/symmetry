// Package statetest provides a real state.Store for tests. It is test
// infrastructure and must not be imported by production code.
package statetest

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/testkit"
	"github.com/wxxb789/symmetry/daemon/internal/worktreeid"
)

// The instance identity and token saved by Enroll.
const (
	InstanceID    = "0193ad10-0000-7000-8000-000000000001"
	InstanceToken = "instance-token"
)

// Open returns a store with a fresh schema in its own temporary directory. The
// store creates that directory, so it is private whatever the temp root grants
// and whatever the umask.
func Open(t testing.TB) *state.Store {
	t.Helper()
	return OpenAt(t, filepath.Join(testkit.PrivateTempDir(t), "private", "state.db"))
}

// OpenAt opens the store at path, for example to restart over store.Path()
// after closing it. An identity outbox scrubber is bound; tests of the
// scrubbing boundary replace it with SetOutboxScrubber.
func OpenAt(t testing.TB, path string) *state.Store {
	t.Helper()
	store, err := state.Open(path)
	if err != nil {
		t.Fatalf("open state store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.SetOutboxScrubber(func(payload []byte) ([]byte, error) { return payload, nil })
	return store
}

// Enroll saves an enrollment for InstanceID against controlURL, which also
// binds its scope on store.
func Enroll(t testing.TB, store *state.Store, controlURL string) state.Enrollment {
	t.Helper()
	digest := sha256.Sum256([]byte(InstanceToken))
	enrollment := state.Enrollment{
		InstanceID:   InstanceID,
		SecretRef:    "test-secret",
		TokenSHA256:  digest[:],
		ExpiresAt:    time.Now().UTC().Add(24 * time.Hour),
		ControlURL:   controlURL,
		InstanceKind: "personal",
		EnrolledAt:   time.Now().UTC(),
	}
	if err := store.SaveEnrollment(context.Background(), enrollment); err != nil {
		t.Fatalf("save enrollment: %v", err)
	}
	return enrollment
}

// RegisterWorktree registers the physical worktree at dir.
func RegisterWorktree(t testing.TB, store *state.Store, dir string) worktreeid.Identity {
	t.Helper()
	ctx := context.Background()
	identity, err := worktreeid.Resolve(ctx, dir)
	if err != nil {
		t.Fatalf("resolve worktree: %v", err)
	}
	if err := store.RegisterWorktree(ctx, state.Worktree{
		WorktreeID:       identity.WorktreeID,
		Toplevel:         identity.Toplevel,
		GitDir:           identity.GitDir,
		ToplevelFSID:     identity.ToplevelFSID,
		GitDirFSID:       identity.GitDirFSID,
		GitCommonDirFSID: identity.CommonDirFSID,
		DisplayPath:      identity.Toplevel,
	}); err != nil {
		t.Fatalf("register worktree: %v", err)
	}
	return identity
}

// RegisterSyntheticWorktree registers a worktree whose physical identity derives
// from its id, for tests that need a registry row but no Git repository.
func RegisterSyntheticWorktree(t testing.TB, store *state.Store, id, toplevel string) {
	t.Helper()
	if err := store.RegisterWorktree(context.Background(), state.Worktree{
		WorktreeID:   id,
		Toplevel:     toplevel,
		GitDir:       toplevel,
		GitDirFSID:   "git-dir:" + id,
		ToplevelFSID: "toplevel:" + id,
	}); err != nil {
		t.Fatalf("register worktree: %v", err)
	}
}

// StopWriter takes an admitted writer through launch to the journaled Stop Proof
// release.
func StopWriter(t testing.TB, store *state.Store, release state.WorktreeRelease) {
	t.Helper()
	ctx := context.Background()
	if err := store.SetWriterLaunch(ctx, release.WorktreeID, release.OwnerRunID, release.ClaimID, true); err != nil {
		t.Fatalf("set writer launch: %v", err)
	}
	if err := store.RecordWriterStop(ctx, release); err != nil {
		t.Fatalf("record writer stop: %v", err)
	}
}

// AdmitWriter leaves the durable state of a successful writer admission of
// runID: the journal is reserved and bound, and journal.WorktreeID (which must
// be registered) holds the Writer Lock. Empty ClaimID, WorkroomID, Selection and
// Body are filled in; the completed journal is returned.
func AdmitWriter(t testing.TB, store *state.Store, journal state.AdmissionJournal, runID string) state.AdmissionJournal {
	t.Helper()
	ctx := context.Background()
	if journal.ClaimID == "" {
		journal.ClaimID = uuid.Must(uuid.NewV7()).String()
	}
	if journal.WorkroomID == "" {
		journal.WorkroomID = uuid.Must(uuid.NewV7()).String()
	}
	if journal.Selection == "" {
		journal.Selection = journal.ClaimID
	}
	if journal.Body == nil {
		body, err := json.Marshal(map[string]string{"claim_id": journal.ClaimID, "local_worktree_id": journal.WorktreeID})
		if err != nil {
			t.Fatal(err)
		}
		journal.Body = body
	}
	reserved, err := store.ReserveAdmission(ctx, journal)
	if err != nil {
		t.Fatalf("reserve admission: %v", err)
	}
	if err := store.BindAdmission(ctx, reserved, runID, true, nil); err != nil {
		t.Fatalf("bind admission: %v", err)
	}
	reserved.RunID = runID
	return reserved
}
