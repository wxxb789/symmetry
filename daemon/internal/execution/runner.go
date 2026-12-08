// Package execution launches and supervises configured coding-agent processes.
package execution

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/platform"
	"github.com/wxxb789/symmetry/daemon/internal/protocol"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

const (
	readChunkSize             = 32 * 1024
	eventQueueCapacity        = 64
	defaultTerminationGrace   = 5 * time.Second
	linuxV2OutputDrainTimeout = 5 * time.Second
	linuxV2OutputCloseWait    = 250 * time.Millisecond
	resumeBarrierTimeout      = 30 * time.Second
	resumeBarrierPollInterval = 25 * time.Millisecond
)

const (
	resumeBarrierWitnessGateEnvironment       = "SYMMETRY_PRODUCTION_LINUX_CONTAINMENT_WITNESS"
	commitResumeBarrierReachedEnvironment     = "SYMMETRY_RUNNER_COMMIT_RESUME_BARRIER_REACHED_FILE"
	commitResumeBarrierReleaseEnvironment     = "SYMMETRY_RUNNER_COMMIT_RESUME_BARRIER_RELEASE_FILE"
	leaseArmedResumeBarrierReachedEnvironment = "SYMMETRY_RUNNER_LEASE_ARMED_RESUME_BARRIER_REACHED_FILE"
	leaseArmedResumeBarrierReleaseEnvironment = "SYMMETRY_RUNNER_LEASE_ARMED_RESUME_BARRIER_RELEASE_FILE"
)

// ErrInputClosed reports that the process input transport can no longer accept
// a complete write.
var ErrInputClosed = errors.New("process standard input is closed")

// LinuxV2MutationAckLostError marks an App-owned journal mutation whose
// durable effect/readback is known but whose acknowledgement was lost.
// Execution must not replay that callback; recovery owns the next observation.
type LinuxV2MutationAckLostError struct{}

func (LinuxV2MutationAckLostError) Error() string {
	return "Linux v2 journal mutation acknowledgement lost"
}

// ErrLinuxV2MutationAckLost is the typed response-loss sentinel recognized by
// the execution mutation retry boundary.
var ErrLinuxV2MutationAckLost error = LinuxV2MutationAckLostError{}

var errContainmentMarkerPending = errors.New("process marker persistence is pending")

// Stream identifies the source of an output event.
type Stream string

const (
	// Stdout is output emitted on the child process's standard output.
	Stdout Stream = "stdout"
	// Stderr is output emitted on the child process's standard error.
	Stderr Stream = "stderr"
)

// Event is one ordered chunk of process output. Data is owned by the event and
// remains valid after Handle returns.
type Event struct {
	Stream   Stream
	Sequence uint64
	At       time.Time
	Data     []byte
}

// Sink receives output events on a dedicated delivery goroutine. Handle calls
// are strictly ordered by Event.Sequence.
type Sink interface {
	Handle(context.Context, Event) error
}

// SinkFunc adapts a function into a Sink.
type SinkFunc func(context.Context, Event) error

// Handle calls the wrapped function.
func (function SinkFunc) Handle(ctx context.Context, event Event) error {
	return function(ctx, event)
}

