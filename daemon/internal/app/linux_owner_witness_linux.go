//go:build linux && amd64

package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/config"
	"github.com/wxxb789/symmetry/daemon/internal/control"
	"github.com/wxxb789/symmetry/daemon/internal/execution"
	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/harness/claude"
	"github.com/wxxb789/symmetry/daemon/internal/harness/codex"
	"github.com/wxxb789/symmetry/daemon/internal/harness/opencode"
	"github.com/wxxb789/symmetry/daemon/internal/harness/pi"
	"github.com/wxxb789/symmetry/daemon/internal/linuxpreflight"
	"github.com/wxxb789/symmetry/daemon/internal/protocol"
	"github.com/wxxb789/symmetry/daemon/internal/state"
	"github.com/wxxb789/symmetry/daemon/internal/workspace"
	linuxgate "github.com/wxxb789/symmetry/daemon/native/linux-gate/protocol"
)

const (
	LinuxV2NativeOwnerWitnessEnvironment = "SYMMETRY_PRODUCTION_LINUX_V2_NATIVE_WITNESS"
	linuxV2NativeOwnerWitnessRoot        = "/opt/symmetry-owner-test"
	// This is the sole witness data path outside the fixture root. Config must
	// match the root-installed OwnerConfig and App pins its exact private inode.
	linuxV2NativeOwnerWitnessStateDir   = "/var/lib/symmetry-v2"
	linuxV2NativeWitnessRequestMax      = 1 << 20
	linuxV2NativeOwnerWitnessTimeoutMax = 30
	linuxV2NativeOwnerWitnessPoll       = 25 * time.Millisecond
	linuxV2NativeOwnerWitnessHookEnv    = "SYMMETRY_LINUX_V2_NATIVE_HOOK_MARKER_ROOT"
)

const (
	linuxV2NativeWitnessReserveStage     = "reservation_durable"
	linuxV2NativeWitnessCreateStage      = "create_started"
	linuxV2NativeWitnessLeafStage        = "leaf_bound"
	linuxV2NativeWitnessHelperStage      = "helper_bound"
	linuxV2NativeWitnessLauncherStage    = "launcher_bound"
	linuxV2NativeWitnessGateStage        = "gate_bound"
	linuxV2NativeWitnessPrepareStage     = "handoff_prepared"
	linuxV2NativeWitnessCommitStage      = "handoff_committed"
	linuxV2NativeWitnessLeaseStage       = "lease_armed"
	linuxV2NativeWitnessCheckoutStage    = "checkout_ready"
	linuxV2NativeWitnessReleaseStage     = "native_release"
	linuxV2NativeWitnessTurnStage        = "native_turn_started"
	linuxV2NativeWitnessStopReceiptStage = "stop_receipt_durable"
	linuxV2NativeWitnessLeafRemovedStage = "leaf_removed"
	// journal_cleared covers the v2 containment handoff/authority fields. A
	// retained candidate clone may still keep the workspace journal claimed.
	linuxV2NativeWitnessClearedStage  = "journal_cleared"
	linuxV2NativeWitnessChildStage    = "detached_child_live"
	linuxV2NativeWitnessCodexArtifact = "symmetry-codex-smoke.txt"
)

var (
	errLinuxV2NativeWitnessReplayTargetMissing = errors.New("replay-required owner witness RunKey is absent")
)

type linuxV2NativeWitnessNativeReleaseState string

const (
	linuxV2NativeWitnessNativeReleaseNotReleased linuxV2NativeWitnessNativeReleaseState = "not_released"
	linuxV2NativeWitnessNativeReleaseReleased    linuxV2NativeWitnessNativeReleaseState = "released"
	linuxV2NativeWitnessNativeReleaseUnknown     linuxV2NativeWitnessNativeReleaseState = "unknown"
)

func linuxV2NativeWitnessStageReleaseState(stage string) (linuxV2NativeWitnessNativeReleaseState, bool) {
	switch stage {
	case linuxV2NativeWitnessReserveStage, linuxV2NativeWitnessCreateStage, linuxV2NativeWitnessLeafStage,
		linuxV2NativeWitnessHelperStage, linuxV2NativeWitnessLauncherStage, linuxV2NativeWitnessGateStage,
		linuxV2NativeWitnessPrepareStage, linuxV2NativeWitnessCommitStage, linuxV2NativeWitnessLeaseStage,
		linuxV2NativeWitnessCheckoutStage:
		return linuxV2NativeWitnessNativeReleaseNotReleased, true
	case linuxV2NativeWitnessReleaseStage, linuxV2NativeWitnessTurnStage,
		linuxV2NativeWitnessChildStage:
		return linuxV2NativeWitnessNativeReleaseReleased, true
	case linuxV2NativeWitnessStopReceiptStage, linuxV2NativeWitnessLeafRemovedStage, linuxV2NativeWitnessClearedStage:
		return linuxV2NativeWitnessNativeReleaseUnknown, false
	default:
		return linuxV2NativeWitnessNativeReleaseUnknown, false
	}
}

