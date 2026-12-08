//go:build linux && amd64

package workspace

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/config"
	"github.com/wxxb789/symmetry/daemon/internal/protocol"
	"golang.org/x/sys/unix"
)

const (
	maxLinuxCloneBundleBytes      = authority.LinuxCloneMaxSeedBytes
	maxLinuxCloneObjectBytes      = int64(4 << 30)
	maxLinuxCloneObjectFiles      = 250_000
	maxLinuxCloneBundleHeaderSize = 64 << 10
	linuxCloneGitCommandTimeout   = 5 * time.Minute
	linuxCloneGitKillTimeout      = 5 * time.Second
)

var (
	errLinuxCloneBundleTooLarge     = errors.New("Linux clone seed bundle exceeds size limit")
	errLinuxCloneObjectsTooLarge    = errors.New("Linux clone object store exceeds size limit")
	errLinuxCloneUnsupportedObjects = errors.New("Linux clone object store layout is unsupported")
	errLinuxCloneRefMissing         = errors.New("Linux clone ref is missing")
)

// ErrLinuxClonePromotionRefMissing means the exact promotion intent is
// durable but its deterministic A-owned ref is not present. App may retry live
// promotion only with the still-valid checkout receipt and issued release.
var ErrLinuxClonePromotionRefMissing = errors.New("Linux clone promotion ref is missing")

// ErrLinuxCloneProcessUnresolved means an A-side Git process group could not
// be proven stopped. Callers must retain the RunJournal and must not advance
// clone abort, promotion, or cleanup.
var ErrLinuxCloneProcessUnresolved = errors.New("Linux clone Git process-group stop is unresolved")

// PlanLinuxCloneIntent creates a no-effect intent proposal for the caller to
// durably reserve in State. Reservation, not this returned value, establishes
// authority. This method reads only local configuration; it does not inspect
// or mutate either repository or filesystem.
func (manager *Manager) PlanLinuxCloneIntent(bindingKey string, run RunRef, subject protocol.Subject) (authority.LinuxCloneIntent, error) {
	if manager == nil {
		return authority.LinuxCloneIntent{}, errors.New("workspace manager is nil")
	}
	if err := validateRun(run); err != nil {
		return authority.LinuxCloneIntent{}, err
	}
	if err := subject.Validate(); err != nil {
		return authority.LinuxCloneIntent{}, fmt.Errorf("validate Linux clone base subject: %w", err)
	}
	if !validFingerprintBindingKey(bindingKey) {
		return authority.LinuxCloneIntent{}, errors.New("workspace binding key is invalid")
	}
	binding, ok := manager.bindings[bindingKey]
	if !ok {
		return authority.LinuxCloneIntent{}, fmt.Errorf("workspace binding %q is not configured", bindingKey)
	}
	if binding.Policy != config.WorkspacePolicyGitCloneV2 {
		return authority.LinuxCloneIntent{}, fmt.Errorf("workspace binding %q does not use git_clone_v2", bindingKey)
	}
	if !canonicalLinuxClonePath(binding.Repository) || !canonicalLinuxClonePath(binding.Root) || !canonicalLinuxClonePath(binding.SeedRoot) {
		return authority.LinuxCloneIntent{}, errors.New("Linux clone binding paths must be canonical absolute paths")
	}

	nonce := make([]byte, authority.LinuxCloneNonceBytes)
	if _, err := rand.Read(nonce); err != nil {
		return authority.LinuxCloneIntent{}, fmt.Errorf("generate Linux clone nonce: %w", err)
	}
	seedPath := filepath.Join(binding.SeedRoot, "binding-"+bindingKey, "run-"+run.RunID, fmt.Sprintf("generation-%d.bundle", run.Generation))
	target := linuxCloneTargetPath(binding.Root, bindingKey, run)
	intent := authority.LinuxCloneIntent{
		Version:        authority.LinuxCloneVersion,
		RunID:          run.RunID,
		Generation:     run.Generation,
		BindingKey:     bindingKey,
		ResourceID:     subject.ResourceID,
		BaseCommit:     subject.Commit,
		BaseTreeDigest: subject.TreeDigest,
		Nonce:          hex.EncodeToString(nonce),
		SeedPath:       seedPath,
		Target:         target,
	}
	if err := intent.Validate(); err != nil {
		return authority.LinuxCloneIntent{}, fmt.Errorf("construct Linux clone intent: %w", err)
	}
	return intent, nil
}

