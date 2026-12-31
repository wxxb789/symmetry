package agentswitch

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/testkit/gitrepo"
)

// failingMarkerJournal breaks the destination after the pre-mutation record, so
// the import rolls back, and then refuses to persist rollback_completed.
type failingMarkerJournal struct {
	breakDestination func()
	payload          []byte
}

func (j *failingMarkerJournal) SaveRelayRecoveryJournal(_ context.Context, _ string, payload []byte) error {
	var journal RelayRecoveryJournal
	if err := json.Unmarshal(payload, &journal); err != nil {
		return err
	}
	if journal.RollbackCompleted {
		return errors.New("state store is read-only")
	}
	j.payload = payload
	j.breakDestination()
	return nil
}

func (j *failingMarkerJournal) RelayRecoveryJournal(context.Context, string) ([]byte, bool, error) {
	return j.payload, j.payload != nil, nil
}

func (j *failingMarkerJournal) DeleteRelayRecoveryJournal(context.Context, string) error {
	j.payload = nil
	return nil
}

func TestRelayImportKeepsRecoveryWhenTheRollbackMarkerCannotBeSaved(t *testing.T) {
	t.Parallel()
	source := gitrepo.New(t)
	source.Write(t, "README.md", "consented\n")
	candidate, bundle := relayBundle(t, source, RelayStageOptions{})
	destination := gitrepo.New(t)
	journal := &failingMarkerJournal{breakDestination: func() { destination.Write(t, "appeared.txt", "concurrent\n") }}

	_, _, _, err := ImportCandidateBundleRecoverable(context.Background(), destination.Dir, bundle,
		candidate.CandidateOID, candidate.ManifestSHA256, "transfer-1", journal, t.TempDir())
	if err == nil {
		t.Fatal("import succeeded")
	}
	requireFile(t, filepath.Join(destination.Dir, "README.md"), "template\n")
	retained, err := LoadRelayRecoveryJournal(context.Background(), journal, "transfer-1")
	if err != nil || retained == nil || retained.RollbackCompleted {
		t.Fatalf("journal = %+v, %v", retained, err)
	}
	if info, err := os.Stat(retained.BackupDir); err != nil || !info.IsDir() {
		t.Fatalf("backup directory was removed: %v", err)
	}
}