func linuxV2NativeWitnessValidReleaseState(value linuxV2NativeWitnessNativeReleaseState) bool {
	return value == linuxV2NativeWitnessNativeReleaseNotReleased || value == linuxV2NativeWitnessNativeReleaseReleased ||
		value == linuxV2NativeWitnessNativeReleaseUnknown
}

type linuxV2NativeWitnessRunKey struct {
	RunID      string `json:"run_id"`
	Generation int64  `json:"generation"`
}

type linuxV2NativeWitnessBarrier struct {
	Directory      string `json:"directory"`
	TimeoutSeconds int    `json:"timeout_seconds"`
	HoldAfter      string `json:"hold_after"`
	ReleaseFile    string `json:"release_file,omitempty"`
}

type linuxV2NativeWitnessRequest struct {
	Version        int                         `json:"version"`
	Case           string                      `json:"case"`
	Harness        string                      `json:"harness"`
	RunKey         linuxV2NativeWitnessRunKey  `json:"run_key"`
	ReplayRequired bool                        `json:"replay_required,omitempty"`
	Fence          protocol.Fence              `json:"fence"`
	Claim          protocol.ClaimResponse      `json:"-"`
	Subject        protocol.Subject            `json:"subject"`
	Barrier        linuxV2NativeWitnessBarrier `json:"barrier"`
	DropAckAfter   string                      `json:"drop_ack_after,omitempty"`
}

type linuxV2NativeWitnessFenceSummary struct {
	RuntimeID    string `json:"runtime_id"`
	RuntimeEpoch int64  `json:"runtime_epoch"`
	Generation   int64  `json:"generation"`
	ClaimID      string `json:"claim_id"`
}

type linuxV2NativeWitnessProcess struct {
	PID      int    `json:"pid,omitempty"`
	Identity string `json:"identity,omitempty"`
}

type linuxV2NativeWitnessStages struct {
	ReservationDurable bool `json:"reservation_durable"`
	CreateStarted      bool `json:"create_started"`
	LeafBound          bool `json:"leaf_bound"`
	HelperBound        bool `json:"helper_bound"`
	LauncherBound      bool `json:"launcher_bound"`
	GateBound          bool `json:"gate_bound"`
	HandoffPrepared    bool `json:"handoff_prepared"`
	HandoffCommitted   bool `json:"handoff_committed"`
	InitialLeaseAcked  bool `json:"initial_lease_acked"`
	CheckoutReady      bool `json:"checkout_ready"`
	NativeReleased     bool `json:"native_released"`
	NativeTurnStarted  bool `json:"native_turn_started"`
	StopReceiptDurable bool `json:"stop_receipt_durable"`
	LeafRemoved        bool `json:"leaf_removed"`
	JournalCleared     bool `json:"journal_cleared"`
	DetachedChildLive  bool `json:"detached_child_live"`
}

type linuxV2NativeWitnessTarget struct {
	PID              int                           `json:"pid,omitempty"`
	Identity         string                        `json:"identity,omitempty"`
	PIDFDVerified    bool                          `json:"pidfd_verified"`
	HostUID          uint32                        `json:"host_uid,omitempty"`
	UserNamespace    linuxV2NativeWitnessNamespace `json:"user_namespace"`
	NetworkNamespace linuxV2NativeWitnessNamespace `json:"network_namespace"`
	SamePIDExec      bool                          `json:"same_pid_exec"`
}

type linuxV2NativeWitnessNamespace struct {
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
}

type linuxV2NativeWitnessOwners struct {
	Anchor   linuxV2NativeWitnessProcess `json:"anchor"`
	Helper   linuxV2NativeWitnessProcess `json:"helper"`
	Launcher linuxV2NativeWitnessProcess `json:"launcher"`
	Gate     linuxV2NativeWitnessProcess `json:"gate"`
	Reaper   linuxV2NativeWitnessProcess `json:"reaper"`
}

type linuxV2NativeWitnessLeaf struct {
	Version       int    `json:"version,omitempty"`
	ParentMountID uint64 `json:"parent_mount_id,omitempty"`
	ParentDevice  uint64 `json:"parent_device,omitempty"`
	ParentInode   uint64 `json:"parent_inode,omitempty"`
	Device        uint64 `json:"device,omitempty"`
	Inode         uint64 `json:"inode,omitempty"`
	NameSHA256    string `json:"name_sha256,omitempty"`
	Removed       bool   `json:"removed"`
}

