package state

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/protocol"
)

func newLinuxCloneJournal(t *testing.T, runID string) (RunJournal, authority.LinuxCloneIntent) {
	t.Helper()
	journal := stoppedTestJournal(runID, 1)
	journal.LeaseExpiresAt = time.Now().UTC().Add(time.Hour)
	subject := protocol.Subject{
		ResourceID: "00000000-0000-4000-8000-000000000012",
		Commit:     strings.Repeat("a", 40),
		TreeDigest: "sha256:" + strings.Repeat("b", 64),
	}
	journal.Work.Input = linuxCloneAdmissionInput(t, subject)
	journal.Work.Workspace = "primary"
	journal.WorkspaceBindingKey = "primary"
	journal.WorkspacePath = ""
	journal.WorkspaceRecoveryRequired = false
	root := t.TempDir()
	intent := authority.LinuxCloneIntent{
		Version: authority.LinuxCloneVersion, RunID: runID, Generation: 1, BindingKey: "primary", ResourceID: subject.ResourceID,
		BaseCommit: subject.Commit, BaseTreeDigest: subject.TreeDigest,
		Nonce:    strings.Repeat("c", authority.LinuxCloneNonceBytes*2),
		SeedPath: filepath.Join(t.TempDir(), "seed.bundle"),
		Target:   filepath.Join(root, "binding-primary", "run-"+runID, "generation-1"),
	}
	return journal, intent
}

func linuxCloneAdmissionInput(t *testing.T, subject protocol.Subject) json.RawMessage {
	t.Helper()
	workItemID := "00000000-0000-4000-8000-000000000013"
	admission := protocol.Admission{
		SchemaVersion:     protocol.AdmissionSchemaVersion,
		AdmissionID:       "00000000-0000-4000-8000-000000000014",
		GoalID:            "00000000-0000-4000-8000-000000000015",
		GoalRevision:      1,
		WorkItemID:        &workItemID,
		Purpose:           protocol.AdmissionPurposeImplement,
		ContextSnapshotID: "00000000-0000-4000-8000-000000000016",
		ContextHash:       "sha256:" + strings.Repeat("c", 64),
		ModelProfile:      "default",
		SessionMode:       protocol.SessionModeFresh,
		Subject:           subject,
		Limits:            protocol.AdmissionLimits{MaxTurns: 1, DeadlineAt: "2026-10-01T00:00:00Z"},
	}
	encoded, err := json.Marshal(admission)
	if err != nil {
		t.Fatal(err)
	}
	parsed, present, err := protocol.ParseAdmissionInput(encoded)
	if err != nil || !present || parsed.Subject != subject {
		t.Fatalf("test admission input did not validate: present=%t err=%v", present, err)
	}
	return encoded
}