// Invocation describes one direct process launch. Program may be an absolute
// path or a trusted configured executable name resolved through exec.LookPath;
// it is never interpreted by a shell. Env is always passed to the child
// verbatim, including when it is empty, so the daemon environment is never
// inherited implicitly.
type Invocation struct {
	Program                string
	Args                   []string
	Dir                    string
	Env                    []string
	InitialInput           []byte
	CloseInputAfterInitial bool
	// LinuxV2Required forbids the legacy Linux process-group and direct-Go-test
	// launch paths. LinuxV2 supplies the exact RunJournal grant and App-owned
	// typed journal callbacks. A non-nil LinuxV2 also requests this path.
	LinuxV2Required bool
	LinuxV2         *LinuxV2Invocation
	// Recorder performs every durable write this launch makes; see Recorder for
	// the per-write contract. A nil recorder performs no durable write and falls
	// back to the frozen OpenCode-facing members below.
	Recorder Recorder
	// The members below mirror Recorder's writes. They stay populated for
	// daemon/internal/harness/opencode, grant-less direct constructions and test
	// doubles that replace the launch seam. W6-04 deletes them with their
	// population (docs/TODO.md).
	PrepareSupervisorHandoff           func(authority.SupervisorHandoff) error
	BindSupervisorHandoff              func(authority.SupervisorHandoff, int, string) error
	CommitSupervisorHandoff            func(authority.SupervisorHandoff, time.Time) error
	RecordSupervisorHandoffStopReceipt func(authority.SupervisorHandoff, authority.StopReceipt) error
	ClearSupervisorHandoff             func(authority.SupervisorHandoff, authority.SupervisorHandoffReleaseProof) error
	PersistProcess                     func(pid int, identity string) error
	PersistProcessWithAuthority        func(pid int, identity string, value *authority.Supervisor) error
	PersistProcessAuthority            func(pid int, identity string, value *authority.Supervisor) error
	PersistContainmentStopReceipt      func(pid int, identity string, receipt authority.StopReceipt) error
	PersistContainmentUnproven         func(pid int, identity string) error
	// InitialLeaseDeadline arms an optional independent containment watchdog
	// after local authority persistence and before initial input is written. A
	// zero value leaves legacy/test containment unchanged. When
	// InitialLeaseDeadlineAt is set, it is authoritative and this field is only
	// retained as the relative-duration fallback for older callers.
	InitialLeaseDeadline time.Duration
	// InitialLeaseDeadlineAt is the local monotonic deadline established at the
	// claim request start. The runner recomputes the remaining duration immediately
	// before arming the watchdog so attach, helper handshakes and persistence can
	// only consume lease time.
	InitialLeaseDeadlineAt time.Time
	InitialLeaseSequence   uint64
}