type linuxV2NativeWitnessClone struct {
	IntentSHA256   string `json:"intent_sha256,omitempty"`
	SeedDigest     string `json:"seed_digest,omitempty"`
	CheckoutReady  bool   `json:"checkout_ready"`
	CheckoutDevice uint64 `json:"checkout_device,omitempty"`
	CheckoutInode  uint64 `json:"checkout_inode,omitempty"`
	Retention      string `json:"retention,omitempty"`
}

type linuxV2NativeWitnessExit struct {
	PID      int    `json:"pid,omitempty"`
	Identity string `json:"identity,omitempty"`
	Waited   bool   `json:"waited"`
	Reaped   bool   `json:"reaped"`
}

type linuxV2NativeWitnessStop struct {
	ReceiptVersion      int                         `json:"receipt_version,omitempty"`
	ReceiptStatus       string                      `json:"receipt_status,omitempty"`
	ProofKind           string                      `json:"proof_kind,omitempty"`
	Issuer              linuxV2NativeWitnessProcess `json:"issuer"`
	Reaper              linuxV2NativeWitnessProcess `json:"reaper"`
	KillAcknowledged    bool                        `json:"kill_acknowledged"`
	PopulatedZero       bool                        `json:"populated_zero"`
	NoMigrationObserved bool                        `json:"no_migration_observed"`
	ProducerFenced      bool                        `json:"producer_fenced"`
	DescendantsReaped   bool                        `json:"descendants_reaped"`
	LauncherExit        linuxV2NativeWitnessExit    `json:"launcher_exit"`
	GateExit            linuxV2NativeWitnessExit    `json:"gate_exit"`
	HelperExit          *linuxV2NativeWitnessExit   `json:"helper_exit,omitempty"`
}

type linuxV2NativeWitnessRelease struct {
	Version               int    `json:"version,omitempty"`
	LeafDisposition       string `json:"leaf_disposition,omitempty"`
	OpaquePlatformRelease bool   `json:"opaque_platform_release"`
	LeafRemoved           bool   `json:"leaf_removed"`
	ClearPersisted        bool   `json:"clear_persisted"`
	AnchorRetired         bool   `json:"anchor_retired"`
}

type linuxV2NativeWitnessProviderAction struct {
	Attempted      bool   `json:"attempted"`
	CompletedCount int    `json:"completed_count"`
	Outcome        string `json:"outcome,omitempty"`
}

type linuxV2NativeWitnessHealth struct {
	Attempted                bool                          `json:"attempted"`
	Healthy                  bool                          `json:"healthy"`
	PeerVerified             bool                          `json:"peer_verified"`
	PeerPID                  int                           `json:"peer_pid,omitempty"`
	PeerIdentity             string                        `json:"peer_identity,omitempty"`
	NetworkNamespaceVerified bool                          `json:"network_namespace_verified"`
	NetworkNamespace         linuxV2NativeWitnessNamespace `json:"network_namespace"`
}

type linuxV2NativeWitnessDetachedChild struct {
	PID                    int    `json:"pid"`
	Identity               string `json:"identity"`
	ParentPID              int    `json:"parent_pid"`
	ProcessGroup           int    `json:"process_group"`
	SessionID              int    `json:"session_id"`
	PIDFDVerified          bool   `json:"pidfd_verified"`
	LeafMembershipVerified bool   `json:"leaf_membership_verified"`
	AnchorReaped           bool   `json:"anchor_reaped"`
}

type linuxV2NativeWitnessCodex struct {
	ResultKind     string `json:"result_kind"`
	SemanticKind   string `json:"semantic_kind,omitempty"`
	ArtifactSHA256 string `json:"artifact_sha256"`
	UsageEvents    uint64 `json:"usage_events"`
}

type linuxV2NativeWitnessContainment struct {
	NativeOpenReached bool `json:"native_open_reached"`
}

