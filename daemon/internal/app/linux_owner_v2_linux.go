//go:build linux && amd64

package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/config"
	"github.com/wxxb789/symmetry/daemon/internal/execution"
	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/linuxpreflight"
	"github.com/wxxb789/symmetry/daemon/internal/platform"
	"github.com/wxxb789/symmetry/daemon/internal/protocol"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	linuxgate "github.com/wxxb789/symmetry/daemon/native/linux-gate/protocol"
)

type linuxV2OwnerResources struct {
	mu             sync.Mutex
	config         config.Config
	owner          linuxgate.OwnerConfig
	anchor         *platform.LinuxOwnerAnchorClient
	parent         *platform.LinuxCgroupV2Parent
	anchorIdentity platform.LinuxOwnerAnchorIdentity
	closed         bool
}

func init() {
	defaultLinuxV2NativeOwnerFactory = newLinuxV2OwnerResources
}

func newLinuxV2OwnerResources(value config.Config) (linuxV2NativeOwner, error) {
	owner, err := linuxgate.ReadInstalledOwnerConfig()
	if err != nil {
		return nil, fmt.Errorf("read trusted root-installed Linux A/B owner configuration: %w", err)
	}
	if err := linuxpreflight.VerifyOwnerIdentity(owner, uint32(os.Getuid()), uint32(os.Geteuid()), uint32(os.Getgid()), uint32(os.Getegid())); err != nil {
		return nil, err
	}
	// The provider extension share's B primary GID is installed authority, not
	// a JSON or ambient-environment input. Store it in this pinned local config
	// before any Pi preflight or bridge materialization can observe the value.
	value.PiProviderExtensionGroupID = owner.BGID
	parent, err := platform.OpenLinuxCgroupV2Parent(value.LinuxOwnerCgroupMount, value.LinuxOwnerDelegatedPath)
	if err != nil {
		return nil, fmt.Errorf("open configured delegated cgroup v2 parent: %w", err)
	}
	anchor, err := platform.NewLinuxOwnerAnchorClient(value.LinuxOwnerSocket)
	if err != nil {
		_ = parent.Close()
		return nil, fmt.Errorf("construct authenticated Linux owner anchor client: %w", err)
	}
	if parent.OwnerUID() != owner.AUID {
		_ = parent.Close()
		return nil, errors.New("configured delegated cgroup parent is not owned by trusted A")
	}
	return &linuxV2OwnerResources{config: value, owner: owner, anchor: anchor, parent: parent}, nil
}