// PrepareLinuxCloneSeed compare-creates the reserved A-owned base ref and
// publishes its bounded, immutable, single-ref Git bundle. The caller must
// have durably reserved intent before invoking this method; this package never
// writes State.
func (manager *Manager) PrepareLinuxCloneSeed(ctx context.Context, intent authority.LinuxCloneIntent) (authority.LinuxCloneSeedReceipt, error) {
	if manager == nil {
		return authority.LinuxCloneSeedReceipt{}, errors.New("workspace manager is nil")
	}
	if ctx == nil {
		return authority.LinuxCloneSeedReceipt{}, errors.New("Linux clone seed context is nil")
	}
	if err := ctx.Err(); err != nil {
		return authority.LinuxCloneSeedReceipt{}, err
	}
	binding, repository, err := manager.linuxCloneBinding(intent)
	if err != nil {
		return authority.LinuxCloneSeedReceipt{}, err
	}
	if err := verifyLinuxCloneSource(ctx, repository); err != nil {
		return authority.LinuxCloneSeedReceipt{}, fmt.Errorf("validate A-owned Git source: %w", err)
	}
	if err := verifyLinuxCloneBase(ctx, repository, intent); err != nil {
		return authority.LinuxCloneSeedReceipt{}, err
	}
	baseRef, err := authority.LinuxCloneBaseRef(intent.RunID, intent.Generation)
	if err != nil {
		return authority.LinuxCloneSeedReceipt{}, err
	}
	if err := requireLinuxCloneRefLockAbsent(ctx, repository, baseRef); err != nil {
		return authority.LinuxCloneSeedReceipt{}, fmt.Errorf("A-owned base ref lock is unresolved: %w", err)
	}
	if err := ensureLinuxCloneBaseRef(ctx, repository, baseRef, intent.BaseCommit); err != nil {
		return authority.LinuxCloneSeedReceipt{}, fmt.Errorf("pin A-owned Linux clone base ref: %w", err)
	}
	parentFD, name, err := openLinuxCloneSeedParent(binding.SeedRoot, intent.SeedPath, true)
	if err != nil {
		return authority.LinuxCloneSeedReceipt{}, fmt.Errorf("open A-owned Linux clone seed parent: %w", err)
	}
	defer unix.Close(parentFD)
	temporaryName, err := linuxCloneSeedTempName(intent.Nonce)
	if err != nil {
		return authority.LinuxCloneSeedReceipt{}, err
	}
	temporaryExists, err := inspectLinuxCloneSeedTemporaries(ctx, parentFD, temporaryName)
	if err != nil {
		return authority.LinuxCloneSeedReceipt{}, err
	}

	if receipt, err := readLinuxCloneSeed(ctx, repository, parentFD, name, intent, baseRef, nil); err == nil {
		if temporaryExists {
			temporaryReceipt, tempErr := readLinuxCloneSeed(ctx, repository, parentFD, temporaryName, intent, baseRef, nil)
			if tempErr != nil {
				return authority.LinuxCloneSeedReceipt{}, fmt.Errorf("%w: verify exact seed temp beside published bundle: %v", ErrLinuxCloneProcessUnresolved, tempErr)
			}
			return publishLinuxCloneSeedTemp(ctx, repository, parentFD, temporaryName, name, intent, baseRef, temporaryReceipt)
		}
		if err := freezeLinuxCloneSeed(parentFD, name, receipt); err != nil {
			return authority.LinuxCloneSeedReceipt{}, fmt.Errorf("freeze existing Linux clone seed: %w", err)
		}
		if err := unix.Fsync(parentFD); err != nil {
			return authority.LinuxCloneSeedReceipt{}, fmt.Errorf("sync existing Linux clone seed parent: %w", err)
		}
		return readLinuxCloneSeed(ctx, repository, parentFD, name, intent, baseRef, expectedLinuxCloneSeedDigest(&receipt))
	} else if !errors.Is(err, os.ErrNotExist) {
		return authority.LinuxCloneSeedReceipt{}, fmt.Errorf("verify existing Linux clone seed: %w", err)
	}
	if temporaryExists {
		temporaryReceipt, err := readLinuxCloneSeed(ctx, repository, parentFD, temporaryName, intent, baseRef, nil)
		if err != nil {
			return authority.LinuxCloneSeedReceipt{}, fmt.Errorf("%w: recover exact seed temp: %v", ErrLinuxCloneProcessUnresolved, err)
		}
		return publishLinuxCloneSeedTemp(ctx, repository, parentFD, temporaryName, name, intent, baseRef, temporaryReceipt)
	}

	temporary, err := createLinuxCloneSeedTemp(parentFD, temporaryName)
	if errors.Is(err, unix.EEXIST) {
		temporaryReceipt, readErr := readLinuxCloneSeed(ctx, repository, parentFD, temporaryName, intent, baseRef, nil)
		if readErr != nil {
			return authority.LinuxCloneSeedReceipt{}, fmt.Errorf("%w: inspect concurrently created exact seed temp: %v", ErrLinuxCloneProcessUnresolved, readErr)
		}
		return publishLinuxCloneSeedTemp(ctx, repository, parentFD, temporaryName, name, intent, baseRef, temporaryReceipt)
	}
	if err != nil {
		return authority.LinuxCloneSeedReceipt{}, fmt.Errorf("create Linux clone seed temporary: %w", err)
	}
	temporaryOpen := true
	defer func() {
		if temporaryOpen {
			_ = temporary.Close()
		}
	}()
	temporaryPath := filepath.Join(filepath.Dir(intent.SeedPath), temporaryName)
	digest, size, err := writeLinuxCloneBundle(ctx, repository, baseRef, temporary)
	if err != nil {
		return authority.LinuxCloneSeedReceipt{}, err
	}
	if err := temporary.Sync(); err != nil {
		return authority.LinuxCloneSeedReceipt{}, fmt.Errorf("sync Linux clone seed bytes: %w", err)
	}
	if err := verifyLinuxCloneBundle(ctx, repository, temporaryPath, intent, baseRef); err != nil {
		return authority.LinuxCloneSeedReceipt{}, fmt.Errorf("verify generated Linux clone bundle: %w", err)
	}
	if size <= 0 || size > maxLinuxCloneBundleBytes {
		return authority.LinuxCloneSeedReceipt{}, errLinuxCloneBundleTooLarge
	}
	if digest == "" {
		return authority.LinuxCloneSeedReceipt{}, errors.New("Linux clone bundle digest is unavailable")
	}
	temporaryReceipt, err := readLinuxCloneSeed(ctx, repository, parentFD, temporaryName, intent, baseRef, nil)
	if err != nil {
		return authority.LinuxCloneSeedReceipt{}, fmt.Errorf("verify exact Linux clone seed temporary: %w", err)
	}
	if temporaryReceipt.Digest != digest || temporaryReceipt.Size != size {
		return authority.LinuxCloneSeedReceipt{}, errors.New("streamed Linux clone bundle differs from its exact temp readback")
	}
	if err := temporary.Close(); err != nil {
		return authority.LinuxCloneSeedReceipt{}, fmt.Errorf("close Linux clone seed temporary: %w", err)
	}
	temporaryOpen = false
	return publishLinuxCloneSeedTemp(ctx, repository, parentFD, temporaryName, name, intent, baseRef, temporaryReceipt)
}