// LinuxV2JournalCallbacks are typed App-owned mutations over the single
// existing RunJournal. Each callback is scoped to one RunKey/fence by its
// caller; execution never opens or writes state.Store itself.
type LinuxV2JournalCallbacks struct {
	Reserve                  func(state.LinuxCgroupReservation) error
	MarkCreateStarted        func(state.LinuxCgroupReservation) error
	BindLeaf                 func(state.LinuxCgroupReservation, authority.LinuxCgroupIdentity) error
	BindHelper               func(state.LinuxCgroupReservation, authority.LinuxCgroupProcessIdentity) error
	BindLauncher             func(state.LinuxCgroupReservation, authority.LinuxCgroupProcessIdentity) error
	ArmLauncherGrant         func(state.LinuxCgroupReservation) error
	RecordLauncherExit       func(state.LinuxCgroupReservation, authority.LinuxCgroupExitProof) error
	RecordHelperExit         func(state.LinuxCgroupReservation, authority.LinuxCgroupExitProof) error
	BindGate                 func(state.LinuxCgroupReservation, authority.LinuxCgroupGateIdentity) error
	PrepareHandoff           func(authority.SupervisorHandoff) error
	BindHandoffV2            func(authority.SupervisorHandoff, authority.LinuxCgroupProcessIdentity, authority.LinuxCgroupProcessIdentity) error
	CommitHandoff            func(authority.SupervisorHandoff, time.Time) error
	RecordStopReceipt        func(authority.SupervisorHandoff, authority.StopReceipt) error
	RecordPreGateStopReceipt func(state.LinuxCgroupReservation, authority.LinuxCgroupPreGateStopReceipt) error
	AbortReservation         func(state.LinuxCgroupReservation, authority.LinuxCgroupReservationAbortProof) error
	ClearHandoffV2           func(authority.SupervisorHandoff, platform.LinuxCgroupV2Release) error
	ClearProcessDetailsV2    func(int, string, platform.LinuxCgroupV2Release) error
	ClearReservationV2       func(state.LinuxCgroupReservation, platform.LinuxCgroupV2Release) error
	// RecordLinuxCloneCheckoutReady returns to the helper only after Store has
	// durably bound the exact B-created checkout; it gates native exec.
	RecordLinuxCloneCheckoutReady func(authority.LinuxCloneCheckoutReceipt) error
	// LinuxCloneProposedCommit distinguishes a candidate from failed/cancelled
	// native results. A false result requires durable workspace retention.
	LinuxCloneProposedCommit   func(context.Context, LinuxCloneRunOutcome) (commit string, proposed bool, err error)
	RetainUnpromotedLinuxClone func(context.Context) error
	// PromoteLinuxClone runs A-owned validation/promotion only after physical
	// stop proof and receipt-bound opaque leaf removal.
	PromoteLinuxClone func(context.Context, authority.LinuxCloneGrant, authority.LinuxCloneCheckoutReceipt,
		string, authority.StopReceipt, platform.LinuxCgroupV2Release) (authority.LinuxClonePromotionReceipt, error)
	// RecordLinuxClonePromotion durably records the exact promoted A-owned ref
	// before containment clear or terminal settlement.
	RecordLinuxClonePromotion func(authority.LinuxClonePromotionReceipt) error
	// CheckNativeAdmission is App's pre-effect cross-RunKey admission check/CAS.
	// It runs immediately before the helper's one-use gate RELEASE. The callback
	// must bound live-owner Status reads and hold no Store or daemon mutex while
	// calling execution.Process APIs.
	CheckNativeAdmission func() error
	// FinalizeNoCheckoutLinuxCloneAfterRetirement removes only an exact
	// no-checkout clone after the corresponding no-producer cgroup-abort fence
	// or pre-gate release and any required helper/anchor retirement.
	FinalizeNoCheckoutLinuxCloneAfterRetirement func(context.Context, authority.LinuxCloneIntent,
		*authority.LinuxCloneSeedReceipt, *authority.LinuxCgroupPreGateReleaseProof,
		*authority.LinuxCgroupReservationAbortProof) error
	// DropAckAfter is an optional trusted App test seam. It runs only after the
	// exact helper accepted the named acknowledgement; production callers leave
	// it nil. ownerEffectAlreadyAckedOnEntry is captured before the helper call,
	// so a replay is distinguished by durable owner state rather than a counter.
	// ErrLinuxV2MutationAckLost models a committed effect with a lost response
	// and is never replayed by Runner.
	DropAckAfter func(stage string, ownerEffectAlreadyAckedOnEntry bool) error
}

const (
	LinuxV2AckStageHelperBound        = "helper_bound"
	LinuxV2AckStageLauncherBound      = "launcher_bound"
	LinuxV2AckStageGateBound          = "gate_bound"
	LinuxV2AckStageHandoffPrepared    = "handoff_prepared"
	LinuxV2AckStageHandoffCommitted   = "handoff_committed"
	LinuxV2AckStageLeaseArmed         = "lease_armed"
	LinuxV2AckStageCheckoutReady      = "checkout_ready"
	LinuxV2AckStageStopReceiptDurable = "stop_receipt_durable"
	LinuxV2AckStageNativeRelease      = "native_release"
	LinuxV2AckStageJournalCleared     = "journal_cleared"
)

// LinuxV2AckStages is the ACK-loss stage vocabulary (ten stages) shared with
// App's witness validation, which derives its membership from this list.
var LinuxV2AckStages = [...]string{
	LinuxV2AckStageHelperBound,
	LinuxV2AckStageLauncherBound,
	LinuxV2AckStageGateBound,
	LinuxV2AckStageHandoffPrepared,
	LinuxV2AckStageHandoffCommitted,
	LinuxV2AckStageLeaseArmed,
	LinuxV2AckStageCheckoutReady,
	LinuxV2AckStageStopReceiptDurable,
	LinuxV2AckStageNativeRelease,
	LinuxV2AckStageJournalCleared,
}

