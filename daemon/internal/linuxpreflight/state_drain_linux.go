//go:build linux && amd64

package linuxpreflight

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/config"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	linuxgate "github.com/wxxb789/symmetry/daemon/native/linux-gate/protocol"
	"golang.org/x/sys/unix"
)

const (
	linuxOwnerStateDirName  = "runs"
	linuxOwnerLockFile      = ".symmetry-daemon.lock"
	linuxOwnerJournalPrefix = "journal-"
	linuxOwnerJournalSuffix = ".json"
)

// Takes the daemon's exclusive Store lock and never stops a process, creates a receipt,
// mutates a journal, or retires an outbox item; drains only after v1 helper recovery.
func VerifyLegacyLinuxOwnersDrained(value config.Config) (result error) {
	if uint32(os.Geteuid()) == 0 || uint32(os.Getuid()) != uint32(os.Geteuid()) || uint32(os.Getgid()) != uint32(os.Getegid()) {
		return errors.New("legacy Linux owner drain verification must run as the unprivileged daemon owner")
	}
	uid := uint32(os.Geteuid())
	if err := verifyExistingLinuxStateLayout(value.StateDir, uid, nil); err != nil {
		return fmt.Errorf("verify private state before legacy owner drain: %w", err)
	}
	store, err := state.New(value.StateDir)
	if err != nil {
		return fmt.Errorf("acquire exclusive state Store lock for legacy owner drain: %w", err)
	}
	defer func() { result = errors.Join(result, store.Close()) }()
	return verifyDrainedLinuxStore(store, value.StateDir)
}

func verifyExistingLinuxStateLayout(directory string, ownerUID uint32, b *ACLSubject) error {
	if directory == "" || !filepath.IsAbs(directory) || filepath.Clean(directory) != directory {
		return errors.New("state_dir must be an existing canonical absolute path for read-only owner preflight")
	}
	if err := VerifyTrustedPathAncestors(directory, ownerUID, uint32(os.Getegid()), b); err != nil {
		return fmt.Errorf("StateDir ancestor is not immutable against untrusted identities: %w", err)
	}
	for _, path := range []string{directory, filepath.Join(directory, linuxOwnerStateDirName)} {
		info, err := LstatCanonicalPath(path)
		if err != nil {
			return fmt.Errorf("inspect existing private state directory %s: %w", path, err)
		}
		identity, err := FileIdentity(info)
		if err != nil || !info.IsDir() || identity.UID != ownerUID || info.Mode().Perm() != 0o700 {
			return fmt.Errorf("existing state directory %s must be A-owned mode 0700", path)
		}
		if err := VerifyNoUntrustedACLWrite(path, []uint32{0, ownerUID}, []uint32{uint32(os.Getegid())}, true); err != nil {
			return fmt.Errorf("existing state directory %s is changeable by an untrusted identity: %w", path, err)
		}
		if b != nil {
			if err := VerifyDefaultAccess(path, *b, 0, 7); err != nil {
				return fmt.Errorf("future StateDir entries are accessible to fixed B: %w", err)
			}
			if err := VerifyEffectiveAccess(path, *b, 0, 7); err != nil {
				return fmt.Errorf("fixed B can traverse or read private state directory %s: %w", path, err)
			}
		}
	}
	lockPath := filepath.Join(directory, linuxOwnerLockFile)
	lockInfo, err := LstatCanonicalPath(lockPath)
	if err != nil {
		return fmt.Errorf("inspect existing state Store lock: %w", err)
	}
	lockIdentity, err := FileIdentity(lockInfo)
	if err != nil || !lockInfo.Mode().IsRegular() || lockIdentity.UID != ownerUID || lockInfo.Mode().Perm() != 0o600 || lockIdentity.Links != 1 {
		return errors.New("existing Store lock must be a singly-linked A-owned mode-0600 regular file")
	}
	if err := VerifyNoUntrustedACLWrite(lockPath, []uint32{0, ownerUID}, []uint32{uint32(os.Getegid())}, false); err != nil {
		return fmt.Errorf("existing Store lock is changeable by an untrusted identity: %w", err)
	}
	if b != nil {
		if err := VerifyEffectiveAccess(lockPath, *b, 0, 7); err != nil {
			return fmt.Errorf("fixed B can access the private Store lock: %w", err)
		}
	}
	return nil
}

func VerifyOwnerStateDirBinding(configuredPath string, owner linuxgate.OwnerConfig) error {
	installedPath := owner.StateDir
	configuredPath, err := NormalizeOwnerStateDir(configuredPath)
	if err != nil || installedPath == "" || !filepath.IsAbs(installedPath) ||
		filepath.Clean(installedPath) != installedPath || configuredPath != installedPath {
		return errors.New("daemon StateDir must exactly match the root-installed canonical OwnerConfig.StateDir")
	}
	if _, err := LstatCanonicalPath(configuredPath); err != nil {
		return fmt.Errorf("inspect configured StateDir without following links: %w", err)
	}
	if _, err := LstatCanonicalPath(installedPath); err != nil {
		return fmt.Errorf("inspect installed OwnerConfig.StateDir without following links: %w", err)
	}
	configuredFD, err := unix.Open(configuredPath, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return fmt.Errorf("pin configured StateDir: %w", err)
	}
	defer unix.Close(configuredFD)
	installedFD, err := unix.Open(installedPath, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return fmt.Errorf("pin root-installed OwnerConfig.StateDir: %w", err)
	}
	defer unix.Close(installedFD)
	var configured, installed unix.Stat_t
	if err := unix.Fstat(configuredFD, &configured); err != nil {
		return fmt.Errorf("stat pinned configured StateDir: %w", err)
	}
	if err := unix.Fstat(installedFD, &installed); err != nil {
		return fmt.Errorf("stat pinned root-installed OwnerConfig.StateDir: %w", err)
	}
	if configured.Dev != installed.Dev || configured.Ino != installed.Ino ||
		configured.Uid != installed.Uid || configured.Gid != installed.Gid || configured.Mode != installed.Mode {
		return errors.New("configured and installed StateDir descriptors identify different filesystem objects")
	}
	if configured.Mode&unix.S_IFMT != unix.S_IFDIR || configured.Uid != owner.AUID || configured.Gid != owner.AGID ||
		configured.Mode&0o7777 != 0o700 {
		return errors.New("installed StateDir identity must be the fixed A-owned mode-0700 directory")
	}
	return nil
}