type linuxV2NativeWitnessSummary struct {
	Version                   int                                    `json:"version"`
	Case                      string                                 `json:"case"`
	Harness                   string                                 `json:"harness"`
	NativeVersion             string                                 `json:"native_version"`
	InstalledOwnerVerified    bool                                   `json:"installed_owner_verified"`
	NativeReleaseState        linuxV2NativeWitnessNativeReleaseState `json:"native_release_state"`
	Outcome                   string                                 `json:"outcome"`
	RecoveryState             string                                 `json:"recovery_state,omitempty"`
	ResponseLostAfter         string                                 `json:"response_lost_after,omitempty"`
	HelperDropObserved        bool                                   `json:"helper_drop_observed"`
	HelperDropOperation       string                                 `json:"helper_drop_operation,omitempty"`
	JournalUnproven           bool                                   `json:"journal_unproven"`
	WorkspaceRecoveryRequired bool                                   `json:"workspace_recovery_required"`
	WorkspaceJournalCleared   bool                                   `json:"workspace_journal_cleared"`
	NoTargetAbort             bool                                   `json:"no_target_abort"`
	FailureCategory           string                                 `json:"failure_category"`
	RunKey                    linuxV2NativeWitnessRunKey             `json:"run_key"`
	Fence                     linuxV2NativeWitnessFenceSummary       `json:"fence"`
	Subject                   protocol.Subject                       `json:"subject"`
	Stages                    linuxV2NativeWitnessStages             `json:"stages"`
	Target                    linuxV2NativeWitnessTarget             `json:"target"`
	Owners                    linuxV2NativeWitnessOwners             `json:"owners"`
	Leaf                      linuxV2NativeWitnessLeaf               `json:"leaf"`
	Clone                     linuxV2NativeWitnessClone              `json:"clone"`
	Stop                      linuxV2NativeWitnessStop               `json:"stop"`
	Release                   linuxV2NativeWitnessRelease            `json:"release"`
	ProviderAction            linuxV2NativeWitnessProviderAction     `json:"provider_action"`
	Health                    linuxV2NativeWitnessHealth             `json:"health"`
	DetachedChild             *linuxV2NativeWitnessDetachedChild     `json:"detached_child,omitempty"`
	Codex                     *linuxV2NativeWitnessCodex             `json:"codex,omitempty"`
	PiTurns                   *pi.TurnCounts                         `json:"pi_turns,omitempty"`
	NativeBinary              string                                 `json:"native_binary,omitempty"`
	NativeBinarySHA256        string                                 `json:"native_binary_sha256,omitempty"`
	Containment               *linuxV2NativeWitnessContainment       `json:"containment,omitempty"`
	OwnerLoss                 *linuxV2NativeWitnessOwnerLoss         `json:"owner_loss,omitempty"`
}

type linuxV2NativeWitnessStageMarker struct {
	Version            int                                    `json:"version"`
	Case               string                                 `json:"case"`
	Stage              string                                 `json:"stage"`
	HoldAfter          string                                 `json:"hold_after"`
	DropAckAfter       string                                 `json:"drop_ack_after,omitempty"`
	NativeReleaseState linuxV2NativeWitnessNativeReleaseState `json:"native_release_state"`
	RunKey             linuxV2NativeWitnessRunKey             `json:"run_key"`
	Target             linuxV2NativeWitnessTarget             `json:"target"`
	Owners             linuxV2NativeWitnessOwners             `json:"owners"`
	Leaf               linuxV2NativeWitnessLeaf               `json:"leaf"`
	Stop               linuxV2NativeWitnessStop               `json:"stop"`
	Release            linuxV2NativeWitnessRelease            `json:"release"`
	DetachedChild      *linuxV2NativeWitnessDetachedChild     `json:"detached_child,omitempty"`
}

type linuxV2NativeWitnessRun struct {
	mu                   sync.Mutex
	ctx                  context.Context
	request              linuxV2NativeWitnessRequest
	config               config.Config
	ownerConfig          linuxgate.OwnerConfig
	barrier              *linuxV2NativeWitnessBarriers
	stages               linuxV2NativeWitnessStages
	summary              linuxV2NativeWitnessSummary
	process              Process
	peer                 *execution.LinuxV2Peer
	prepared             workspace.Prepared
	grant                authority.LinuxCloneGrant
	cloneWorkspace       linuxV2CloneWorkspace
	child                *linuxV2NativeWitnessDetachedChild
	childPIDFD           *os.File
	nativeEnvironment    []string
	runnerBarrierRestore func()
	runnerBarrierErr     error
}