func inspectLinuxCloneSeedTemporaries(ctx context.Context, parentFD int, expectedName string) (bool, error) {
	names, err := readLinuxCloneDirNames(ctx, parentFD)
	if err != nil {
		return false, err
	}
	temporaryExists := false
	for _, name := range names {
		if strings.HasPrefix(name, ".clone-seed-") {
			if name != expectedName {
				return false, fmt.Errorf("%w: unrecognized A seed temp %q", ErrLinuxCloneProcessUnresolved, name)
			}
			temporaryExists = true
		}
		if strings.HasPrefix(name, ".symmetry-clone-") {
			return false, fmt.Errorf("%w: A clone scratch %q remains", ErrLinuxCloneProcessUnresolved, name)
		}
	}
	return temporaryExists, nil
}

func publishLinuxCloneSeedTemp(ctx context.Context, repository string, parentFD int, temporaryName, finalName string, intent authority.LinuxCloneIntent, baseRef string, receipt authority.LinuxCloneSeedReceipt) (authority.LinuxCloneSeedReceipt, error) {
	if err := ctx.Err(); err != nil {
		return authority.LinuxCloneSeedReceipt{}, err
	}
	if err := receipt.Validate(); err != nil || receipt.BaseCommit != intent.BaseCommit {
		return authority.LinuxCloneSeedReceipt{}, errors.New("verified Linux clone temp receipt differs from its intent")
	}
	var temporaryInfo unix.Stat_t
	if err := unix.Fstatat(parentFD, temporaryName, &temporaryInfo, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return authority.LinuxCloneSeedReceipt{}, fmt.Errorf("read exact Linux clone temp before publish: %w", err)
	}
	if temporaryInfo.Mode&unix.S_IFMT != unix.S_IFREG || uint32(temporaryInfo.Uid) != uint32(os.Geteuid()) ||
		uint64(temporaryInfo.Dev) != receipt.Device || uint64(temporaryInfo.Ino) != receipt.Inode ||
		temporaryInfo.Nlink != 1 || temporaryInfo.Size != receipt.Size || temporaryInfo.Mode&0o077 != 0 {
		return authority.LinuxCloneSeedReceipt{}, errors.New("exact Linux clone temp inode or private mode changed before publish")
	}
	if err := unix.Renameat2(parentFD, temporaryName, parentFD, finalName, unix.RENAME_NOREPLACE); err != nil {
		if !errors.Is(err, unix.EEXIST) {
			return authority.LinuxCloneSeedReceipt{}, fmt.Errorf("publish A-owned Linux clone seed without replacement: %w", err)
		}
		finalReceipt, readErr := readLinuxCloneSeed(ctx, repository, parentFD, finalName, intent, baseRef, nil)
		if readErr != nil {
			return authority.LinuxCloneSeedReceipt{}, fmt.Errorf("verify concurrent Linux clone seed: %w", readErr)
		}
		if err := freezeLinuxCloneSeed(parentFD, finalName, finalReceipt); err != nil {
			return authority.LinuxCloneSeedReceipt{}, err
		}
		if err := unix.Fsync(parentFD); err != nil {
			return authority.LinuxCloneSeedReceipt{}, err
		}
		finalReceipt, err := readLinuxCloneSeed(ctx, repository, parentFD, finalName, intent, baseRef, expectedLinuxCloneSeedDigest(&finalReceipt))
		if err != nil {
			return authority.LinuxCloneSeedReceipt{}, err
		}
		if err := removeLinuxCloneSeedTempChecked(parentFD, temporaryName, &receipt); err != nil {
			return authority.LinuxCloneSeedReceipt{}, fmt.Errorf("remove duplicate exact Linux clone temp: %w", err)
		}
		return finalReceipt, nil
	}
	if err := freezeLinuxCloneSeed(parentFD, finalName, receipt); err != nil {
		return authority.LinuxCloneSeedReceipt{}, err
	}
	if err := unix.Fsync(parentFD); err != nil {
		return authority.LinuxCloneSeedReceipt{}, fmt.Errorf("sync atomic Linux clone seed rename: %w", err)
	}
	return readLinuxCloneSeed(ctx, repository, parentFD, finalName, intent, baseRef, expectedLinuxCloneSeedDigest(&receipt))
}