func (owner *linuxV2OwnerResources) Preflight(ctx context.Context, value config.Config, kind harness.Kind, profile config.AgentProfile, providerAccess bool) ([]string, error) {
	if owner == nil || ctx == nil {
		return nil, errors.New("Linux v2 native owner preflight is incomplete")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// This is the mandatory native-admission gate, not a same-UID or static
	// cgroup capability probe. It must remain closed until the owner-approved
	// B-owned standalone clone trust boundary and the Linux/WSL2 namespace plus
	// pidfd_getfd peer capability are both verified by the per-run preflight.
	if err := linuxpreflight.VerifyLinuxOwnerInstallation(value); err != nil {
		return nil, err
	}
	currentOwner, err := linuxgate.ReadInstalledOwnerConfig()
	if err != nil || currentOwner != owner.owner {
		return nil, fmt.Errorf("trusted Linux A/B owner configuration changed after pin creation: %w", appErrorOr(err, "fixed UID/GID identity differs"))
	}
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if owner.closed || owner.parent == nil || owner.anchor == nil {
		return nil, platform.ErrLinuxCgroupV2Unresolved
	}
	if value.StateDir != owner.config.StateDir || value.LinuxOwnerCgroupMount != owner.config.LinuxOwnerCgroupMount ||
		value.LinuxOwnerDelegatedPath != owner.config.LinuxOwnerDelegatedPath || value.LinuxOwnerSocket != owner.config.LinuxOwnerSocket {
		return nil, errors.New("Linux v2 owner runtime configuration changed after its parent pin was opened")
	}
	if kind == harness.KindPi {
		if err := validatePiProviderExtensionGroupID(value, owner.owner.BGID); err != nil {
			return nil, errors.New("Pi provider extension group differs from the trusted installed B primary GID")
		}
	}
	configuredKind, err := configuredHarnessKind(value.Runtime.HarnessKind)
	if err != nil || configuredKind != kind {
		return nil, errors.New("Linux v2 owner preflight harness differs from configured runtime")
	}
	if kind == harness.KindCodex {
		if err := validateLinuxCodexHostPrerequisites(profile); err != nil {
			return nil, err
		}
	}
	identity, err := owner.anchor.Discover(ctx)
	if err != nil {
		return nil, fmt.Errorf("discover authenticated Linux owner anchor: %w", err)
	}
	if identity.OwnerUID != owner.owner.AUID || !identity.Parent.Equal(owner.parent.Identity()) || identity.ManagerPath == "" {
		return nil, errors.New("authenticated Linux owner anchor differs from the pinned delegated parent or trusted A identity")
	}
	if owner.anchorIdentity.Process.PID != 0 && (!owner.anchorIdentity.Process.Equal(identity.Process) ||
		!owner.anchorIdentity.Parent.Equal(identity.Parent) || owner.anchorIdentity.ManagerPath != identity.ManagerPath) {
		return nil, errors.New("Linux owner anchor identity changed after preflight")
	}
	owner.anchorIdentity = identity
	home, account, err := linuxV2FixedNativeHome(owner.owner)
	if err != nil {
		return nil, err
	}
	cacheDir := filepath.Join(home, ".cache")
	if err := linuxV2ValidateOwnedDirectory(cacheDir, owner.owner, false); err != nil {
		return nil, fmt.Errorf("validate fixed-B XDG cache directory: %w", err)
	}
	if err := linuxV2ValidateAmbientCredentialAllowlist(profile.EnvAllowlist); err != nil {
		return nil, err
	}
	environment := []string{
		"HOME=" + home,
		"USER=" + account.Username,
		"LOGNAME=" + account.Username,
		"TMPDIR=" + cacheDir,
		"TEMP=" + cacheDir,
		"TMP=" + cacheDir,
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"XDG_CACHE_HOME=" + cacheDir,
		"XDG_DATA_HOME=" + filepath.Join(home, ".local", "share"),
		"XDG_STATE_HOME=" + filepath.Join(home, ".local", "state"),
	}
	if kind == harness.KindPi {
		if value.PiProviderExtensionGroupID != owner.owner.BGID {
			return nil, errors.New("Pi provider extension group does not match the trusted fixed-B primary group")
		}
		agentDir := filepath.Join(home, ".pi", "agent")
		sessionDir := filepath.Join(agentDir, "sessions")
		if err := linuxV2ValidateOwnedDirectory(agentDir, owner.owner, false); err != nil {
			return nil, fmt.Errorf("validate fixed-B Pi agent directory: %w", err)
		}
		if err := linuxV2ValidateOwnedDirectory(sessionDir, owner.owner, true); err != nil {
			return nil, fmt.Errorf("validate fixed-B Pi session directory: %w", err)
		}
		if err := linuxV2ValidatePiSessionArguments(profile.Args, sessionDir); err != nil {
			return nil, err
		}
		if providerAccess && value.PiProviderExtensionDir == "" {
			return nil, errors.New("Linux Pi provider access requires its trusted read-only extension share")
		}
		environment = append(environment, "PI_CODING_AGENT_DIR="+agentDir)
	}
	return environment, nil
}

func (owner *linuxV2OwnerResources) trustedPiProviderExtensionGroupID() uint32 {
	if owner == nil {
		return 0
	}
	return owner.owner.BGID
}

func validateLinuxCodexHostPrerequisites(profile config.AgentProfile) error {
	command := strings.TrimSpace(profile.Command)
	if command == "" || !filepath.IsAbs(command) {
		return errors.New("Linux Codex command must be an absolute path")
	}
	binaryDirectory := filepath.Dir(command)
	for _, name := range []string{"bwrap", "codex-code-mode-host"} {
		if _, err := exec.LookPath(name); err == nil {
			continue
		}
		candidate := filepath.Join(binaryDirectory, name)
		info, err := os.Stat(candidate)
		if err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
			return fmt.Errorf("Linux Codex admission requires executable %s beside %s or on PATH", name, command)
		}
	}
	return nil
}