// LinuxCloneRunOutcome is Runner's independent observation of the B process
// before App considers an A-owned promotion. It deliberately does not use the
// adapter's eventual Wait result, which may depend on Runner finalization.
type LinuxCloneRunOutcome struct {
	ExitCode              int
	WaitError             error
	Terminated            bool
	RunContextCancelled   bool
	TerminationError      error
	SinkError             error
	OutputError           error
	OutputTruncated       bool
	PriorContainmentError error
	StopReceiptValid      bool
	LeafRemovalProven     bool
}

func (outcome LinuxCloneRunOutcome) PromotionEligible() bool {
	return outcome.ExitCode == 0 && outcome.WaitError == nil && !outcome.Terminated &&
		!outcome.RunContextCancelled && outcome.TerminationError == nil && outcome.SinkError == nil &&
		outcome.OutputError == nil && !outcome.OutputTruncated && outcome.PriorContainmentError == nil &&
		outcome.StopReceiptValid && outcome.LeafRemovalProven
}

// LinuxV2Invocation is the one-run grant supplied by App. Parent and Anchor
// are borrowed long-lived A-owned handles; execution owns only the leaf,
// helper, gate pidfd and per-run communication handles created from them.
// Platform placeholders keep this API source-compatible on unsupported OSes;
// Runner rejects a requested launch there before any process side effect.
type LinuxV2Invocation struct {
	RunKey           state.RunKey
	Fence            protocol.Fence
	Parent           *platform.LinuxCgroupV2Parent
	Anchor           *platform.LinuxOwnerAnchorClient
	RecoveryEndpoint string
	// CloneGrant binds the one-use gate RELEASE to the A-authorized standalone
	// B-owned checkout. It is never placed in argv or environment.
	CloneGrant *authority.LinuxCloneGrant
	// CloneReuse binds a resumed RunKey to the exact retained target of a
	// stopped source RunKey. It is mutually exclusive with CloneGrant.
	CloneReuse *authority.LinuxCloneReuseGrant
	Callbacks  LinuxV2JournalCallbacks
}

func (invocation Invocation) linuxV2Requested() bool {
	return invocation.LinuxV2Required || invocation.LinuxV2 != nil
}

// LeaseRenewer is an optional process capability. The app uses a type
// assertion so legacy and unsupported-platform process fakes do not acquire a
// second required lifecycle method.
type LeaseRenewer interface {
	RenewLease(deadline time.Duration, sequence uint64) error
	LeaseRenewalAvailable() bool
}

// Runner starts coding-agent process invocations.
type Runner struct {
	configureProcess   func(*exec.Cmd) error
	attachProcess      func(*os.Process) (platform.Containment, string, error)
	launchProcess      processLauncher
	now                func() time.Time
	outputDrainTimeout time.Duration
}

// containmentUnprovenCallbackSetter is implemented only by containment owners
// that can observe an unresolved descendant boundary before Close. Keeping the
// seam consumer-side lets Linux add the early durable marker without changing
// the common Containment contract or the Windows implementation.
type containmentUnprovenCallbackSetter interface {
	SetContainmentUnprovenCallback(func() error) error
}