// PrepareLinuxClone creates only A-owned Prepared metadata. In particular it
// does not stat or create Intent.Target, and it does not run Git in that path.
func (manager *Manager) PrepareLinuxClone(ctx context.Context, grant authority.LinuxCloneGrant) (Prepared, error) {
	if manager == nil {
		return Prepared{}, errors.New("workspace manager is nil")
	}
	if ctx == nil {
		return Prepared{}, errors.New("Linux clone prepare context is nil")
	}
	if err := ctx.Err(); err != nil {
		return Prepared{}, err
	}
	if err := grant.Validate(); err != nil {
		return Prepared{}, err
	}
	binding, repository, err := manager.linuxCloneBinding(grant.Intent)
	if err != nil {
		return Prepared{}, err
	}
	if err := verifyLinuxCloneGrant(ctx, repository, binding, grant); err != nil {
		return Prepared{}, err
	}
	fingerprint, err := linuxCloneFingerprint(grant)
	if err != nil {
		return Prepared{}, err
	}
	return Prepared{
		Path:                  grant.Intent.Target,
		BindingKey:            grant.Intent.BindingKey,
		Run:                   RunRef{RunID: grant.Intent.RunID, Generation: grant.Intent.Generation},
		linuxClone:            true,
		linuxCloneFingerprint: fingerprint,
		linuxCloneTarget:      grant.Intent.Target,
		linuxCloneBindingKey:  grant.Intent.BindingKey,
		linuxCloneRun:         RunRef{RunID: grant.Intent.RunID, Generation: grant.Intent.Generation},
		policy:                binding.Cleanup,
		repository:            repository,
		root:                  binding.Root,
	}, nil
}