func (owner *linuxV2OwnerResources) BuildInvocation(ctx context.Context, key state.RunKey, fence protocol.Fence, invocation execution.Invocation, callbacks execution.LinuxV2JournalCallbacks) (execution.Invocation, error) {
	if owner == nil || ctx == nil || ctx.Err() != nil || !ownerIdentityInV2Invocation(owner, key, fence, invocation) {
		return execution.Invocation{}, errors.New("Linux v2 native invocation does not match the prepared owner and lease fence")
	}
	if invocation.InitialLeaseDeadlineAt.IsZero() || invocation.InitialLeaseSequence != 1 || !filepath.IsAbs(invocation.Dir) {
		return execution.Invocation{}, errors.New("Linux v2 native invocation lacks the claim-derived initial lease or exact workspace")
	}
	if err := linuxpreflight.VerifyLinuxOwnerInstallation(owner.config); err != nil {
		return execution.Invocation{}, fmt.Errorf("revalidate Linux owner before native invocation: %w", err)
	}
	currentOwner, err := linuxgate.ReadInstalledOwnerConfig()
	if err != nil || currentOwner != owner.owner {
		return execution.Invocation{}, fmt.Errorf("trusted Linux A/B owner configuration changed before native invocation: %w", appErrorOr(err, "fixed UID/GID identity differs"))
	}
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if owner.closed || owner.anchorIdentity.Process.PID == 0 || owner.parent == nil || owner.anchor == nil {
		return execution.Invocation{}, errors.New("Linux v2 native owner has no successful host preflight")
	}
	anchorIdentity, err := owner.anchor.Discover(ctx)
	if err != nil {
		return execution.Invocation{}, fmt.Errorf("revalidate Linux owner anchor before native invocation: %w", err)
	}
	if !anchorIdentity.Process.Equal(owner.anchorIdentity.Process) || !anchorIdentity.Parent.Equal(owner.parent.Identity()) || anchorIdentity.OwnerUID != owner.owner.AUID {
		return execution.Invocation{}, errors.New("Linux owner anchor or delegated parent changed before native invocation")
	}
	recoveryEndpoint, err := linuxV2RecoveryEndpoint(owner.config.StateDir, key)
	if err != nil {
		return execution.Invocation{}, err
	}
	invocation.LinuxV2Required = true
	invocation.LinuxV2 = &execution.LinuxV2Invocation{
		RunKey: key, Fence: fence, Parent: owner.parent, Anchor: owner.anchor,
		RecoveryEndpoint: recoveryEndpoint, Callbacks: callbacks,
	}
	return invocation, nil
}

func ownerIdentityInV2Invocation(owner *linuxV2OwnerResources, key state.RunKey, fence protocol.Fence, invocation execution.Invocation) bool {
	return key.RunID != "" && key.Generation > 0 && fence.Generation == key.Generation &&
		fence.RuntimeID != "" && fence.RuntimeEpoch > 0 && fence.ClaimID != "" && fence.LeaseToken != "" &&
		owner != nil && owner.config.Runtime.HarnessKind != "" && invocation.LinuxV2Required
}

func (owner *linuxV2OwnerResources) Close() error {
	if owner == nil {
		return nil
	}
	owner.mu.Lock()
	defer owner.mu.Unlock()
	if owner.closed {
		return nil
	}
	owner.closed = true
	if owner.parent == nil {
		return nil
	}
	err := owner.parent.Close()
	owner.parent = nil
	return err
}

func linuxV2FixedNativeHome(owner linuxgate.OwnerConfig) (string, *user.User, error) {
	account, err := user.LookupId(strconv.FormatUint(uint64(owner.BUID), 10))
	if err != nil {
		return "", nil, fmt.Errorf("look up trusted fixed-B account: %w", err)
	}
	if account.Username == "" || account.HomeDir == "" || !filepath.IsAbs(account.HomeDir) || filepath.Clean(account.HomeDir) != account.HomeDir || account.HomeDir == "/" {
		return "", nil, errors.New("fixed-B account has no canonical provisioned HOME")
	}
	home, err := linuxpreflight.LstatCanonicalPath(account.HomeDir)
	if err != nil {
		return "", nil, fmt.Errorf("inspect fixed-B HOME: %w", err)
	}
	identity, err := linuxpreflight.FileIdentity(home)
	if err != nil || !home.IsDir() || identity.UID != owner.BUID || identity.GID != owner.BGID {
		return "", nil, errors.New("fixed-B HOME ownership differs from trusted root-installed UID/GID")
	}
	b := linuxpreflight.ACLSubject{UID: owner.BUID, GID: owner.BGID}
	a := linuxpreflight.ACLSubject{UID: owner.AUID, GID: owner.AGID}
	if err := linuxpreflight.VerifyPathTraversal(account.HomeDir, b); err != nil {
		return "", nil, fmt.Errorf("fixed B cannot traverse HOME: %w", err)
	}
	if err := linuxpreflight.VerifyEffectiveAccess(account.HomeDir, b, 7, 0); err != nil {
		return "", nil, fmt.Errorf("fixed B cannot update its HOME: %w", err)
	}
	if err := linuxpreflight.VerifyEffectiveAccess(account.HomeDir, a, 1, 6); err != nil {
		return "", nil, fmt.Errorf("A cannot stat fixed-B native files without reading or modifying HOME: %w", err)
	}
	return account.HomeDir, account, nil
}