// startedProcess is the small lifecycle boundary shared by the standard
// library launcher and the Windows native suspended launcher. The latter does
// not have an exec.Cmd-compatible ProcessState, so the process lifecycle is
// deliberately carried by functions instead of a second process abstraction.
type startedProcess struct {
	command                              *exec.Cmd
	pid                                  int
	identity                             string
	peerMutex                            sync.Mutex
	duplicateLinuxV2Peer                 func() (*LinuxV2Peer, error)
	linuxV2WitnessDropStatus             func(context.Context) (LinuxV2WitnessDropStatus, error)
	linuxV2LiveOwnerStatus               func(context.Context) (LinuxV2LiveOwnerStatus, error)
	closeLinuxV2Containment              func() error
	stopLinuxV2BeforeOutputDrain         func() error
	deferLinuxV2FinalizeUntilOutputDrain bool
	recordLinuxV2CloneOutcome            func(LinuxCloneRunOutcome)
	renewLinuxV2Lease                    func(context.Context, time.Duration, uint64) error
	containment                          platform.Containment
	containmentHandoff                   *authority.SupervisorHandoff
	containmentHandoffStartedAt          time.Time
	containmentHandoffCommitted          bool
	containmentHandoffPrepareUnknown     bool
	containmentHandoffBindUnknown        bool
	containmentHandoffCommitUnknown      bool
	commitSupervisorHandoff              func(authority.SupervisorHandoff, time.Time) error
	recordSupervisorHandoffStopReceipt   func(authority.SupervisorHandoff, authority.StopReceipt) error
	clearSupervisorHandoff               func(authority.SupervisorHandoff, authority.SupervisorHandoffReleaseProof) error
	persistProcessWithAuthority          func(int, string, *authority.Supervisor) error
	persistAuthority                     func(int, string, *authority.Supervisor) error
	containmentAuthority                 *authority.Supervisor
	persistStopReceipt                   func(int, string, authority.StopReceipt) error
	persistContainmentUnproven           func(int, string) error
	containmentUnprovenCallback          func() error
	stopReceiptRequired                  bool
	containmentAuthorityUncertain        bool
	wait                                 func() (int, error)
	kill                                 func() error
	close                                func() error
	resume                               func() error
}

type processLauncher func(
	ctx context.Context,
	command *exec.Cmd,
	invocation Invocation,
	stdinRead, stdoutWrite, stderrWrite *os.File,
) (*startedProcess, error)

var errNativeProcessLauncherUnavailable = errors.New("native suspended process launcher is unavailable")

// NewRunner creates a process runner.
func NewRunner() Runner {
	return Runner{
		configureProcess: platform.ConfigureProcess,
		attachProcess:    platform.AttachProcess,
		launchProcess:    defaultProcessLauncher,
		now:              time.Now,
	}
}

// Process is a running child process. Its fixed-size event queue decouples pipe
// draining from Sink latency. When the queue is full, readers apply bounded
// backpressure; Terminate remains independent of sink delivery and can still
// stop the entire process tree.
type Process struct {
	// PID is the operating-system process identifier of the launched agent.
	PID int
	// Identity combines the PID with platform process-creation data so a later
	// daemon instance can reject a recycled PID after restart.
	Identity string

	command                            *exec.Cmd
	backend                            *startedProcess
	outputDrainTimeout                 time.Duration
	sink                               Sink
	containment                        platform.Containment
	containmentHandoff                 *authority.SupervisorHandoff
	containmentHandoffCommitted        bool
	containmentHandoffPrepareUnknown   bool
	containmentHandoffBindUnknown      bool
	containmentHandoffCommitUnknown    bool
	commitSupervisorHandoff            func(authority.SupervisorHandoff, time.Time) error
	recordSupervisorHandoffStopReceipt func(authority.SupervisorHandoff, authority.StopReceipt) error
	clearSupervisorHandoff             func(authority.SupervisorHandoff, authority.SupervisorHandoffReleaseProof) error
	containmentHandoffReceiptSaved     bool
	containmentHandoffReleased         bool
	persistProcessWithAuthority        func(int, string, *authority.Supervisor) error
	persistAuthority                   func(int, string, *authority.Supervisor) error
	containmentAuthority               *authority.Supervisor
	persistStopReceipt                 func(int, string, authority.StopReceipt) error
	persistContainmentUnproven         func(int, string) error
	containmentUnprovenCallback        func() error
	containmentUnprovenPersisted       bool
	stopReceiptRequired                bool
	containmentAuthorityUncertain      bool
	sinkContext                        context.Context
	cancelSink                         context.CancelFunc
	runContext                         context.Context

	stdinMutex       sync.Mutex
	stdin            *os.File
	stdinWritePermit chan struct{}

	events               chan Event
	eventMutex           sync.Mutex
	eventsClosed         bool
	nextSequence         uint64
	readersLeft          atomic.Int32
	readersDone          chan struct{}
	outputReaderMutex    sync.Mutex
	outputReaders        [2]*os.File
	outputDrainAbandoned atomic.Bool
	deliveryDone         chan struct{}

	resultDone  chan struct{}
	commandDone chan struct{}
	result      Result

	errorMutex       sync.Mutex
	sinkError        error
	outputError      error
	containmentError error
	// containmentTransientError reports the early clone-stop timeout to Wait
	// without turning a later successful FinalizeContainment retry permanent.
	containmentTransientError error

	containmentFinalizeMutex       sync.Mutex
	containmentFinalized           bool
	containmentFinalizationStarted bool
	containmentCloseAttempted      bool
	containmentInitialError        error
	containmentStableError         error
	containmentReceiptSaved        bool

	terminationMutex         sync.Mutex
	terminationDone          chan struct{}
	terminationStart         bool
	terminated               bool
	cloneFinalizationStarted bool
	cloneFinalizationDone    chan struct{}
	terminationError         error
	outputStop               chan struct{}
	outputStopOnce           sync.Once
	outputTruncated          bool
}