// RunLinuxV2NativeOwnerWitness is an opt-in production-boundary test path. It
// bypasses Control registration and scheduling, but uses the installed shared
// StateDir and normal App claim/clone CAS, Linux v2 Runner, pinned adapters,
// peer checks, and stop receipt/release path. Fixture inputs and workspaces
// remain restricted to the fixed test root.
func RunLinuxV2NativeOwnerWitness(ctx context.Context, configPath, requestPath string, output io.Writer) (resultErr error) {
	if os.Getenv(LinuxV2NativeOwnerWitnessEnvironment) != "1" {
		return errors.New("Linux v2 native owner witness is disabled")
	}
	if ctx == nil || output == nil {
		return errors.New("Linux v2 native owner witness requires a context and output writer")
	}
	if err := validateLinuxV2NativeWitnessPath(configPath); err != nil {
		return fmt.Errorf("validate owner witness config path: %w", err)
	}
	if err := validateLinuxV2NativeWitnessPath(requestPath); err != nil {
		return fmt.Errorf("validate owner witness request path: %w", err)
	}
	ownerConfig, err := linuxgate.ReadInstalledOwnerConfig()
	if err != nil {
		return fmt.Errorf("read trusted Linux A/B owner config: %w", err)
	}
	if err := validateLinuxV2NativeWitnessInstalledOwner(ownerConfig, uint32(os.Getuid()), uint32(os.Geteuid()), uint32(os.Getgid()), uint32(os.Getegid())); err != nil {
		return err
	}
	configBytes, err := readLinuxV2NativeWitnessFile(configPath, ownerConfig, false)
	if err != nil {
		return fmt.Errorf("read root-controlled owner witness config: %w", err)
	}
	value, err := decodeLinuxV2NativeWitnessConfig(configBytes)
	if err != nil {
		return err
	}
	// Never take this primary group from JSON or the ambient environment.
	if err := populateTrustedLinuxWitnessPiExtensionGroup(&value, ownerConfig); err != nil {
		return err
	}
	if err := validateLinuxV2NativeWitnessConfig(value, ownerConfig); err != nil {
		return err
	}
	requestBytes, err := readLinuxV2NativeWitnessFile(requestPath, ownerConfig, true)
	if err != nil {
		return fmt.Errorf("read root-controlled owner witness request: %w", err)
	}
	defer clear(requestBytes)
	request, err := decodeLinuxV2NativeWitnessRequest(requestBytes)
	if err != nil {
		return err
	}
	if err := validateLinuxV2NativeWitnessRequest(request, value, ownerConfig); err != nil {
		return err
	}
	if err := validateLinuxV2NativeWitnessStateDirectory(value.StateDir, ownerConfig); err != nil {
		return err
	}
	barrier, err := newLinuxV2NativeWitnessBarriers(request, ownerConfig)
	if err != nil {
		return err
	}
	witness := &linuxV2NativeWitnessRun{
		ctx: ctx, request: request, config: value, ownerConfig: ownerConfig, barrier: barrier,
		summary: linuxV2NativeWitnessSummary{
			Version: 1, Case: request.Case, Harness: request.Harness,
			NativeVersion:          value.Runtime.HarnessVersion,
			InstalledOwnerVerified: true,
			NativeReleaseState:     linuxV2NativeWitnessNativeReleaseUnknown,
			RunKey:                 request.RunKey, Subject: request.Subject, Outcome: "unresolved",
			Fence: linuxV2NativeWitnessFenceSummary{
				RuntimeID: request.Fence.RuntimeID, RuntimeEpoch: request.Fence.RuntimeEpoch,
				Generation: request.Fence.Generation, ClaimID: request.Fence.ClaimID,
			},
		},
	}
	defer func() {
		witness.mu.Lock()
		child := witness.childPIDFD
		peer := witness.peer
		witness.childPIDFD = nil
		witness.peer = nil
		witness.mu.Unlock()
		if child != nil {
			resultErr = errors.Join(resultErr, child.Close())
		}
		if peer != nil {
			resultErr = errors.Join(resultErr, peer.Close())
		}
	}()

	store, err := state.New(value.StateDir)
	if err != nil {
		return fmt.Errorf("open private owner witness Store: %w", err)
	}
	storeOpen := true
	closeStore := func(closeErrPrefix string) error {
		if err := store.Close(); err != nil {
			return fmt.Errorf("%s: %w", closeErrPrefix, err)
		}
		storeOpen = false
		return nil
	}
	defer func() {
		if storeOpen {
			resultErr = errors.Join(resultErr, store.Close())
		}
	}()
	journals, err := store.ListJournals()
	if err != nil {
		return fmt.Errorf("list isolated owner witness journals: %w", err)
	}
	key := state.RunKey{RunID: request.RunKey.RunID, Generation: request.RunKey.Generation}
	selectedJournal, existing, err := selectLinuxV2NativeWitnessJournal(journals, request)
	if err != nil {
		return err
	}
	if existing {
		return witness.recoverExistingRun(ctx, store, closeStore, selectedJournal, output)
	}
	if err := barrier.ensureFresh(); err != nil {
		return err
	}
	if err := witness.validateFreshClaim(time.Now()); err != nil {
		return err
	}
	writeResponseLost := func(after string, cause error) error {
		if err := witness.summarizeResponseLost(store, after); err != nil {
			return errors.Join(cause, err)
		}
		if err := witness.validateFinalSummary(); err != nil {
			return errors.Join(cause, err)
		}
		if err := closeStore("close response-lost owner witness Store before summary"); err != nil {
			return errors.Join(cause, err)
		}
		if err := witness.closeCapturedFDs(); err != nil {
			return errors.Join(cause, err)
		}
		if err := writeLinuxV2NativeWitnessSummary(output, witness.summary); err != nil {
			return errors.Join(cause, err)
		}
		if cause == nil {
			cause = errors.New("Linux v2 native owner witness observed a dropped response")
		}
		return errors.Join(cause, execution.ErrLinuxV2MutationAckLost)
	}
	if err := witness.runFresh(ctx, store); err != nil {
		if request.Case == "stage_replay" && errors.Is(err, execution.ErrLinuxV2MutationAckLost) && request.DropAckAfter != "" {
			return writeResponseLost(request.DropAckAfter, err)
		}
		witness.mu.Lock()
		helperDropObserved := witness.summary.HelperDropObserved
		helperDropOperation := witness.summary.HelperDropOperation
		witness.mu.Unlock()
		if request.Case == "stage_replay" && helperDropObserved {
			return writeResponseLost(helperDropOperation, err)
		}
		return err
	}
	if request.Case == "stage_replay" && request.DropAckAfter != "" {
		return errors.New("owner witness completed without dropping its selected exact ACK")
	}
	journal, err := store.LoadJournal(key)
	if err != nil {
		return fmt.Errorf("read final owner witness RunJournal: %w", err)
	}
	if err := witness.summarizeJournal(journal, false); err != nil {
		return err
	}
	if err := witness.restoreStageMarkers(); err != nil {
		return err
	}
	witness.summary.Release.AnchorRetired = true
	witness.summary.Outcome = "completed"
	if request.Case == "stage_replay" && request.DropAckAfter == "" && witness.summary.HelperDropObserved &&
		(witness.summary.RecoveryState == "released" || witness.summary.RecoveryState == "pre_gate_released") {
		witness.summary.Outcome = "recovered"
	}
	if request.Case == "wsl2_denial" {
		if witness.summary.FailureCategory == "" || witness.summary.Health.Healthy || witness.summary.Health.PeerVerified {
			return errors.New("WSL2 denial witness did not observe an exact supported peer permission denial")
		}
		witness.summary.Outcome = "peer_denied"
	} else if witness.summary.FailureCategory != "" {
		return errors.New("positive native owner witness encountered a peer permission denial")
	}
	if err := witness.validateFinalSummary(); err != nil {
		return err
	}
	if err := closeStore("close owner witness Store before summary"); err != nil {
		return err
	}
	if err := witness.closeCapturedFDs(); err != nil {
		return err
	}
	return writeLinuxV2NativeWitnessSummary(output, witness.summary)
}