func linuxV2ValidateOwnedDirectory(path string, owner linuxgate.OwnerConfig, statAccessibleByA bool) error {
	info, err := linuxpreflight.LstatCanonicalPath(path)
	if err != nil {
		return err
	}
	identity, err := linuxpreflight.FileIdentity(info)
	if err != nil || !info.IsDir() || identity.UID != owner.BUID || identity.GID != owner.BGID {
		return errors.New("directory must be B-owned on the configured primary group")
	}
	b := linuxpreflight.ACLSubject{UID: owner.BUID, GID: owner.BGID}
	if err := linuxpreflight.VerifyEffectiveAccess(path, b, 7, 0); err != nil {
		return fmt.Errorf("fixed B cannot read, search, and update directory: %w", err)
	}
	if statAccessibleByA {
		a := linuxpreflight.ACLSubject{UID: owner.AUID, GID: owner.AGID}
		if err := linuxpreflight.VerifyPathTraversal(path, a); err != nil {
			return fmt.Errorf("A cannot traverse the fixed-B directory path: %w", err)
		}
		if err := linuxpreflight.VerifyEffectiveAccess(path, a, 1, 6); err != nil {
			return fmt.Errorf("A cannot stat fixed-B session files without listing or changing them: %w", err)
		}
	}
	return nil
}

func linuxV2ValidatePiSessionArguments(args []string, sessionDir string) error {
	seen := false
	for index := 0; index < len(args); index++ {
		value := ""
		switch {
		case args[index] == "--session-dir":
			if index+1 >= len(args) {
				return errors.New("Pi --session-dir requires a fixed-B session path")
			}
			index++
			value = args[index]
		case strings.HasPrefix(args[index], "--session-dir="):
			value = strings.TrimPrefix(args[index], "--session-dir=")
		default:
			continue
		}
		if seen || value != sessionDir {
			return errors.New("Pi session directory must be the provisioned fixed-B session path")
		}
		seen = true
	}
	return nil
}

func linuxV2ValidateAmbientCredentialAllowlist(values []string) error {
	for _, value := range values {
		name := strings.ToUpper(value)
		if strings.Contains(name, "API_KEY") || strings.Contains(name, "ACCESS_KEY") || strings.HasSuffix(name, "_KEY") ||
			strings.HasSuffix(name, "_TOKEN") || strings.HasSuffix(name, "_SECRET") ||
			strings.Contains(name, "PASSWORD") || strings.Contains(name, "CREDENTIAL") || strings.Contains(name, "PROXY") ||
			strings.HasPrefix(name, "GIT_CONFIG") || name == "GIT_ASKPASS" || name == "GIT_SSH_COMMAND" ||
			name == "SSH_AUTH_SOCK" || name == "SSH_AGENT_PID" ||
			strings.HasPrefix(name, "XDG_") && !linuxV2FixedBEnvironmentKey(name) {
			return fmt.Errorf("Linux native B cannot inherit daemon environment credential or Git override %q", value)
		}
	}
	return nil
}

func linuxV2FixedBEnvironmentKey(name string) bool {
	switch name {
	case "HOME", "USER", "LOGNAME", "TMPDIR", "TEMP", "TMP", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "PI_CODING_AGENT_DIR":
		return true
	default:
		return false
	}
}

func (daemon *daemon) persistLinuxV2AdmissionMutation(
	store journalStore,
	key state.RunKey,
	fence protocol.Fence,
	stage string,
	write func(liveOwners map[state.RunKey]protocol.Fence) (state.RunJournal, error),
	matches func(state.RunJournal) bool,
) error {
	return daemon.persistLinuxV2Mutation(store, key, fence, stage, func() (state.RunJournal, error) {
		var updated state.RunJournal
		var writeErr error
		admissionErr := daemon.withLinuxV2NativeAdmission(context.Background(), key, func(liveOwners map[state.RunKey]protocol.Fence) error {
			updated, writeErr = write(liveOwners)
			return writeErr
		})
		if admissionErr != nil {
			return state.RunJournal{}, admissionErr
		}
		return updated, nil
	}, matches)
}