// RecoverLinuxCloneReuse validates that the exact stopped source target still
// exists at its recorded device/inode and returns the source-owned Prepared
// identity for a new consuming RunKey. It performs no Git, clone, checkout,
// promotion or deletion effect.
func (manager *Manager) RecoverLinuxCloneReuse(ctx context.Context, reuse authority.LinuxCloneReuseGrant) (Prepared, error) {
	if manager == nil {
		return Prepared{}, errors.New("workspace manager is nil")
	}
	if ctx == nil {
		return Prepared{}, errors.New("Linux clone reuse recovery context is nil")
	}
	if err := ctx.Err(); err != nil {
		return Prepared{}, err
	}
	if err := reuse.Validate(); err != nil {
		return Prepared{}, err
	}
	prepared, err := manager.PrepareLinuxClone(ctx, reuse.Source)
	if err != nil {
		return Prepared{}, fmt.Errorf("validate retained Linux clone source: %w", err)
	}
	if prepared.Path != reuse.SourceCheckout.Target {
		return Prepared{}, errors.New("retained Linux clone source path differs from its reuse receipt")
	}
	if err := manager.ValidateLinuxCloneCheckout(reuse.Source, reuse.SourceCheckout); err != nil {
		return Prepared{}, fmt.Errorf("validate retained Linux clone target identity: %w", err)
	}
	return prepared, nil
}

// ValidateLinuxCloneCheckout verifies the gate-produced checkout receipt
// against the reserved grant and a no-follow stat of the exact target inode.
// It never consults B's .git metadata or runs Git against the target.
func (manager *Manager) ValidateLinuxCloneCheckout(grant authority.LinuxCloneGrant, receipt authority.LinuxCloneCheckoutReceipt) error {
	if manager == nil {
		return errors.New("workspace manager is nil")
	}
	if err := grant.Validate(); err != nil {
		return err
	}
	if err := validateLinuxCloneCheckoutReceipt(grant, receipt); err != nil {
		return err
	}
	binding, _, err := manager.linuxCloneBinding(grant.Intent)
	if err != nil {
		return err
	}
	target, err := openLinuxCloneTarget(grant.Intent, receipt, binding.Root)
	if err != nil {
		return fmt.Errorf("verify B-owned Linux clone target: %w", err)
	}
	return target.close()
}