func (witness *linuxV2NativeWitnessRun) closeCapturedFDs() error {
	witness.mu.Lock()
	child := witness.childPIDFD
	peer := witness.peer
	witness.childPIDFD = nil
	witness.peer = nil
	witness.mu.Unlock()
	var result error
	if child != nil {
		result = errors.Join(result, child.Close())
	}
	if peer != nil {
		result = errors.Join(result, peer.Close())
	}
	return result
}

func (witness *linuxV2NativeWitnessRun) setFailureCategory(value string) {
	witness.mu.Lock()
	witness.summary.FailureCategory = value
	witness.mu.Unlock()
}

func (witness *linuxV2NativeWitnessRun) updateHealth(update func(*linuxV2NativeWitnessHealth)) {
	witness.mu.Lock()
	update(&witness.summary.Health)
	witness.mu.Unlock()
}

// A containment case proves launch/release/stop/replay/recovery with the exact
// binary and never starts a billable turn (no owner spend decision exists).
func (witness *linuxV2NativeWitnessRun) containmentCase() bool {
	switch witness.request.Case {
	case "codex_containment", "claude_containment":
		return true
	case "stage_replay":
		return witness.request.Harness == config.RuntimeHarnessCodex || witness.request.Harness == config.RuntimeHarnessClaudeCode
	default:
		return false
	}
}

func (witness *linuxV2NativeWitnessRun) recordContainmentBoundary() {
	witness.mu.Lock()
	defer witness.mu.Unlock()
	witness.summary.Containment = &linuxV2NativeWitnessContainment{NativeOpenReached: true}
}