// linuxV2JournalCallbacks binds every execution-side mutation to one existing
// RunJournal and the claim fence that App accepted. The helper and anchor only
// return observations; all durable authority transitions stay in Store.
func (daemon *daemon) linuxV2JournalCallbacks(key state.RunKey, fence protocol.Fence) execution.LinuxV2JournalCallbacks {
	store := daemon.store
	mutate := func(stage string, write func() (state.RunJournal, error), matches func(state.RunJournal) bool) error {
		return daemon.persistLinuxV2Mutation(store, key, fence, stage, write, matches)
	}
	mutateAdmitted := func(stage string, write func(liveOwners map[state.RunKey]protocol.Fence) (state.RunJournal, error), matches func(state.RunJournal) bool) error {
		return daemon.persistLinuxV2AdmissionMutation(store, key, fence, stage, write, matches)
	}
	cgroupMatches := func(after state.LinuxCgroupReservation) func(state.RunJournal) bool {
		return func(journal state.RunJournal) bool {
			return journal.ContainmentCgroup != nil && journal.ContainmentCgroup.Equal(after)
		}
	}
	return execution.LinuxV2JournalCallbacks{
		CheckNativeAdmission: func() error {
			return daemon.checkLinuxV2NativeAdmission(context.Background(), key, fence)
		},
		Reserve: func(value state.LinuxCgroupReservation) error {
			value = value.Clone()
			return mutateAdmitted("reserve cgroup leaf", func(liveOwners map[state.RunKey]protocol.Fence) (state.RunJournal, error) {
				return store.ReserveLinuxCgroup(key, fence, value, liveOwners)
			}, cgroupMatches(value))
		},
		MarkCreateStarted: func(expected state.LinuxCgroupReservation) error {
			expected = expected.Clone()
			after := expected.Clone()
			after.CreateStarted = true
			return mutateAdmitted("mark cgroup creation started", func(liveOwners map[state.RunKey]protocol.Fence) (state.RunJournal, error) {
				return store.MarkLinuxCgroupCreateStarted(key, fence, expected, liveOwners)
			}, cgroupMatches(after))
		},
		BindLeaf: func(expected state.LinuxCgroupReservation, leaf authority.LinuxCgroupIdentity) error {
			expected = expected.Clone()
			leafCopy := leaf
			after := expected.Clone()
			after.LeafIdentity = &leafCopy
			return mutate("bind pinned cgroup leaf", func() (state.RunJournal, error) {
				return store.BindLinuxCgroupLeaf(key, expected, leaf)
			}, cgroupMatches(after))
		},
		BindHelper: func(expected state.LinuxCgroupReservation, helper authority.LinuxCgroupProcessIdentity) error {
			expected = expected.Clone()
			helperCopy := helper
			after := expected.Clone()
			after.Helper = &helperCopy
			return mutate("bind owner helper", func() (state.RunJournal, error) {
				return store.BindLinuxCgroupHelper(key, expected, helper)
			}, cgroupMatches(after))
		},
		BindLauncher: func(expected state.LinuxCgroupReservation, launcher authority.LinuxCgroupProcessIdentity) error {
			expected = expected.Clone()
			launcherCopy := launcher
			after := expected.Clone()
			after.Launcher = &launcherCopy
			return mutate("bind root launcher", func() (state.RunJournal, error) {
				return store.BindLinuxCgroupLauncher(key, expected, launcher)
			}, cgroupMatches(after))
		},
		ArmLauncherGrant: func(expected state.LinuxCgroupReservation) error {
			expected = expected.Clone()
			after := expected.Clone()
			after.LauncherGrantPossible = true
			return mutateAdmitted("arm launcher grant", func(liveOwners map[state.RunKey]protocol.Fence) (state.RunJournal, error) {
				return store.ArmLinuxCgroupLauncherGrant(key, fence, expected, liveOwners)
			}, cgroupMatches(after))
		},
		RecordLauncherExit: func(expected state.LinuxCgroupReservation, proof authority.LinuxCgroupExitProof) error {
			expected = expected.Clone()
			proofCopy := proof
			after := expected.Clone()
			after.LauncherExit = &proofCopy
			return mutate("record root launcher wait", func() (state.RunJournal, error) {
				return store.RecordLinuxCgroupLauncherExit(key, expected, proof)
			}, cgroupMatches(after))
		},
		RecordHelperExit: func(expected state.LinuxCgroupReservation, proof authority.LinuxCgroupExitProof) error {
			expected = expected.Clone()
			if expected.Helper == nil || expected.HelperExit != nil || !proof.ValidFor(*expected.Helper, expected.Anchor) {
				return errors.New("helper exit proof does not match the exact reserved helper and anchor")
			}
			proofCopy := proof
			after := expected.Clone()
			after.HelperExit = &proofCopy
			return mutate("record exact helper wait/reap", func() (state.RunJournal, error) {
				return store.RecordLinuxCgroupHelperExit(key, expected, proof)
			}, cgroupMatches(after))
		},
		BindGate: func(expected state.LinuxCgroupReservation, gate authority.LinuxCgroupGateIdentity) error {
			expected = expected.Clone()
			gateCopy := gate
			after := expected.Clone()
			after.Gate = &gateCopy
			return mutate("bind trusted A gate", func() (state.RunJournal, error) {
				return store.BindLinuxCgroupGate(key, expected, gate)
			}, cgroupMatches(after))
		},
		PrepareHandoff: func(handoff authority.SupervisorHandoff) error {
			handoff = handoff.Clone()
			return mutate("prepare v2 handoff", func() (state.RunJournal, error) {
				return store.PrepareSupervisorHandoff(key, handoff)
			}, func(journal state.RunJournal) bool {
				return journal.ContainmentHandoff != nil && journal.ContainmentHandoff.Equal(handoff)
			})
		},
		BindHandoffV2: func(expected authority.SupervisorHandoff, helper, mirror authority.LinuxCgroupProcessIdentity) error {
			expected = expected.Clone()
			helperCopy, mirrorCopy := helper, mirror
			after := expected.Clone()
			after.SupervisorPID = helper.PID
			after.SupervisorIdentity = helper.Identity
			after.Mirror = &mirrorCopy
			return mutate("bind v2 handoff owners", func() (state.RunJournal, error) {
				return store.BindSupervisorHandoffV2(key, expected, helperCopy, mirrorCopy)
			}, func(journal state.RunJournal) bool {
				return journal.ContainmentHandoff != nil && journal.ContainmentHandoff.Equal(after) &&
					journal.ContainmentCgroup != nil && journal.ContainmentCgroup.Helper != nil &&
					journal.ContainmentCgroup.Helper.Equal(helperCopy) && journal.ContainmentCgroup.Mirror != nil &&
					journal.ContainmentCgroup.Mirror.Equal(mirrorCopy)
			})
		},
		CommitHandoff: func(handoff authority.SupervisorHandoff, startedAt time.Time) error {
			handoff = handoff.Clone()
			value, valueErr := handoff.ToSupervisor()
			if valueErr != nil {
				return fmt.Errorf("convert v2 handoff for commit: %w", valueErr)
			}
			value.StopReceipt = nil
			return mutate("commit v2 handoff", func() (state.RunJournal, error) {
				return store.CommitSupervisorHandoff(key, handoff, startedAt)
			}, func(journal state.RunJournal) bool {
				return journal.ContainmentHandoff == nil && journal.ContainmentAuthority != nil &&
					journal.ContainmentAuthority.Equal(value) && journal.PID == value.TargetPID &&
					journal.ProcessIdentity == value.TargetIdentity && journal.StartedAt.Equal(startedAt) &&
					journal.ContainmentCgroup != nil && linuxV2ReservationMatchesHandoff(*journal.ContainmentCgroup, handoff)
			})
		},
		RecordStopReceipt: func(handoff authority.SupervisorHandoff, receipt authority.StopReceipt) error {
			handoff = handoff.Clone()
			receipt = cloneLinuxV2StopReceipt(receipt)
			return mutate("record v2 physical stop receipt", func() (state.RunJournal, error) {
				return store.RecordSupervisorHandoffStopReceipt(key, handoff, receipt)
			}, func(journal state.RunJournal) bool {
				return linuxV2JournalHasStopReceipt(journal, handoff, receipt)
			})
		},
		RecordPreGateStopReceipt: func(expected state.LinuxCgroupReservation, receipt authority.LinuxCgroupPreGateStopReceipt) error {
			expected = expected.Clone()
			receipt = receipt.Clone()
			after := expected.Clone()
			receiptCopy := receipt.Clone()
			after.PreGateStopReceipt = &receiptCopy
			return mutate("record authenticated pre-gate stop receipt", func() (state.RunJournal, error) {
				return store.RecordLinuxCgroupPreGateStopReceipt(key, expected, receipt)
			}, cgroupMatches(after))
		},
		AbortReservation: func(expected state.LinuxCgroupReservation, proof authority.LinuxCgroupReservationAbortProof) error {
			expected = expected.Clone()
			proof = proof.Clone()
			if expected.Validate() != nil || expected.Gate != nil || expected.LauncherGrantPossible || expected.PreGateStopReceipt != nil ||
				expected.AbortProof != nil || !proof.ValidFor(expected.LaunchToken, expected.Parent, expected.LeafName,
				expected.CreateStarted, expected.OwnerUID, expected.Anchor, *expected.Mirror,
				expected.Helper, expected.Launcher) {
				return errors.New("reservation abort requires the exact pre-effect producer-fencing proof")
			}
			after := expected.Clone()
			proofCopy := proof.Clone()
			after.AbortProof = &proofCopy
			return mutate("abort fenced no-target reservation", func() (state.RunJournal, error) {
				return store.AbortLinuxCgroupReservation(key, expected, proof)
			}, cgroupMatches(after))
		},
		ClearHandoffV2: func(handoff authority.SupervisorHandoff, release platform.LinuxCgroupV2Release) error {
			handoff = handoff.Clone()
			proof, issued := release.Snapshot()
			if !issued {
				return errors.New("v2 handoff clear requires an opaque platform release")
			}
			return mutate("clear released v2 handoff", func() (state.RunJournal, error) {
				return store.ClearSupervisorHandoffV2(key, handoff, release)
			}, func(journal state.RunJournal) bool {
				return journal.ContainmentHandoff == nil && journal.ContainmentAuthority == nil &&
					journal.ContainmentCgroup == nil && !journal.HasProcessDetails() &&
					journal.ContainmentCgroupReleaseProof != nil && journal.ContainmentCgroupReleaseProof.Equal(proof)
			})
		},
		ClearProcessDetailsV2: func(pid int, identity string, release platform.LinuxCgroupV2Release) error {
			proof, issued := release.Snapshot()
			if !issued || proof.TargetPID != pid || proof.TargetIdentity != identity {
				return errors.New("v2 process clear requires the matching opaque platform release")
			}
			return mutate("clear receipt-released v2 process", func() (state.RunJournal, error) {
				return store.ClearProcessDetailsV2(key, pid, identity, release)
			}, func(journal state.RunJournal) bool {
				return !journal.HasProcessDetails() && journal.PID == 0 && journal.ProcessIdentity == "" &&
					journal.StartedAt.IsZero() && journal.ContainmentAuthority == nil &&
					journal.ContainmentHandoff == nil && journal.ContainmentCgroup == nil &&
					journal.ContainmentCgroupReleaseProof != nil && journal.ContainmentCgroupReleaseProof.Equal(proof)
			})
		},
		ClearReservationV2: func(expected state.LinuxCgroupReservation, release platform.LinuxCgroupV2Release) error {
			expected = expected.Clone()
			proof, issued := release.SnapshotPreGate()
			if !issued {
				return errors.New("pre-gate reservation clear requires an opaque platform release")
			}
			return mutate("clear receipt-released pre-gate reservation", func() (state.RunJournal, error) {
				return store.ClearLinuxCgroupReservationV2(key, expected, release)
			}, func(journal state.RunJournal) bool {
				return journal.ContainmentCgroup == nil && journal.ContainmentAuthority == nil &&
					journal.ContainmentHandoff == nil && !journal.HasProcessDetails() &&
					journal.ContainmentCgroupPreGateReleaseProof != nil &&
					journal.ContainmentCgroupPreGateReleaseProof.Equal(proof)
			})
		},
	}
}