func NormalizeOwnerStateDir(path string) (string, error) {
	if strings.TrimSpace(path) == "" || strings.ContainsAny(path, "\x00\r\n") {
		return "", errors.New("StateDir is empty or contains a forbidden character")
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(string(filepath.Separator), path)
	}
	path = filepath.Clean(path)
	if path == string(filepath.Separator) {
		return "", errors.New("StateDir must not resolve to the filesystem root")
	}
	return path, nil
}

func verifyDrainedLinuxStore(store *state.Store, directory string) error {
	if store == nil {
		return errors.New("legacy owner preflight Store is unavailable")
	}
	runDir := filepath.Join(directory, linuxOwnerStateDirName)
	entries, err := os.ReadDir(runDir)
	if err != nil {
		return fmt.Errorf("list run directory before read-only journal scan: %w", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		info, infoErr := entry.Info()
		if infoErr != nil || !info.Mode().IsRegular() || !validLinuxJournalFilename(name) {
			return fmt.Errorf("unexpected or temporary run-state entry %q blocks read-only legacy owner preflight", name)
		}
	}
	journals, err := store.ListJournals()
	if err != nil {
		return fmt.Errorf("strictly read all run journals under the Store lock: %w", err)
	}
	known := make(map[string]struct{}, len(journals))
	for _, journal := range journals {
		known[linuxJournalFilename(journal.Key())] = struct{}{}
	}
	if len(known) != len(entries) {
		return errors.New("run directory contains an unrecognized journal or unreadable RunKey")
	}
	for _, entry := range entries {
		if _, ok := known[entry.Name()]; !ok {
			return fmt.Errorf("run journal %q does not map to one strict RunKey", entry.Name())
		}
	}
	return verifyDrainedLinuxJournals(journals)
}

func validLinuxJournalFilename(name string) bool {
	if len(name) != len(linuxOwnerJournalPrefix)+sha256.Size*2+len(linuxOwnerJournalSuffix) ||
		!strings.HasPrefix(name, linuxOwnerJournalPrefix) || !strings.HasSuffix(name, linuxOwnerJournalSuffix) {
		return false
	}
	return isLowerHex(name[len(linuxOwnerJournalPrefix) : len(name)-len(linuxOwnerJournalSuffix)])
}

func linuxJournalFilename(key state.RunKey) string {
	input := key.RunID + "\x00" + strconv.FormatInt(key.Generation, 10)
	digest := sha256.Sum256([]byte(input))
	return linuxOwnerJournalPrefix + hex.EncodeToString(digest[:]) + linuxOwnerJournalSuffix
}

func isLowerHex(value string) bool {
	for i := range value {
		if !(value[i] >= '0' && value[i] <= '9' || value[i] >= 'a' && value[i] <= 'f') {
			return false
		}
	}
	return value != ""
}

func verifyDrainedLinuxJournals(journals []state.RunJournal) error {
	for _, journal := range journals {
		key := journal.Key()
		if journal.ContainmentCgroup != nil || journal.ContainmentCgroupReleaseProof != nil || journal.ContainmentCgroupPreGateReleaseProof != nil ||
			journal.ContainmentAuthority != nil && journal.ContainmentAuthority.Version != authority.SupervisorVersion ||
			journal.ContainmentHandoff != nil && journal.ContainmentHandoff.Version != authority.SupervisorHandoffVersion {
			return fmt.Errorf("run %s/%d contains unexpected v2 or unknown Linux containment state", key.RunID, key.Generation)
		}
		if journal.ContainmentAuthority != nil {
			value := journal.ContainmentAuthority
			if value.StopReceipt == nil || !value.StopReceipt.ValidFor(*value) || journal.PID != value.TargetPID || journal.ProcessIdentity != value.TargetIdentity {
				return fmt.Errorf("run %s/%d has a v1 authority without an exact terminal stop receipt", key.RunID, key.Generation)
			}
			return fmt.Errorf("run %s/%d retains v1 process authority after its stop receipt; old-topology release and clear are still required", key.RunID, key.Generation)
		}
		if journal.ContainmentHandoff != nil {
			value := journal.ContainmentHandoff
			if value.StopReceipt == nil || !value.StopReceipt.ValidForHandoff(*value) {
				return fmt.Errorf("run %s/%d has a v1 handoff without an exact terminal stop receipt", key.RunID, key.Generation)
			}
			return fmt.Errorf("run %s/%d retains a receipt-bearing v1 handoff; old-topology release and clear are still required", key.RunID, key.Generation)
		}
		if journal.ContainmentScans != nil || journal.ContainmentUnproven || journal.HasProcessDetails() || journal.HasPendingContainment() {
			return fmt.Errorf("run %s/%d has an unresolved v1 process marker, helper, scan, or containment proof", key.RunID, key.Generation)
		}
		if journal.LocalState != "terminal_pending" && journal.LocalState != "cleanup_pending" {
			return fmt.Errorf("run %s/%d is not terminal; absence of a process marker is not a v1 stop receipt", key.RunID, key.Generation)
		}
	}
	return nil
}