func (manager *Manager) linuxCloneBinding(intent authority.LinuxCloneIntent) (config.Workspace, string, error) {
	if err := intent.Validate(); err != nil {
		return config.Workspace{}, "", err
	}
	binding, ok := manager.bindings[intent.BindingKey]
	if !ok || binding.Policy != config.WorkspacePolicyGitCloneV2 {
		return config.Workspace{}, "", errors.New("Linux clone intent does not match a configured git_clone_v2 binding")
	}
	if !canonicalLinuxClonePath(binding.Repository) || !canonicalLinuxClonePath(binding.Root) || !canonicalLinuxClonePath(binding.SeedRoot) {
		return config.Workspace{}, "", errors.New("Linux clone binding paths are not canonical absolute paths")
	}
	if intent.Target != linuxCloneTargetPath(binding.Root, intent.BindingKey, RunRef{RunID: intent.RunID, Generation: intent.Generation}) {
		return config.Workspace{}, "", errors.New("Linux clone target differs from the configured per-run target")
	}
	expectedSeed := filepath.Join(binding.SeedRoot, "binding-"+intent.BindingKey, "run-"+intent.RunID, fmt.Sprintf("generation-%d.bundle", intent.Generation))
	if intent.SeedPath != expectedSeed {
		return config.Workspace{}, "", errors.New("Linux clone seed path differs from the configured per-run seed")
	}
	if !within(binding.SeedRoot, intent.SeedPath) || intent.SeedPath == binding.SeedRoot {
		return config.Workspace{}, "", errors.New("Linux clone seed path escapes the configured A-owned seed root")
	}
	if linuxClonePathsOverlap(binding.Repository, binding.Root) || linuxClonePathsOverlap(binding.Repository, binding.SeedRoot) ||
		linuxClonePathsOverlap(binding.Root, binding.SeedRoot) {
		return config.Workspace{}, "", errors.New("Linux clone repository, target root, and seed root overlap")
	}
	return binding, binding.Repository, nil
}

func linuxCloneTargetPath(root, bindingKey string, run RunRef) string {
	return filepath.Join(root, "binding-"+bindingKey, "run-"+run.RunID, fmt.Sprintf("generation-%d", run.Generation))
}

func canonicalLinuxClonePath(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && !strings.ContainsAny(path, "\x00\r\n")
}

func linuxClonePathsOverlap(left, right string) bool {
	return left == right || within(left, right) || within(right, left)
}

func linuxCloneFingerprint(grant authority.LinuxCloneGrant) (string, error) {
	identity := struct {
		Version int                             `json:"version"`
		Intent  authority.LinuxCloneIntent      `json:"intent"`
		Seed    authority.LinuxCloneSeedReceipt `json:"seed"`
	}{Version: authority.LinuxCloneVersion, Intent: grant.Intent, Seed: grant.Seed}
	encoded, err := json.Marshal(identity)
	if err != nil {
		return "", fmt.Errorf("encode Linux clone fingerprint identity: %w", err)
	}
	digest := sha256.Sum256(encoded)
	return "sha256:" + hex.EncodeToString(digest[:]), nil
}

func verifyLinuxCloneGrant(ctx context.Context, repository string, binding config.Workspace, grant authority.LinuxCloneGrant) error {
	if err := grant.Validate(); err != nil {
		return err
	}
	if err := verifyLinuxCloneSource(ctx, repository); err != nil {
		return fmt.Errorf("validate A-owned Git source: %w", err)
	}
	if err := verifyLinuxCloneBase(ctx, repository, grant.Intent); err != nil {
		return err
	}
	baseRef, err := authority.LinuxCloneBaseRef(grant.Intent.RunID, grant.Intent.Generation)
	if err != nil {
		return err
	}
	if err := requireLinuxCloneRefLockAbsent(ctx, repository, baseRef); err != nil {
		return fmt.Errorf("A-owned base ref lock is unresolved: %w", err)
	}
	if err := verifyLinuxCloneRef(ctx, repository, baseRef, grant.Intent.BaseCommit); err != nil {
		return fmt.Errorf("verify pinned Linux clone base ref: %w", err)
	}
	parentFD, name, err := openLinuxCloneSeedParent(binding.SeedRoot, grant.Intent.SeedPath, false)
	if err != nil {
		return fmt.Errorf("open A-owned Linux clone seed parent: %w", err)
	}
	defer unix.Close(parentFD)
	if _, err := readLinuxCloneSeed(ctx, repository, parentFD, name, grant.Intent, baseRef, expectedLinuxCloneSeedDigest(&grant.Seed)); err != nil {
		return fmt.Errorf("verify journal-bound Linux clone seed: %w", err)
	}
	return nil
}