func linuxV2ReservationMatchesHandoff(reservation state.LinuxCgroupReservation, handoff authority.SupervisorHandoff) bool {
	if reservation.Version != state.LinuxCgroupReservationVersion || handoff.Version != authority.SupervisorHandoffVersionV2 ||
		reservation.LaunchToken != handoff.LaunchToken || reservation.Secret != handoff.Secret ||
		reservation.PipeToken != handoff.PipeToken || reservation.JobID != handoff.JobID ||
		reservation.RecoveryEndpoint != handoff.OwnerContext || !reservation.CreateStarted || !reservation.LauncherGrantPossible ||
		reservation.OwnerUID != handoff.OwnerUID || reservation.LauncherUID != handoff.LauncherUID ||
		reservation.LeafIdentity == nil || handoff.CgroupIdentity == nil || !reservation.LeafIdentity.Equal(*handoff.CgroupIdentity) ||
		reservation.Helper == nil || reservation.Helper.PID != handoff.SupervisorPID ||
		reservation.Helper.Identity != handoff.SupervisorIdentity || reservation.Launcher == nil ||
		reservation.Launcher.PID != handoff.LauncherPID || reservation.Launcher.Identity != handoff.LauncherIdentity ||
		reservation.LauncherExit == nil || handoff.LauncherExit == nil || !reservation.LauncherExit.Equal(*handoff.LauncherExit) ||
		reservation.Gate == nil || reservation.Gate.Process.PID != handoff.TargetPID ||
		reservation.Gate.Process.Identity != handoff.TargetIdentity || reservation.Gate.BirthKind != handoff.TargetBirthKind ||
		reservation.Mirror == nil || handoff.Mirror == nil || !reservation.Mirror.Equal(*handoff.Mirror) ||
		reservation.Anchor.PID != handoff.AnchorPID || reservation.Anchor.Identity != handoff.AnchorIdentity {
		return false
	}
	return true
}