func (witness *linuxV2NativeWitnessRun) runFresh(ctx context.Context, store journalStore) (resultErr error) {
	profile := witness.config.AgentProfiles[witness.config.Runtime.AgentProfile]
	kind, err := configuredHarnessKind(witness.config.Runtime.HarnessKind)
	if err != nil {
		return err
	}
	if err := witness.verifyNativeExecutable(profile, kind); err != nil {
		return err
	}
	localNow := time.Now
	witnessDaemon := &daemon{
		config:          witness.config,
		store:           store,
		workspace:       workspace.New(witness.config.Workspaces),
		harnessRegistry: newHarnessRegistry(profile),
		runtimeID:       witness.request.Fence.RuntimeID,
		runtimeEpoch:    witness.request.Fence.RuntimeEpoch,
		running:         make(map[state.RunKey]*runningRun),
		log:             slog.New(slog.NewTextHandler(io.Discard, nil)),
		options: options{
			clock:      func() time.Time { return localNow().UTC() },
			localClock: localNow,
		},
	}
	if kind == harness.KindPi && witness.request.Claim.ProviderAccess != nil {
		// No registration, claim, or machine-auth request is made here. The
		// provider-action method uses only the authentic claim-scoped
		// ProviderAccess token; the existing client constructor still requires
		// a non-empty credential, so pass the same authentic claim's lease token.
		client, err := control.NewClient(witness.config.ControlPlaneURL, witness.request.Claim.LeaseToken, &http.Client{Timeout: 30 * time.Second})
		if err != nil {
			return fmt.Errorf("construct Control provider-action client: %w", err)
		}
		witnessDaemon.control = client
	}
	if err := witnessDaemon.checkLinuxV2NativeAdmissionBeforeClaim(ctx); err != nil {
		return fmt.Errorf("refuse fresh owner witness while foreign native ownership is unresolved: %w", err)
	}
	if err := witness.seedAuthenticClaim(store); err != nil {
		return err
	}
	key := state.RunKey{RunID: witness.request.RunKey.RunID, Generation: witness.request.RunKey.Generation}
	witnessDaemon.mu.Lock()
	witnessDaemon.running[key] = &runningRun{
		runLifecycle:         runLifecycle{claimed: true},
		localLeaseDeadlineAt: witness.request.Claim.LeaseExpiresAt,
	}
	witnessDaemon.mu.Unlock()
	owner, nativeEnvironment, err := witnessDaemon.prepareLinuxV2NativeOwner(
		ctx, key,
		witness.request.Fence, kind, profile, witness.request.Claim.ProviderAccess != nil,
	)
	if err != nil {
		return fmt.Errorf("preflight installed Linux v2 owner before clone/native work: %w", err)
	}
	defer func() {
		resultErr = errors.Join(resultErr, owner.Close())
	}()
	resources, ok := owner.(*linuxV2OwnerResources)
	if !ok || resources == nil || resources.owner != witness.ownerConfig ||
		witness.config.PiProviderExtensionGroupID != witness.ownerConfig.BGID {
		return errors.New("witness owner resources differ from the trusted installed A/B config or Pi group")
	}
	home, _, err := linuxV2FixedNativeHome(witness.ownerConfig)
	if err != nil || validateLinuxV2NativeWitnessPath(home) != nil {
		return errors.Join(errors.New("fixed-B native HOME is outside the isolated owner witness root"), err)
	}
	if err := witness.verifyNativeExecutable(profile, kind); err != nil {
		return err
	}
	if err := witness.recordNativeExecutableDigest(ctx, profile); err != nil {
		return err
	}
	witness.summary.InstalledOwnerVerified = true
	witness.nativeEnvironment = append([]string(nil), nativeEnvironment...)
	prepared, grant, cloneWorkspace, err := witness.prepareClone(ctx, witnessDaemon, store)
	if err != nil {
		return err
	}
	witness.prepared = prepared
	witness.grant = grant
	witness.cloneWorkspace = cloneWorkspace
	return witness.launchNative(ctx, witnessDaemon, store, kind, profile, owner, prepared, grant)
}

func (witness *linuxV2NativeWitnessRun) verifyNativeExecutable(profile config.AgentProfile, kind harness.Kind) error {
	if !filepath.IsAbs(profile.Command) || filepath.Clean(profile.Command) != profile.Command {
		return errors.New("owner witness native executable must be canonical and absolute")
	}
	info, err := linuxpreflight.LstatCanonicalPath(profile.Command)
	if err != nil {
		return fmt.Errorf("inspect pinned native executable: %w", err)
	}
	identity, err := linuxpreflight.FileIdentity(info)
	if err != nil || !info.Mode().IsRegular() || identity.UID != 0 || identity.Mode&0022 != 0 || identity.Links != 1 || identity.Mode&0111 == 0 {
		return errors.New("pinned native executable must be a single-link root-owned non-writable executable")
	}
	if kind == harness.KindPi && witness.config.Runtime.HarnessVersion != pi.TestedVersion {
		return errors.New("Pi owner witness requires the tested native release")
	}
	if kind == harness.KindOpenCode && witness.config.Runtime.HarnessVersion != opencode.TestedVersion {
		return errors.New("OpenCode owner witness requires the tested release")
	}
	if kind == harness.KindCodex && witness.config.Runtime.HarnessVersion != codex.TestedVersion {
		return errors.New("Codex owner witness requires the tested release")
	}
	if kind == harness.KindClaude && witness.config.Runtime.HarnessVersion != claude.TestedVersion {
		return errors.New("Claude Code owner witness requires the tested release")
	}
	accounts, err := linuxpreflight.VerifyOwnerAccounts(witness.ownerConfig)
	if err != nil {
		return err
	}
	if err := linuxpreflight.VerifyTrustedPathAncestors(profile.Command, 0, 0, &accounts.BSubject); err != nil {
		return fmt.Errorf("native executable has an untrusted parent path: %w", err)
	}
	if err := linuxpreflight.VerifyEffectiveAccess(profile.Command, accounts.ASubject, 5, 2); err != nil {
		return fmt.Errorf("A cannot execute the pinned native binary without modifying it: %w", err)
	}
	if err := linuxpreflight.VerifyEffectiveAccess(profile.Command, accounts.BSubject, 5, 2); err != nil {
		return fmt.Errorf("B cannot execute/read the pinned native binary without modifying it: %w", err)
	}
	return linuxpreflight.VerifyNoUntrustedACLWrite(profile.Command, []uint32{0, witness.ownerConfig.AUID}, []uint32{witness.ownerConfig.AGID}, true)
}