func validateLinuxCloneCheckoutReceipt(grant authority.LinuxCloneGrant, receipt authority.LinuxCloneCheckoutReceipt) error {
	if err := receipt.Validate(); err != nil {
		return err
	}
	intent, seed := grant.Intent, grant.Seed
	if receipt.Version != intent.Version || receipt.RunID != intent.RunID || receipt.Generation != intent.Generation ||
		receipt.BindingKey != intent.BindingKey || receipt.ResourceID != intent.ResourceID || receipt.Target != intent.Target || receipt.Nonce != intent.Nonce ||
		receipt.SeedDigest != seed.Digest || receipt.BaseCommit != intent.BaseCommit {
		return errors.New("Linux clone checkout receipt does not match the reserved grant")
	}
	return nil
}

type linuxCloneExpectedDigest struct {
	digest        string
	size          int64
	device        uint64
	inode         uint64
	checkIdentity bool
}

func expectedLinuxCloneSeedDigest(receipt *authority.LinuxCloneSeedReceipt) *linuxCloneExpectedDigest {
	if receipt == nil {
		return nil
	}
	return &linuxCloneExpectedDigest{
		digest: receipt.Digest, size: receipt.Size, device: receipt.Device, inode: receipt.Inode, checkIdentity: true,
	}
}

func readLinuxCloneSeed(ctx context.Context, repository string, parentFD int, name string, intent authority.LinuxCloneIntent, ref string, expected *linuxCloneExpectedDigest) (authority.LinuxCloneSeedReceipt, error) {
	if err := ctx.Err(); err != nil {
		return authority.LinuxCloneSeedReceipt{}, err
	}
	fd, err := openLinuxCloneFileAt(parentFD, name, unix.O_RDONLY|unix.O_NONBLOCK)
	if err != nil {
		return authority.LinuxCloneSeedReceipt{}, err
	}
	file := os.NewFile(uintptr(fd), name)
	defer file.Close()
	var before unix.Stat_t
	if err := unix.Fstat(fd, &before); err != nil {
		return authority.LinuxCloneSeedReceipt{}, err
	}
	if before.Mode&unix.S_IFMT != unix.S_IFREG || uint32(before.Uid) != uint32(os.Geteuid()) || before.Mode&0o022 != 0 || before.Mode&0o007 != 0 ||
		(before.Mode&0o200 != 0 && before.Mode&0o070 != 0) || expected != nil && before.Mode&0o222 != 0 ||
		before.Size <= 0 || before.Size > maxLinuxCloneBundleBytes {
		return authority.LinuxCloneSeedReceipt{}, errors.New("Linux clone seed must be an A-owned, private-or-read-only, bounded regular file")
	}
	if expected != nil && (expected.checkIdentity && (uint64(before.Dev) != expected.device || uint64(before.Ino) != expected.inode) || before.Size != expected.size) {
		return authority.LinuxCloneSeedReceipt{}, errors.New("Linux clone seed inode or size differs from the journal receipt")
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return authority.LinuxCloneSeedReceipt{}, err
	}
	hasher := sha256.New()
	size, err := io.Copy(hasher, io.LimitReader(linuxCloneContextReader{ctx: ctx, reader: file}, maxLinuxCloneBundleBytes+1))
	if err != nil {
		return authority.LinuxCloneSeedReceipt{}, err
	}
	if size != before.Size || size > maxLinuxCloneBundleBytes {
		return authority.LinuxCloneSeedReceipt{}, errors.New("Linux clone seed readback size changed")
	}
	digest := "sha256:" + hex.EncodeToString(hasher.Sum(nil))
	if expected != nil && digest != expected.digest {
		return authority.LinuxCloneSeedReceipt{}, errors.New("Linux clone seed digest differs from the journal receipt")
	}
	var after unix.Stat_t
	if err := unix.Fstat(fd, &after); err != nil || !sameLinuxCloneFileIdentity(&before, &after) {
		return authority.LinuxCloneSeedReceipt{}, errors.New("Linux clone seed changed during exact readback")
	}
	var named unix.Stat_t
	if err := unix.Fstatat(parentFD, name, &named, unix.AT_SYMLINK_NOFOLLOW); err != nil || !sameLinuxCloneFileIdentity(&before, &named) {
		return authority.LinuxCloneSeedReceipt{}, errors.New("Linux clone seed name changed during exact readback")
	}
	path := filepath.Join(filepath.Dir(intent.SeedPath), name)
	if err := verifyLinuxCloneBundle(ctx, repository, path, intent, ref); err != nil {
		return authority.LinuxCloneSeedReceipt{}, err
	}
	receipt := authority.LinuxCloneSeedReceipt{
		Version:    authority.LinuxCloneVersion,
		BaseCommit: intent.BaseCommit,
		Digest:     digest,
		Size:       size,
		Device:     uint64(before.Dev),
		Inode:      uint64(before.Ino),
	}
	if err := receipt.Validate(); err != nil {
		return authority.LinuxCloneSeedReceipt{}, err
	}
	if expected != nil && (receipt.Digest != expected.digest || receipt.Size != expected.size ||
		expected.checkIdentity && (receipt.Device != expected.device || receipt.Inode != expected.inode)) {
		return authority.LinuxCloneSeedReceipt{}, errors.New("Linux clone seed receipt readback differs")
	}
	return receipt, nil
}