func linuxV2JournalHasStopReceipt(journal state.RunJournal, handoff authority.SupervisorHandoff, receipt authority.StopReceipt) bool {
	baseHandoff := handoff.Clone()
	baseHandoff.StopReceipt = nil
	if journal.ContainmentCgroup == nil || !linuxV2ReservationMatchesHandoff(*journal.ContainmentCgroup, baseHandoff) {
		return false
	}
	if journal.ContainmentHandoff != nil {
		current := journal.ContainmentHandoff.Clone()
		if current.StopReceipt == nil || !current.StopReceipt.Equal(receipt) {
			return false
		}
		current.StopReceipt = nil
		return current.Equal(baseHandoff)
	}
	if journal.ContainmentAuthority == nil || journal.ContainmentAuthority.StopReceipt == nil ||
		!journal.ContainmentAuthority.StopReceipt.Equal(receipt) {
		return false
	}
	expected, err := baseHandoff.ToSupervisor()
	if err != nil {
		return false
	}
	current := journal.ContainmentAuthority.Clone()
	current.StopReceipt = nil
	expected.StopReceipt = nil
	return current.Equal(expected) && journal.PID == expected.TargetPID && journal.ProcessIdentity == expected.TargetIdentity
}

func (daemon *daemon) persistLinuxV2Mutation(
	store journalStore,
	key state.RunKey,
	fence protocol.Fence,
	stage string,
	write func() (state.RunJournal, error),
	matches func(state.RunJournal) bool,
) error {
	daemon.storeLifetimeMu.RLock()
	defer daemon.storeLifetimeMu.RUnlock()
	if daemon.storeClosing || store == nil || store != daemon.store {
		return errDaemonStoreClosing
	}
	if journal, err := store.LoadJournal(key); err != nil {
		return fmt.Errorf("verify v2 %s subject before mutation: %w", stage, err)
	} else if !linuxV2JournalMatchesFence(journal, key, fence) {
		return fmt.Errorf("v2 %s subject no longer matches the exact RunKey and claim fence", stage)
	}
	journal, err := write()
	if err == nil {
		if !linuxV2JournalMatchesFence(journal, key, fence) || !matches(journal) {
			return fmt.Errorf("v2 %s mutation returned a mismatched journal subject", stage)
		}
		return nil
	}
	firstErr := err

	// The first error may follow rename but precede the directory-sync ACK.
	// Re-submit the exact same Store CAS to obtain a new persistence barrier;
	// readback alone never upgrades an unknown write to durable authority.
	replayed, replayErr := write()
	if replayErr != nil {
		return errors.Join(firstErr, fmt.Errorf("replay exact v2 %s mutation: %w", stage, replayErr))
	}
	if !linuxV2JournalMatchesFence(replayed, key, fence) || !matches(replayed) {
		return errors.Join(firstErr, fmt.Errorf("replayed v2 %s mutation returned a mismatched journal subject", stage))
	}
	readback, readErr := store.LoadJournal(key)
	if readErr != nil {
		return errors.Join(firstErr, fmt.Errorf("read back replayed v2 %s mutation: %w", stage, readErr))
	}
	if !linuxV2JournalMatchesFence(readback, key, fence) || !matches(readback) {
		return errors.Join(firstErr, fmt.Errorf("replayed v2 %s mutation readback differs from the exact subject", stage))
	}
	return nil
}

func cloneLinuxV2StopReceipt(receipt authority.StopReceipt) authority.StopReceipt {
	owner := authority.Supervisor{StopReceipt: &receipt}.Clone()
	return *owner.StopReceipt
}

func linuxV2JournalMatchesFence(journal state.RunJournal, key state.RunKey, fence protocol.Fence) bool {
	return journal.RunID == key.RunID && journal.Generation == key.Generation &&
		fence.Generation == key.Generation && journal.RuntimeID == fence.RuntimeID &&
		journal.ClaimedRuntimeEpoch == fence.RuntimeEpoch && journal.ClaimID == fence.ClaimID &&
		journal.LeaseToken == fence.LeaseToken
}

func sameOptionalEqual[T interface{ Equal(T) bool }](left, right *T) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return (*left).Equal(*right)
}