// LinuxV2Peer owns a duplicate of the exact pidfd returned when the trusted
// gate was born. The caller must close it after the native peer is retired.
// The namespace identity must be independently authenticated while the gate
// is parked; a procfs symlink inode or nonzero device/inode is insufficient.
type LinuxV2Peer struct {
	PID           int
	Identity      string
	UserNamespace platform.LinuxUserNamespaceIdentity
	PIDFD         *os.File
}

// LinuxV2WitnessDropStatus is a reduced, read-only helper observation bound to
// the exact execution RunKey, claim fence, and helper identity. It carries no
// helper control handle or stop/release authority.
type LinuxV2WitnessDropStatus struct {
	RunKey    state.RunKey
	Fence     protocol.Fence
	Helper    authority.LinuxCgroupProcessIdentity
	Observed  bool
	Operation string
}

// LinuxV2LiveOwnerStatus is a reduced, read-only view of one exact live v2
// owner. It contains no PIDFD or helper control handle; Process verifies both
// pinned process identities before returning the snapshot.
type LinuxV2LiveOwnerStatus struct {
	RunKey             state.RunKey
	Fence              protocol.Fence
	Helper             authority.LinuxCgroupProcessIdentity
	Target             authority.LinuxCgroupProcessIdentity
	HelperPIDFDLive    bool
	TargetPIDFDLive    bool
	LeaseSequence      uint64
	LeaseLive          bool
	OwnerLost          bool
	CommitAcknowledged bool
	StopRequested      bool
	StopAttempted      bool
	ReleaseAttempted   bool
	ReleaseSucceeded   bool
	ReleaseInFlight    bool
	ReleaseUncertain   bool
	Terminal           bool
}

func (peer *LinuxV2Peer) Close() error {
	if peer == nil || peer.PIDFD == nil {
		return nil
	}
	err := peer.PIDFD.Close()
	peer.PIDFD = nil
	return err
}

// Result describes the completed process without requiring callers to parse an
// exec.ExitError. WaitError is non-nil for a non-zero exit or launch wait fault.
type Result struct {
	PID        int
	ExitCode   int
	StartedAt  time.Time
	FinishedAt time.Time
	Terminated bool

	WaitError       error
	SinkError       error
	OutputError     error
	OutputTruncated bool

	TerminationError error
	ContainmentError error
}

// Success reports whether the process exited cleanly and all output reached the
// sink without an observed error.
func (result Result) Success() bool {
	return result.ExitCode == 0 && !result.Terminated && result.WaitError == nil &&
		result.SinkError == nil && result.OutputError == nil && result.TerminationError == nil &&
		result.ContainmentError == nil && !result.OutputTruncated
}