func freezeLinuxCloneSeed(parentFD int, name string, receipt authority.LinuxCloneSeedReceipt) error {
	fd, err := openLinuxCloneFileAt(parentFD, name, unix.O_RDONLY|unix.O_NONBLOCK)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	var before unix.Stat_t
	if err := unix.Fstat(fd, &before); err != nil {
		return err
	}
	if before.Mode&unix.S_IFMT != unix.S_IFREG || uint32(before.Uid) != uint32(os.Geteuid()) ||
		uint64(before.Dev) != receipt.Device || uint64(before.Ino) != receipt.Inode || before.Size != receipt.Size ||
		before.Mode&0o022 != 0 || before.Mode&0o007 != 0 || (before.Mode&0o200 != 0 && before.Mode&0o070 != 0) {
		return errors.New("Linux clone seed changed before immutable publication")
	}
	if err := unix.Fchmod(fd, 0o440); err != nil {
		return fmt.Errorf("protect B-readable Linux clone seed: %w", err)
	}
	if err := unix.Fsync(fd); err != nil {
		return fmt.Errorf("sync immutable Linux clone seed: %w", err)
	}
	var after, named unix.Stat_t
	if err := unix.Fstat(fd, &after); err != nil || !sameLinuxCloneFileIdentity(&before, &after) || after.Mode&0o222 != 0 {
		return errors.New("Linux clone seed changed while making it immutable")
	}
	if err := unix.Fstatat(parentFD, name, &named, unix.AT_SYMLINK_NOFOLLOW); err != nil || !sameLinuxCloneFileIdentity(&after, &named) {
		return errors.New("Linux clone seed path changed while making it immutable")
	}
	return nil
}

func verifyLinuxCloneSeedAbsent(parentFD int, name string) error {
	var info unix.Stat_t
	if err := unix.Fstatat(parentFD, name, &info, unix.AT_SYMLINK_NOFOLLOW); errors.Is(err, unix.ENOENT) {
		var readback unix.Stat_t
		if readbackErr := unix.Fstatat(parentFD, name, &readback, unix.AT_SYMLINK_NOFOLLOW); errors.Is(readbackErr, unix.ENOENT) {
			return nil
		} else if readbackErr != nil {
			return readbackErr
		}
		return errors.New("Linux clone seed reappeared during absence readback")
	} else if err != nil {
		return err
	}
	return errors.New("Linux clone seed remains after abort removal")
}

func sameLinuxCloneFileIdentity(left, right *unix.Stat_t) bool {
	return left != nil && right != nil && left.Dev == right.Dev && left.Ino == right.Ino && left.Mode&unix.S_IFMT == right.Mode&unix.S_IFMT && left.Size == right.Size
}