func (witness *linuxV2NativeWitnessRun) recordNativeExecutableDigest(ctx context.Context, profile config.AgentProfile) error {
	digest, err := harness.HashExecutableFile(ctx, profile.Command)
	if err != nil {
		return fmt.Errorf("hash pinned native executable: %w", err)
	}
	witness.summary.NativeBinary = profile.Command
	witness.summary.NativeBinarySHA256 = digest
	return nil
}

func (witness *linuxV2NativeWitnessRun) validateFreshClaim(now time.Time) error {
	remaining := time.Until(witness.request.Claim.LeaseExpiresAt)
	claimRemaining := time.Duration(witness.request.Claim.LeaseRemainingMS) * time.Millisecond
	if claimRemaining < remaining {
		remaining = claimRemaining
	}
	remaining -= leaseSafetyMargin
	if remaining <= time.Second || witness.request.Claim.LeaseExpiresAt.Before(now.Add(leaseSafetyMargin+time.Second)) {
		return errors.New("authentic Control ClaimResponse lease is expired or too close to expiry for the bounded native witness")
	}
	if witness.request.Barrier.HoldAfter != "none" && remaining <= time.Duration(witness.request.Barrier.TimeoutSeconds)*time.Second {
		return errors.New("authentic Control claim lease cannot cover the bounded witness barrier")
	}
	return nil
}

func (witness *linuxV2NativeWitnessRun) seedAuthenticClaim(store journalStore) error {
	key := state.RunKey{RunID: witness.request.RunKey.RunID, Generation: witness.request.RunKey.Generation}
	intent := state.ClaimIntent{
		Key: key, RuntimeKey: witness.config.Runtime.RuntimeKey,
		RuntimeID: witness.request.Fence.RuntimeID, RuntimeEpoch: witness.request.Fence.RuntimeEpoch,
		ClaimID: witness.request.Fence.ClaimID, LocalState: "claiming",
		Work: witness.request.Claim.Work, WorkspaceBindingKey: witness.config.Runtime.Workspace,
	}
	writeIntent := func() (state.RunJournal, error) { return store.SaveClaimIntent(intent) }
	if _, err := writeIntent(); err != nil {
		if _, replayErr := writeIntent(); replayErr != nil {
			return errors.Join(errors.New("persist authentic owner witness claim intent"), replayErr)
		}
	}
	// Rewriting the exact lifecycle state supplies a fresh persistence barrier
	// if SaveClaimIntent reported an unknown post-rename result.
	if _, err := store.SetLocalState(key, "claiming"); err != nil {
		if _, replayErr := store.SetLocalState(key, "claiming"); replayErr != nil {
			return errors.Join(errors.New("persist owner witness claim-intent barrier"), err, replayErr)
		}
	}
	if journal, err := store.LoadJournal(key); err != nil || journal.RuntimeID != intent.RuntimeID ||
		journal.ClaimedRuntimeEpoch != intent.RuntimeEpoch || journal.ClaimID != intent.ClaimID ||
		journal.LocalState != "claiming" || !linuxV2WitnessWorkEqual(journal.Work, intent.Work) {
		return errors.Join(errors.New("owner witness claim-intent readback differs from the authentic request"), err)
	}
	grant := witness.request.Claim
	writeGrant := func() (state.RunJournal, error) { return store.SaveClaimGrant(key, grant) }
	if _, err := writeGrant(); err != nil {
		if _, replayErr := writeGrant(); replayErr != nil {
			return errors.Join(errors.New("persist authentic owner witness claim grant"), err, replayErr)
		}
	}
	journal, err := store.LoadJournal(key)
	if err != nil || journal.RuntimeID != intent.RuntimeID || journal.ClaimedRuntimeEpoch != intent.RuntimeEpoch ||
		journal.ClaimID != intent.ClaimID || journal.LeaseToken != witness.request.Fence.LeaseToken ||
		!journal.LeaseExpiresAt.Equal(grant.LeaseExpiresAt) || journal.LocalState != "claimed" || !linuxV2WitnessWorkEqual(journal.Work, grant.Work) {
		return errors.Join(errors.New("owner witness claim-grant readback differs from the authentic Control response"), err)
	}
	return nil
}