// Start launches an invocation directly, without a command shell. It starts
// separate readers for stdout and stderr before asynchronously waiting for the
// command, and cancellation of ctx invokes the same tree termination path as
// an explicit Terminate call.
// After a successful OS launch, errors retain a non-nil Process. Callers must
// keep that owner and consume its final Wait result even when Start fails.
func (runner Runner) Start(ctx context.Context, invocation Invocation, sink Sink) (*Process, error) {
	if ctx == nil {
		return nil, errors.New("execution context must not be nil")
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("execution context already cancelled: %w", err)
	}
	linuxV2Requested := invocation.linuxV2Requested()
	if linuxV2Requested && (runtime.GOOS != "linux" || runtime.GOARCH != "amd64") {
		return nil, errors.New("Linux v2 process launch is supported only on Linux x86-64")
	}
	if invocation.LinuxV2Required && invocation.LinuxV2 == nil {
		return nil, errors.New("Linux v2 process launch was required but its grant and callbacks are missing")
	}
	if linuxV2Requested {
		if invocation.InitialLeaseDeadlineAt.IsZero() || invocation.InitialLeaseSequence != 1 {
			return nil, errors.New("Linux v2 process launch requires the claim-derived initial lease deadline and sequence 1")
		}
		if _, _, err := runner.initialLeaseDeadline(invocation); err != nil {
			return nil, fmt.Errorf("validate claim-derived Linux v2 lease before launch: %w", err)
		}
	}
	program, err := validateInvocation(invocation)
	if err != nil {
		return nil, err
	}
	if sink == nil {
		sink = SinkFunc(func(context.Context, Event) error { return nil })
	}

	pipes, err := createStartPipes()
	if err != nil {
		return nil, err
	}

	if err := ctx.Err(); err != nil {
		pipes.Close()
		return nil, fmt.Errorf("execution context already cancelled: %w", err)
	}

	command := exec.Command(program, invocation.Args...)
	command.Dir = invocation.Dir
	command.Env = cloneEnvironment(invocation.Env)
	command.Stdin = pipes.stdinRead
	command.Stdout = pipes.stdoutWrite
	command.Stderr = pipes.stderrWrite
	if !linuxV2Requested {
		if err := runner.configure(command); err != nil {
			pipes.Close()
			return nil, fmt.Errorf("configure process containment for %q: %w", program, err)
		}
	}

	run := &startRun{
		runner:          runner,
		ctx:             ctx,
		invocation:      invocation,
		writes:          invocationWrites(invocation),
		program:         program,
		startedAt:       time.Now().UTC(),
		pipes:           pipes,
		markerPersisted: new(atomic.Bool),
	}
	process, err := run.launchStarted(command, linuxV2Requested)
	if process != nil || err != nil {
		return process, err
	}
	if process, err = run.persist(); process != nil || err != nil {
		return process, err
	}
	if process, err = run.armInitialLease(); process != nil || err != nil {
		return process, err
	}
	if process, err = run.resumeTarget(); process != nil || err != nil {
		return process, err
	}
	return run.deliverInitialInput(sink)
}

func validateInvocation(invocation Invocation) (string, error) {
	if strings.TrimSpace(invocation.Program) == "" {
		return "", errors.New("program must not be empty")
	}
	program, err := exec.LookPath(invocation.Program)
	if err != nil {
		return "", fmt.Errorf("find program %q: %w", invocation.Program, err)
	}
	if runtime.GOOS == "windows" {
		extension := strings.ToLower(filepath.Ext(program))
		if extension == ".bat" || extension == ".cmd" {
			return "", errors.New("program must not be a batch script; configure a direct executable")
		}
	}
	if invocation.Dir != "" && !filepath.IsAbs(invocation.Dir) {
		return "", errors.New("working directory must be absolute when set")
	}
	for _, entry := range invocation.Env {
		key, _, found := strings.Cut(entry, "=")
		if !found || key == "" || strings.ContainsRune(key, '\x00') || strings.ContainsRune(entry, '\x00') {
			return "", fmt.Errorf("invalid environment entry %q", entry)
		}
		if isControlCredential(key) {
			return "", fmt.Errorf("environment entry %q is a reserved Symmetry control credential", key)
		}
	}
	return program, nil
}

