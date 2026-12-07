package state

import (
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
)

func linuxCloneCheckoutJournalWithoutSeed(t *testing.T) RunJournal {
	t.Helper()
	journal, intent := newLinuxCloneJournal(t, "00000000-0000-4000-8000-000000000088")
	intent.SeedPath = "/var/lib/symmetry/seed.bundle"
	intent.Target = "/var/lib/symmetry/clone-target"
	seed := authority.LinuxCloneSeedReceipt{
		Version: authority.LinuxCloneVersion, BaseCommit: intent.BaseCommit,
		Digest: "sha256:" + strings.Repeat("a", 64), Size: 1024, Device: 7, Inode: 11,
	}
	checkout := authority.LinuxCloneCheckoutReceipt{
		Version: authority.LinuxCloneVersion, RunID: intent.RunID, Generation: intent.Generation,
		BindingKey: intent.BindingKey, ResourceID: intent.ResourceID, Target: intent.Target,
		Nonce: intent.Nonce, SeedDigest: seed.Digest, BaseCommit: intent.BaseCommit,
		TargetDevice: 23, TargetInode: 47,
	}
	journal.LinuxCloneIntent = &intent
	journal.LinuxCloneCheckoutReceipt = &checkout
	journal.WorkspacePath = intent.Target
	journal.WorkspaceRecoveryRequired = true
	return journal
}

func TestValidateJournalRequiresABoundSeedBeforeACheckout(t *testing.T) {
	t.Parallel()
	journal := linuxCloneCheckoutJournalWithoutSeed(t)
	if err := validateJournal(journal); err == nil || err.Error() != "run journal Linux clone checkout has no seed receipt" {
		t.Fatalf("validateJournal() error = %v, want the seed requirement for a checkout receipt", err)
	}
	intent := journal.LinuxCloneIntent
	journal.LinuxCloneSeedReceipt = &authority.LinuxCloneSeedReceipt{
		Version: authority.LinuxCloneVersion, BaseCommit: intent.BaseCommit,
		Digest: journal.LinuxCloneCheckoutReceipt.SeedDigest, Size: 1024, Device: 7, Inode: 11,
	}
	if err := validateJournal(journal); err != nil {
		t.Fatalf("validateJournal() with the checkout's seed receipt error = %v", err)
	}
}

func TestLoadJournalRejectsACheckoutWithoutSeed(t *testing.T) {
	t.Parallel()
	store := mustStore(t)
	journal := linuxCloneCheckoutJournalWithoutSeed(t)
	encoded, err := serializeRunJournal(journal)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic(store.journalPath(journal.Key()), encoded); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LoadJournal(journal.Key()); err == nil || !strings.Contains(err.Error(), "invalid run journal") {
		t.Fatalf("LoadJournal() error = %v, want the journal to fail closed", err)
	}
	if _, err := store.ListJournals(); err == nil || !strings.Contains(err.Error(), "invalid run journal") {
		t.Fatalf("ListJournals() error = %v, want the journal to fail closed", err)
	}
}