// BuildEnvironment creates an explicit child environment containing only
// operating-system essentials and named variables from the daemon environment.
// SYMMETRY_* values are excluded unless their exact name is allowlisted; control
// credentials remain prohibited even when requested explicitly.
func BuildEnvironment(allowlist ...string) ([]string, error) {
	requested := make(map[string]struct{}, len(allowlist))
	for _, key := range allowlist {
		if key == "" || strings.ContainsAny(key, "=\x00") {
			return nil, fmt.Errorf("invalid environment allowlist key %q", key)
		}
		if isControlCredential(key) {
			return nil, fmt.Errorf("environment allowlist key %q is a reserved Symmetry control credential", key)
		}
		requested[normalizeEnvironmentKey(key)] = struct{}{}
	}

	allowed := make(map[string]struct{}, len(essentialEnvironmentKeys)+len(requested))
	for _, key := range essentialEnvironmentKeys {
		allowed[normalizeEnvironmentKey(key)] = struct{}{}
	}
	for key := range requested {
		allowed[key] = struct{}{}
	}

	values := make(map[string]string, len(allowed))
	for _, entry := range os.Environ() {
		key, value, found := strings.Cut(entry, "=")
		if !found {
			continue
		}
		if _, include := allowed[normalizeEnvironmentKey(key)]; include {
			values[key] = value
		}
	}

	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	environment := make([]string, 0, len(keys))
	for _, key := range keys {
		environment = append(environment, key+"="+values[key])
	}
	return environment, nil
}

var essentialEnvironmentKeys = []string{
	"ComSpec", "HOME", "HOMEDRIVE", "HOMEPATH", "LANG", "LC_ALL", "LC_CTYPE", "PATH", "PATHEXT", "SystemRoot", "SYSTEMROOT", "TEMP", "TERM", "TMP", "TMPDIR", "USERPROFILE", "WINDIR",
}

func isControlCredential(key string) bool {
	normalized := strings.ToUpper(key)
	if strings.HasPrefix(normalized, "SYMMETRY_CONTROL_") || strings.HasPrefix(normalized, "SYMMETRY_AUTH_") {
		return true
	}
	return strings.HasPrefix(normalized, "SYMMETRY_") &&
		(strings.HasSuffix(normalized, "TOKEN") || strings.HasSuffix(normalized, "_SECRET") ||
			normalized == "SYMMETRY_API_KEY" || normalized == "SYMMETRY_CREDENTIAL")
}

func normalizeEnvironmentKey(key string) string {
	if runtime.GOOS == "windows" {
		return strings.ToUpper(key)
	}
	return key
}

func cloneEnvironment(environment []string) []string {
	cloned := make([]string, len(environment))
	copy(cloned, environment)
	return cloned
}

func closeFiles(files ...*os.File) {
	for _, file := range files {
		if file != nil {
			_ = file.Close()
		}
	}
}

func cloneSupervisorHandoff(value *authority.SupervisorHandoff) *authority.SupervisorHandoff {
	if value == nil {
		return nil
	}
	cloned := value.Clone()
	return &cloned
}

// publishResumeBarrierMarker publishes one resume-barrier document as a single
// visible state change: the crash-witness harness polls the reached path,
// reads the first document it can see, and parses it for the exact daemon,
// target and lease-armed fields, so a create-then-write sequence would expose
// an empty or truncated marker to that poll. The document is assembled in a
// temporary file in the destination directory and renamed into place; the
// destination must still be absent, which keeps the create-with-O_EXCL
// contract the barrier already validates before it starts.
func publishResumeBarrierMarker(path string, contents []byte) error {
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("barrier marker %q already exists", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".partial-*")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	written, writeErr := temporary.Write(contents)
	if writeErr == nil && written != len(contents) {
		writeErr = io.ErrShortWrite
	}
	if writeErr == nil {
		writeErr = temporary.Sync()
	}
	if closeErr := temporary.Close(); writeErr == nil {
		writeErr = closeErr
	}
	if writeErr == nil {
		writeErr = os.Rename(temporaryPath, path)
	}
	if writeErr != nil {
		_ = os.Remove(temporaryPath)
		return writeErr
	}
	return nil
}

func assertResumeBarrierPathAbsent(path string) error {
	_, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err == nil {
		return errors.New("path already exists")
	}
	return err
}
