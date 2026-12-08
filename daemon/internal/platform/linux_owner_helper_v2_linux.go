//go:build linux && amd64

package platform

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"github.com/wxxb789/symmetry/daemon/internal/protocol"
	linuxgate "github.com/wxxb789/symmetry/daemon/native/linux-gate/protocol"
)

var (
	ErrLinuxOwnerHelperV2OwnerLost         = errors.New("Linux owner helper observed daemon-owner loss")
	ErrLinuxOwnerHelperV2NotCommitted      = errors.New("Linux owner helper has no durable handoff acknowledgement")
	ErrLinuxOwnerHelperV2LeaseUnarmed      = errors.New("Linux owner helper has no acknowledged initial lease")
	ErrLinuxOwnerHelperV2ReleaseUsed       = errors.New("Linux owner helper RELEASE is single-use")
	ErrLinuxOwnerHelperV2StopUnproven      = errors.New("Linux owner helper stop is unproven")
	ErrLinuxOwnerHelperV2RecoveryOnly      = errors.New("Linux owner helper is latched to recovery-only mode")
	ErrLinuxOwnerHelperV2ReleaseUnresolved = errors.New("Linux owner helper release outcome is unresolved")
	errLinuxOwnerHelperV2WitnessExit       = errors.New("Linux owner helper exited at the selected post-RELEASE witness boundary")
	errLinuxOwnerProcessChildrenChanged    = errors.New("Linux process child census snapshot changed")
)

// LinuxOwnerHelperV2Prepared is evidence from the helper's actual parked-gate
// observation. PIDFD is an independently transferred pin for the daemon's
// emergency mirror; the helper retains its own pidfd inside PreparedGate.
type LinuxOwnerHelperV2Prepared struct {
	Gate          authority.LinuxCgroupGateIdentity
	Launcher      authority.LinuxCgroupProcessIdentity
	LauncherExit  authority.LinuxCgroupExitProof
	UserNamespace LinuxUserNamespaceIdentity
	PIDFD         *os.File
}

func (prepared *LinuxOwnerHelperV2Prepared) Close() error {
	if prepared == nil || prepared.PIDFD == nil {
		return nil
	}
	err := prepared.PIDFD.Close()
	prepared.PIDFD = nil
	return err
}

// LinuxOwnerHelperV2PrepareError preserves exact producer evidence on an
// unsuccessful preparation. A returned PIDFD is owned by the caller and is
// never treated as proof of a successful gate or exec.
type LinuxOwnerHelperV2PrepareError struct {
	Code         string
	Launcher     *authority.LinuxCgroupProcessIdentity
	LauncherExit *authority.LinuxCgroupExitProof
	GateProcess  *authority.LinuxCgroupProcessIdentity
	Gate         *authority.LinuxCgroupGateIdentity
	GateOutcome  *authority.LinuxCgroupGateProductionResult
	PIDFD        *os.File
}

func (failure *LinuxOwnerHelperV2PrepareError) Error() string {
	if failure == nil {
		return "Linux owner helper preparation failed"
	}
	return fmt.Sprintf("Linux owner helper preparation failed (%s)", failure.Code)
}

func (failure *LinuxOwnerHelperV2PrepareError) Unwrap() error {
	if failure != nil && failure.GateOutcome != nil {
		return linuxgate.ErrGateNeverProduced
	}
	if failure != nil && failure.Code == "launch_outcome_unknown" {
		return linuxgate.ErrOutcomeUnknown
	}
	return nil
}

func (failure *LinuxOwnerHelperV2PrepareError) Close() error {
	if failure == nil || failure.PIDFD == nil {
		return nil
	}
	err := failure.PIDFD.Close()
	failure.PIDFD = nil
	return err
}

type LinuxOwnerHelperV2Status struct {
	RunKey                LinuxOwnerAnchorRunKey
	Fence                 protocol.Fence
	Helper                authority.LinuxCgroupProcessIdentity
	State                 string
	OwnerLost             bool
	CommitAcknowledged    bool
	ReleaseAttempted      bool
	Released              bool
	LeaseLive             bool
	LeaseSequence         uint64
	StopRequested         bool
	StopAttempted         bool
	ReleaseInFlight       bool
	WitnessDropObserved   bool
	WitnessDropOperation  string
	WitnessActionObserved bool
	WitnessAction         string
	Exit                  *LinuxOwnerHelperV2Exit
	Launcher              *authority.LinuxCgroupProcessIdentity
	LauncherExit          *authority.LinuxCgroupExitProof
	Gate                  *authority.LinuxCgroupGateIdentity
	UserNamespace         *LinuxUserNamespaceIdentity
	PIDFD                 *os.File
	StopEvidence          *LinuxOwnerHelperV2StopEvidence
	ErrorCode             string
}

// LinuxOwnerHelperV2Exit reports a kernel waitid(P_PIDFD) result from the
// helper, which is the gate's actual parent/reaper.
type LinuxOwnerHelperV2Exit struct {
	Process    authority.LinuxCgroupProcessIdentity
	Exited     bool
	ExitCode   int
	Signal     int
	CoreDumped bool
	Proof      authority.LinuxCgroupExitProof
}

type linuxOwnerHelperV2StatusSnapshot struct {
	LeaseLive       bool   `json:"lease_live"`
	LeaseSequence   uint64 `json:"lease_sequence"`
	StopRequested   bool   `json:"stop_requested"`
	StopAttempted   bool   `json:"stop_attempted"`
	ReleaseInFlight bool   `json:"release_in_flight"`
}

// LinuxOwnerHelperV2Client is the daemon's authenticated per-run IPC handle.
// Closing it only closes this connection; the separate OwnerFD is the actual
// daemon-death latch returned by StartHelper.
type LinuxOwnerHelperV2Client struct {
	mu           sync.Mutex
	connection   *net.UnixConn
	grant        LinuxOwnerAnchorGrant
	helper       authority.LinuxCgroupProcessIdentity
	client       authority.LinuxCgroupProcessIdentity
	owner        linuxgate.OwnerConfig
	recoveryOnly bool
	closed       bool
}

func (client *LinuxOwnerHelperV2Client) newRequest(operation string) linuxOwnerHelperV2Request {
	return linuxOwnerHelperV2Request{
		Version: linuxOwnerHelperV2Version, Operation: operation,
		ClientPID: client.client.PID, ClientIdentity: client.client.Identity,
		Grant: client.grant,
	}
}

// LinuxOwnerHelperV2ReleaseUnresolvedError preserves the measured physical
// stop evidence from a post-RELEASE failure. The caller still owns the
// unresolved run, but no longer has to treat an executed native target as if
// no stop evidence existed.
type LinuxOwnerHelperV2ReleaseUnresolvedError struct {
	Code     string
	Evidence *LinuxOwnerHelperV2StopEvidence
	Detail   *LinuxOwnerHelperV2ReleaseErrorDetail
}

func (failure *LinuxOwnerHelperV2ReleaseUnresolvedError) Error() string {
	if failure == nil {
		return ErrLinuxOwnerHelperV2ReleaseUnresolved.Error()
	}
	parts := make([]string, 0, 2)
	if failure.Code != "" {
		parts = append(parts, failure.Code)
	}
	if failure.Detail != nil {
		parts = append(parts, failure.Detail.String())
	}
	if len(parts) == 0 {
		return ErrLinuxOwnerHelperV2ReleaseUnresolved.Error()
	}
	return fmt.Sprintf("%s (%s)", ErrLinuxOwnerHelperV2ReleaseUnresolved, strings.Join(parts, "; "))
}

func (failure *LinuxOwnerHelperV2ReleaseUnresolvedError) Unwrap() error {
	return ErrLinuxOwnerHelperV2ReleaseUnresolved
}

func (client *LinuxOwnerHelperV2Client) setDeadline(ctx context.Context, timeout time.Duration) error {
	if client == nil || ctx == nil || client.connection == nil || client.closed {
		return errors.New("Linux owner helper client is closed")
	}
	var deadline time.Time
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
	}
	if ctxDeadline, ok := ctx.Deadline(); ok && (deadline.IsZero() || ctxDeadline.Before(deadline)) {
		deadline = ctxDeadline
	}
	return client.connection.SetDeadline(deadline)
}

func (client *LinuxOwnerHelperV2Client) request(ctx context.Context, request linuxOwnerHelperV2Request, fds ...int) (linuxOwnerHelperV2Response, []int, error) {
	if client == nil || ctx == nil {
		return linuxOwnerHelperV2Response{}, nil, errors.New("Linux owner helper request is incomplete")
	}
	client.mu.Lock()
	defer client.mu.Unlock()
	if err := client.setDeadline(ctx, linuxOwnerHelperV2Timeout); err != nil {
		return linuxOwnerHelperV2Response{}, nil, err
	}
	stopClose := context.AfterFunc(ctx, func() { _ = client.connection.Close() })
	defer stopClose()
	if err := writeLinuxOwnerHelperV2Request(client.connection, request, fds...); err != nil {
		return linuxOwnerHelperV2Response{}, nil, err
	}
	response, rights, err := readLinuxOwnerHelperV2Response(client.connection)
	if err != nil {
		closeLinuxOwnerAnchorFDs(rights)
		return linuxOwnerHelperV2Response{}, nil, err
	}
	if !response.matches(client.grant, client.helper) || response.Operation != request.Operation {
		closeLinuxOwnerAnchorFDs(rights)
		return linuxOwnerHelperV2Response{}, nil, errors.New("Linux owner helper response differs from the exact request grant")
	}
	_ = client.connection.SetDeadline(time.Time{})
	return response, rights, nil
}

func (client *LinuxOwnerHelperV2Client) Prepare(ctx context.Context, onLauncherStart func(context.Context, authority.LinuxCgroupProcessIdentity) error) (*LinuxOwnerHelperV2Prepared, error) {
	if client == nil || onLauncherStart == nil {
		return nil, errors.New("Linux owner helper prepare requires a durable launcher-ack callback")
	}
	client.mu.Lock()
	defer client.mu.Unlock()
	if err := client.setDeadline(ctx, linuxOwnerHelperV2Timeout); err != nil {
		return nil, err
	}
	stopClose := context.AfterFunc(ctx, func() { _ = client.connection.Close() })
	defer stopClose()
	if err := writeLinuxOwnerHelperV2Request(client.connection, client.newRequest("prepare")); err != nil {
		return nil, err
	}
	var callbackErr error
	for {
		response, rights, err := readLinuxOwnerHelperV2Response(client.connection)
		if err != nil {
			closeLinuxOwnerAnchorFDs(rights)
			return nil, err
		}
		if !response.matches(client.grant, client.helper) {
			closeLinuxOwnerAnchorFDs(rights)
			return nil, errors.New("Linux owner helper prepare event differs from the exact RunKey and helper")
		}
		switch response.Operation {
		case "launcher-start":
			if len(rights) != 0 || response.Launcher == nil || response.Launcher.Validate() != nil {
				closeLinuxOwnerAnchorFDs(rights)
				return nil, errors.New("Linux owner helper launcher event is incomplete")
			}
			callbackErr = onLauncherStart(ctx, *response.Launcher)
			ack := client.newRequest("launcher-ack")
			ack.Launcher = response.Launcher
			ack.Accepted = callbackErr == nil
			if err := writeLinuxOwnerHelperV2Request(client.connection, ack); err != nil {
				return nil, err
			}
		case "gate-ready":
			if response.Status != "ready" || response.Gate == nil || response.Gate.Validate() != nil ||
				response.Launcher == nil || response.LauncherExit == nil || response.UserNamespace == nil || len(rights) != 1 {
				closeLinuxOwnerAnchorFDs(rights)
				return nil, errors.New("Linux owner helper returned an incomplete parked-gate event")
			}
			if err := verifyLinuxOwnerAnchorPIDFD(rights[0], response.Gate.Process); err != nil {
				closeLinuxOwnerAnchorFDs(rights)
				return nil, fmt.Errorf("verify daemon mirror pidfd for parked A gate: %w", err)
			}
			pidfd := os.NewFile(uintptr(rights[0]), "symmetry-daemon-linux-owner-gate-pidfd")
			if pidfd == nil {
				closeLinuxOwnerAnchorFDs(rights)
				return nil, errors.New("wrap transferred parked-gate pidfd")
			}
			prepared := &LinuxOwnerHelperV2Prepared{
				Gate: *response.Gate, Launcher: *response.Launcher, LauncherExit: *response.LauncherExit,
				UserNamespace: *response.UserNamespace, PIDFD: pidfd,
			}
			if err := prepared.ValidateFor(client.grant, client.helper); err != nil {
				_ = prepared.Close()
				return nil, err
			}
			_ = client.connection.SetDeadline(time.Time{})
			return prepared, nil
		case "prepare-failed":
			failure := &LinuxOwnerHelperV2PrepareError{
				Code: response.ErrorCode, Launcher: cloneLinuxOwnerProcessIdentity(response.Launcher),
				LauncherExit: cloneLinuxOwnerAnchorExitProof(response.LauncherExit),
				GateProcess:  cloneLinuxOwnerProcessIdentity(response.GateProcess),
				Gate:         cloneLinuxOwnerGateIdentity(response.Gate), GateOutcome: response.GateOutcome,
			}
			if response.GateProcess != nil {
				if len(rights) != 1 || verifyLinuxOwnerAnchorPIDFDIdentity(rights[0], *response.GateProcess) != nil {
					closeLinuxOwnerAnchorFDs(rights)
					return nil, errors.New("unresolved Linux owner gate did not carry its exact pidfd")
				}
				failure.PIDFD = os.NewFile(uintptr(rights[0]), "symmetry-unresolved-linux-owner-gate-pidfd")
				if failure.PIDFD == nil {
					closeLinuxOwnerAnchorFDs(rights)
					return nil, errors.New("wrap unresolved Linux owner gate pidfd")
				}
			} else if len(rights) != 0 {
				closeLinuxOwnerAnchorFDs(rights)
				return nil, errors.New("gate-free Linux owner preparation carried an unexpected pidfd")
			}
			if failure.GateOutcome != nil {
				if failure.Launcher == nil || failure.LauncherExit == nil || failure.GateOutcome.ValidateFor(client.grant.LaunchToken, *failure.Launcher) != nil ||
					!failure.LauncherExit.ValidForOwnedDescendant(*failure.Launcher, client.helper, client.grant.Anchor, nil) {
					_ = failure.Close()
					return nil, errors.New("Linux no-gate result lacks exact authenticated producer-exit evidence")
				}
			}
			_ = client.connection.SetDeadline(time.Time{})
			if callbackErr != nil {
				return nil, errors.Join(fmt.Errorf("durably bind and arm exact Linux root launcher: %w", callbackErr), failure)
			}
			return nil, failure
		default:
			closeLinuxOwnerAnchorFDs(rights)
			return nil, fmt.Errorf("unexpected Linux owner helper prepare event %q", response.Operation)
		}
	}
}

func (prepared *LinuxOwnerHelperV2Prepared) ValidateFor(grant LinuxOwnerAnchorGrant, helper authority.LinuxCgroupProcessIdentity) error {
	if prepared == nil || grant.Validate() != nil || helper.Validate() != nil || prepared.Gate.Validate() != nil ||
		prepared.Launcher.Validate() != nil || prepared.LauncherExit.Validate() != nil ||
		!prepared.LauncherExit.ValidForOwnedDescendant(prepared.Launcher, helper, grant.Anchor, nil) ||
		prepared.Gate.Process.Validate() != nil || prepared.Gate.HostUID != grant.OwnerUID ||
		!prepared.Gate.Cgroup.Equal(grant.Leaf) || !prepared.UserNamespace.valid() || prepared.PIDFD == nil {
		return errors.New("Linux owner helper prepared-gate evidence is not bound to the exact run")
	}
	return verifyLinuxOwnerAnchorPIDFD(int(prepared.PIDFD.Fd()), prepared.Gate.Process)
}

func (client *LinuxOwnerHelperV2Client) Commit(ctx context.Context, prepared LinuxOwnerHelperV2Prepared) error {
	if err := prepared.ValidateFor(client.grant, client.helper); err != nil {
		return err
	}
	request := client.newRequest("commit")
	request.Gate = &prepared.Gate
	request.Launcher = &prepared.Launcher
	request.LauncherExit = &prepared.LauncherExit
	response, rights, err := client.request(ctx, request)
	closeLinuxOwnerAnchorFDs(rights)
	if err != nil {
		return err
	}
	if (response.Status != "committed" && response.Status != "already_committed") || len(rights) != 0 {
		return linuxOwnerHelperV2ResponseError(response)
	}
	return nil
}

// AcknowledgeHelper opens the one RunKey-scoped launch phase. The caller must
// invoke it only after its Store callback durably bound this exact helper and
// grant; the helper has no Store access and will not infer that ACK from a
// returned PID or socket connection.
func (client *LinuxOwnerHelperV2Client) AcknowledgeHelper(ctx context.Context) error {
	request := client.newRequest("helper-bound")
	request.Helper = cloneLinuxOwnerProcessIdentity(&client.helper)
	response, rights, err := client.request(ctx, request)
	closeLinuxOwnerAnchorFDs(rights)
	if err != nil {
		return err
	}
	if response.Status != "bound" && response.Status != "already_bound" {
		return errors.New("Linux owner helper did not accept the durable helper/grant acknowledgement")
	}
	return nil
}

func (client *LinuxOwnerHelperV2Client) RenewLease(ctx context.Context, deadline time.Duration, sequence uint64) error {
	if deadline <= 0 || sequence == 0 {
		return errors.New("Linux owner helper lease deadline and sequence must be positive")
	}
	request := client.newRequest("renew-lease")
	request.LeaseNanos = int64(deadline)
	request.Sequence = sequence
	response, rights, err := client.request(ctx, request)
	closeLinuxOwnerAnchorFDs(rights)
	if err != nil {
		return err
	}
	if response.Status != "acknowledged" && response.Status != "already_acknowledged" {
		return linuxOwnerHelperV2ResponseError(response)
	}
	if response.LeaseSequence != sequence {
		return errors.New("Linux owner helper lease acknowledgement sequence differs")
	}
	return nil
}

// Release requests one guarded production clone or retained-reuse release. A
// clone callback must durably persist and read back the exact checkout receipt;
// no B exec proceeds unless it returns nil, and an unknown result never retries
// RELEASE.
func (client *LinuxOwnerHelperV2Client) Release(
	ctx context.Context,
	command linuxgate.NativeCommand,
	onCheckoutReady func(context.Context, authority.LinuxCloneCheckoutReceipt) error,
) error {
	if client == nil || ctx == nil {
		return errors.New("Linux owner helper release client is incomplete")
	}
	if (command.Clone == nil && command.Reuse == nil) || (command.Clone == nil && onCheckoutReady != nil) ||
		!linuxOwnerHelperV2CloneGrantMatchesRun(command, client.grant, command.Dir) {
		return errors.New("production Linux owner helper release requires exactly one exact B-owned clone or reuse grant")
	}
	if err := command.Validate(); err != nil {
		return err
	}
	var cloneGrant *authority.LinuxCloneGrant
	if command.Clone != nil {
		copy := command.Clone.Clone()
		cloneGrant = &copy
	}
	var reuse *authority.LinuxCloneReuseGrant
	if command.Reuse != nil {
		copy := command.Reuse.Clone()
		reuse = &copy
	}
	wire := &linuxOwnerHelperV2Command{
		Path: command.Path, Args: append([]string(nil), command.Args...),
		Env: append([]string(nil), command.Env...), Dir: command.Dir, Clone: cloneGrant, Reuse: reuse,
	}
	request := client.newRequest("release")
	request.Command = wire
	fds := []int{-1, -1, -1}
	if command.Stdin != nil {
		fds[0] = int(command.Stdin.Fd())
	}
	if command.Stdout != nil {
		fds[1] = int(command.Stdout.Fd())
	}
	if command.Stderr != nil {
		fds[2] = int(command.Stderr.Fd())
	}
	return client.releaseWithCheckoutReady(ctx, request, fds, cloneGrant, onCheckoutReady)
}

func (client *LinuxOwnerHelperV2Client) releaseWithCheckoutReady(
	ctx context.Context,
	request linuxOwnerHelperV2Request,
	fds []int,
	cloneGrant *authority.LinuxCloneGrant,
	onCheckoutReady func(context.Context, authority.LinuxCloneCheckoutReceipt) error,
) error {
	client.mu.Lock()
	defer client.mu.Unlock()
	if err := client.setDeadline(ctx, linuxOwnerHelperV2Timeout); err != nil {
		return err
	}
	stopClose := context.AfterFunc(ctx, func() { _ = client.connection.Close() })
	defer stopClose()
	if err := writeLinuxOwnerHelperV2Request(client.connection, request, fds...); err != nil {
		client.invalidateLocked()
		return err
	}
	checkoutSeen := false
	for {
		response, rights, err := readLinuxOwnerHelperV2Response(client.connection)
		closeLinuxOwnerAnchorFDs(rights)
		if err != nil {
			client.invalidateLocked()
			return err
		}
		if !response.matches(client.grant, client.helper) || len(rights) != 0 {
			client.invalidateLocked()
			return errors.New("Linux owner helper release event differs from the exact request grant")
		}
		switch response.Operation {
		case "checkout-ready":
			if cloneGrant == nil || checkoutSeen || response.Status != "ready" || response.CheckoutReceipt == nil ||
				!linuxOwnerHelperV2CheckoutReceiptMatches(*response.CheckoutReceipt, *cloneGrant) {
				client.invalidateLocked()
				return errors.New("Linux owner helper checkout-ready receipt differs from the exact clone grant")
			}
			checkoutSeen = true
			receipt := response.CheckoutReceipt.Clone()
			var callbackErr error
			if response.OwnerLost {
				callbackErr = ErrLinuxOwnerHelperV2OwnerLost
			} else if !response.CommitAcknowledged || !response.ReleaseAttempted || response.Released {
				callbackErr = errors.New("Linux owner helper checkout event is outside the committed one-use release phase")
			} else {
				callbackErr = onCheckoutReady(ctx, receipt)
			}
			ack := client.newRequest("checkout-ready-ack")
			ack.Accepted = callbackErr == nil
			ack.CheckoutReceipt = &receipt
			if err := writeLinuxOwnerHelperV2Request(client.connection, ack); err != nil {
				client.invalidateLocked()
				return errors.Join(callbackErr, err)
			}
			if callbackErr != nil {
				final, finalRights, readErr := readLinuxOwnerHelperV2Response(client.connection)
				closeLinuxOwnerAnchorFDs(finalRights)
				if readErr != nil {
					client.invalidateLocked()
					return errors.Join(callbackErr, readErr)
				}
				if !final.matches(client.grant, client.helper) || len(finalRights) != 0 || final.Operation != "release" {
					client.invalidateLocked()
					return errors.Join(callbackErr, errors.New("Linux owner helper omitted the terminal release result after checkout rejection"))
				}
				_ = client.connection.SetDeadline(time.Time{})
				if final.Status == "released" {
					return errors.Join(callbackErr, errors.New("Linux owner helper released the Clone after checkout callback rejection"))
				}
				return errors.Join(callbackErr, linuxOwnerHelperV2ResponseError(final))
			}
		case "release":
			if response.Status != "released" {
				_ = client.connection.SetDeadline(time.Time{})
				return linuxOwnerHelperV2ResponseError(response)
			}
			if (cloneGrant != nil && !checkoutSeen) || response.OwnerLost || !response.CommitAcknowledged || !response.ReleaseAttempted ||
				!response.Released || response.CheckoutReceipt != nil {
				client.invalidateLocked()
				return errors.New("Linux owner helper release response violates the durable Clone checkout contract")
			}
			_ = client.connection.SetDeadline(time.Time{})
			return nil
		default:
			client.invalidateLocked()
			return fmt.Errorf("Linux owner helper sent unexpected release event %q", response.Operation)
		}
	}
}

func (client *LinuxOwnerHelperV2Client) invalidateLocked() {
	if client == nil || client.closed {
		return
	}
	client.closed = true
	if client.connection != nil {
		_ = client.connection.Close()
	}
}

func (client *LinuxOwnerHelperV2Client) Stop(ctx context.Context) (LinuxOwnerHelperV2StopEvidence, error) {
	if client == nil || ctx == nil {
		return LinuxOwnerHelperV2StopEvidence{}, errors.New("Linux owner helper stop client is incomplete")
	}
	stopClient, err := client.openParallelControl(ctx)
	if err != nil {
		return LinuxOwnerHelperV2StopEvidence{}, err
	}
	defer stopClient.Close()
	request := stopClient.newRequest("stop")
	response, rights, err := stopClient.request(ctx, request)
	closeLinuxOwnerAnchorFDs(rights)
	if err != nil {
		return LinuxOwnerHelperV2StopEvidence{}, err
	}
	if response.Status != "stopped" || response.StopEvidence == nil {
		return LinuxOwnerHelperV2StopEvidence{}, errors.Join(ErrLinuxOwnerHelperV2StopUnproven, linuxOwnerHelperV2ResponseError(response))
	}
	if response.StopEvidence.PreGate != nil {
		if err := response.StopEvidence.ValidateFor(client.grant, client.helper, authority.LinuxCgroupProcessIdentity{}, authority.LinuxCgroupGateIdentity{}); err != nil {
			return LinuxOwnerHelperV2StopEvidence{}, err
		}
		return *response.StopEvidence, nil
	}
	var launcher authority.LinuxCgroupProcessIdentity
	var gate authority.LinuxCgroupGateIdentity
	if response.Launcher != nil {
		launcher = *response.Launcher
	}
	if response.Gate != nil {
		gate = *response.Gate
	}
	if err := response.StopEvidence.ValidateFor(client.grant, client.helper, launcher, gate); err != nil {
		return LinuxOwnerHelperV2StopEvidence{}, err
	}
	return *response.StopEvidence, nil
}

// FenceBeforeAbort terminalizes a helper whose protocol.Prepare entrypoint was
// never called. App then waits/reaps the helper through the anchor before it
// asks State to abort the reserved leaf; an empty cgroup alone is not enough.
func (client *LinuxOwnerHelperV2Client) FenceBeforeAbort(ctx context.Context) (LinuxOwnerHelperV2PreGateStopEvidence, error) {
	request := client.newRequest("fence-before-abort")
	response, rights, err := client.request(ctx, request)
	closeLinuxOwnerAnchorFDs(rights)
	if err != nil {
		return LinuxOwnerHelperV2PreGateStopEvidence{}, err
	}
	if response.Status != "fenced_before_abort" || response.StopEvidence == nil || response.StopEvidence.PreGate == nil {
		return LinuxOwnerHelperV2PreGateStopEvidence{}, linuxOwnerHelperV2ResponseError(response)
	}
	if err := response.StopEvidence.PreGate.ValidateFor(client.grant, client.helper); err != nil || response.StopEvidence.PreGate.PrepareAttempted {
		return LinuxOwnerHelperV2PreGateStopEvidence{}, errors.New("helper fence evidence is not the exact no-Prepare reservation branch")
	}
	return *response.StopEvidence.PreGate, nil
}

// Wait blocks for exact helper-owned gate wait/reap. The pidfd readiness
// notification alone is never returned as an exit result.
func (client *LinuxOwnerHelperV2Client) Wait(ctx context.Context) (LinuxOwnerHelperV2Exit, error) {
	if client == nil || ctx == nil {
		return LinuxOwnerHelperV2Exit{}, errors.New("Linux owner helper wait is incomplete")
	}
	waitClient, err := client.openParallelControl(ctx)
	if err != nil {
		return LinuxOwnerHelperV2Exit{}, err
	}
	defer waitClient.Close()
	waitClient.mu.Lock()
	defer waitClient.mu.Unlock()
	if err := waitClient.setDeadline(ctx, 0); err != nil {
		return LinuxOwnerHelperV2Exit{}, err
	}
	stopClose := context.AfterFunc(ctx, func() { _ = waitClient.connection.Close() })
	defer stopClose()
	request := waitClient.newRequest("wait")
	if err := writeLinuxOwnerHelperV2Request(waitClient.connection, request); err != nil {
		return LinuxOwnerHelperV2Exit{}, err
	}
	response, rights, err := readLinuxOwnerHelperV2Response(waitClient.connection)
	if err != nil {
		closeLinuxOwnerAnchorFDs(rights)
		return LinuxOwnerHelperV2Exit{}, err
	}
	if !response.matches(waitClient.grant, waitClient.helper) || response.Operation != "wait" || len(rights) != 0 ||
		response.Status != "waited" || response.ExitResult == nil || response.Gate == nil {
		closeLinuxOwnerAnchorFDs(rights)
		return LinuxOwnerHelperV2Exit{}, linuxOwnerHelperV2ResponseError(response)
	}
	result := *response.ExitResult
	if err := result.Proof.Validate(); err != nil || !result.Process.Equal(response.Gate.Process) ||
		!result.Proof.ValidForOwnedDescendant(result.Process, waitClient.helper, waitClient.grant.Anchor, nil) {
		return LinuxOwnerHelperV2Exit{}, errors.New("Linux owner helper wait result lacks exact gate reaping evidence")
	}
	_ = waitClient.connection.SetDeadline(time.Time{})
	return result, nil
}

func (client *LinuxOwnerHelperV2Client) openParallelControl(ctx context.Context) (*LinuxOwnerHelperV2Client, error) {
	if client == nil || ctx == nil {
		return nil, errors.New("Linux owner helper parallel control connection is incomplete")
	}
	identity, err := ProcessIdentity(os.Getpid())
	if err != nil || identity != client.client.Identity {
		return nil, fmt.Errorf("authenticate the original daemon for parallel helper control: %w", errOr(err, errors.New("daemon creation identity changed")))
	}
	connected, err := (&net.Dialer{Timeout: linuxOwnerHelperV2Timeout}).DialContext(ctx, "unixpacket", client.grant.RecoveryEndpoint)
	if err != nil {
		return nil, sanitizeLinuxOwnerAnchorSocketError(err)
	}
	connection, ok := connected.(*net.UnixConn)
	if !ok {
		_ = connected.Close()
		return nil, errors.New("Linux owner helper endpoint is not a Unix seqpacket socket")
	}
	peer, err := linuxOwnerHelperPeerFromConn(connection, client.owner)
	if err != nil || peer.PID != client.helper.PID || peer.Identity != client.helper.Identity {
		_ = connection.Close()
		return nil, fmt.Errorf("authenticate exact helper for parallel wait: %w", errOr(err, errors.New("helper identity differs")))
	}
	parallel := &LinuxOwnerHelperV2Client{
		connection: connection, grant: client.grant, helper: client.helper,
		client: client.client, owner: client.owner, recoveryOnly: client.recoveryOnly,
	}
	if err := parallel.setDeadline(ctx, linuxOwnerHelperV2Timeout); err != nil {
		_ = connection.Close()
		return nil, err
	}
	stopClose := context.AfterFunc(ctx, func() { _ = connection.Close() })
	defer stopClose()
	if err := writeLinuxOwnerHelperV2Request(connection, parallel.newRequest("hello")); err != nil {
		_ = connection.Close()
		return nil, err
	}
	response, rights, err := readLinuxOwnerHelperV2Response(connection)
	closeLinuxOwnerAnchorFDs(rights)
	if err != nil || !response.matches(client.grant, client.helper) || response.Operation != "hello" || len(rights) != 0 ||
		(response.Status != "ready" && response.Status != "recovery_only") {
		_ = connection.Close()
		return nil, fmt.Errorf("authenticate parallel Linux owner helper session: %w", errOr(err, errors.New("helper denied the exact run grant")))
	}
	parallel.recoveryOnly = response.Status == "recovery_only"
	_ = connection.SetDeadline(time.Time{})
	return parallel, nil
}

func (client *LinuxOwnerHelperV2Client) Status(ctx context.Context) (LinuxOwnerHelperV2Status, error) {
	if client == nil || ctx == nil {
		return LinuxOwnerHelperV2Status{}, errors.New("Linux owner helper status client is incomplete")
	}
	statusClient, err := client.openParallelControl(ctx)
	if err != nil {
		return LinuxOwnerHelperV2Status{}, err
	}
	defer statusClient.Close()
	request := statusClient.newRequest("status")
	response, rights, err := statusClient.request(ctx, request)
	if err != nil {
		closeLinuxOwnerAnchorFDs(rights)
		return LinuxOwnerHelperV2Status{}, err
	}
	snapshot := response.StatusSnapshot
	if snapshot == nil || snapshot.LeaseSequence != response.LeaseSequence ||
		snapshot.LeaseLive && snapshot.LeaseSequence == 0 ||
		snapshot.StopAttempted && !snapshot.StopRequested ||
		snapshot.ReleaseInFlight && !response.ReleaseAttempted || response.Released && !response.ReleaseAttempted {
		closeLinuxOwnerAnchorFDs(rights)
		return LinuxOwnerHelperV2Status{}, errors.New("Linux owner helper Status lacks a consistent fresh lease/stop snapshot")
	}
	if response.WitnessActionObserved &&
		(response.WitnessAction != linuxOwnerHelperV2WitnessCrashAfterRelease || !response.ReleaseAttempted || !response.Released) ||
		!response.WitnessActionObserved && response.WitnessAction != "" {
		closeLinuxOwnerAnchorFDs(rights)
		return LinuxOwnerHelperV2Status{}, errors.New("Linux owner helper Status has an invalid post-RELEASE witness action")
	}
	status := LinuxOwnerHelperV2Status{
		RunKey: response.RunKey, Fence: response.Fence, Helper: response.Helper,
		State: response.Status, OwnerLost: response.OwnerLost,
		CommitAcknowledged: response.CommitAcknowledged,
		ReleaseAttempted:   response.ReleaseAttempted, Released: response.Released,
		LeaseLive: snapshot.LeaseLive, LeaseSequence: snapshot.LeaseSequence,
		StopRequested: snapshot.StopRequested, StopAttempted: snapshot.StopAttempted,
		ReleaseInFlight:     snapshot.ReleaseInFlight,
		WitnessDropObserved: response.WitnessDropObserved, WitnessDropOperation: response.WitnessDropOperation,
		WitnessActionObserved: response.WitnessActionObserved, WitnessAction: response.WitnessAction,
		Exit:          response.ExitResult,
		Launcher:      cloneLinuxOwnerProcessIdentity(response.Launcher),
		LauncherExit:  cloneLinuxOwnerAnchorExitProof(response.LauncherExit),
		Gate:          cloneLinuxOwnerGateIdentity(response.Gate),
		UserNamespace: response.UserNamespace,
		StopEvidence:  response.StopEvidence, ErrorCode: response.ErrorCode,
	}
	if response.Gate != nil {
		if len(rights) == 1 {
			if err := verifyLinuxOwnerAnchorPIDFDIdentity(rights[0], response.Gate.Process); err != nil {
				closeLinuxOwnerAnchorFDs(rights)
				return LinuxOwnerHelperV2Status{}, err
			}
			status.PIDFD = os.NewFile(uintptr(rights[0]), "symmetry-recovered-linux-owner-gate-pidfd")
			if status.PIDFD == nil {
				closeLinuxOwnerAnchorFDs(rights)
				return LinuxOwnerHelperV2Status{}, errors.New("wrap recovered Linux owner gate pidfd")
			}
			captured, err := CaptureLinuxUserNamespaceIdentity(response.Gate.Process.PID, response.Gate.Process.Identity, status.PIDFD)
			if err != nil || response.UserNamespace == nil || captured != *response.UserNamespace {
				_ = status.PIDFD.Close()
				return LinuxOwnerHelperV2Status{}, fmt.Errorf("verify recovered gate user namespace: %w", errOr(err, errors.New("namespace identity differs")))
			}
		} else if len(rights) != 0 || response.Status != "stopped" {
			closeLinuxOwnerAnchorFDs(rights)
			return LinuxOwnerHelperV2Status{}, errors.New("Linux owner helper recovery status lacks the exact retained gate pidfd")
		}
	} else if len(rights) != 0 {
		closeLinuxOwnerAnchorFDs(rights)
		return LinuxOwnerHelperV2Status{}, errors.New("gate-free helper status carried an unexpected pidfd")
	}
	return status, nil
}

func (status *LinuxOwnerHelperV2Status) Close() error {
	if status == nil || status.PIDFD == nil {
		return nil
	}
	err := status.PIDFD.Close()
	status.PIDFD = nil
	return err
}

func (client *LinuxOwnerHelperV2Client) AcknowledgeStopReceipt(ctx context.Context, receipt authority.StopReceipt) error {
	request := client.newRequest("ack-stop-receipt")
	request.Receipt = &receipt
	response, rights, err := client.request(ctx, request)
	closeLinuxOwnerAnchorFDs(rights)
	if err != nil {
		return err
	}
	if response.Status != "receipt_acknowledged" {
		return linuxOwnerHelperV2ResponseError(response)
	}
	return nil
}

func (client *LinuxOwnerHelperV2Client) AcknowledgePreGateStopReceipt(ctx context.Context, receipt authority.LinuxCgroupPreGateStopReceipt) error {
	request := client.newRequest("ack-stop-receipt")
	request.PreGateReceipt = &receipt
	response, rights, err := client.request(ctx, request)
	closeLinuxOwnerAnchorFDs(rights)
	if err != nil {
		return err
	}
	if response.Status != "receipt_acknowledged" {
		return linuxOwnerHelperV2ResponseError(response)
	}
	return nil
}

func (client *LinuxOwnerHelperV2Client) ReleaseAfterClear(ctx context.Context, proof authority.SupervisorHandoffReleaseProof) error {
	request := client.newRequest("release-run")
	request.ReleaseProof = &proof
	response, rights, err := client.request(ctx, request)
	closeLinuxOwnerAnchorFDs(rights)
	if err != nil {
		return err
	}
	if response.Status != "released_after_clear" {
		return linuxOwnerHelperV2ResponseError(response)
	}
	return nil
}

func (client *LinuxOwnerHelperV2Client) ReleaseAfterPreGateClear(ctx context.Context, proof authority.LinuxCgroupPreGateReleaseProof) error {
	request := client.newRequest("release-run")
	request.PreGateReleaseProof = &proof
	response, rights, err := client.request(ctx, request)
	closeLinuxOwnerAnchorFDs(rights)
	if err != nil {
		return err
	}
	if response.Status != "released_after_clear" {
		return linuxOwnerHelperV2ResponseError(response)
	}
	return nil
}

func (client *LinuxOwnerHelperV2Client) ReleaseAfterReservationAbort(ctx context.Context, proof authority.LinuxCgroupReservationAbortProof) error {
	request := client.newRequest("release-run")
	request.AbortProof = &proof
	response, rights, err := client.request(ctx, request)
	closeLinuxOwnerAnchorFDs(rights)
	if err != nil {
		return err
	}
	if response.Status != "released_after_clear" {
		return linuxOwnerHelperV2ResponseError(response)
	}
	return nil
}

func (client *LinuxOwnerHelperV2Client) Close() error {
	if client == nil {
		return nil
	}
	client.mu.Lock()
	defer client.mu.Unlock()
	if client.closed {
		return nil
	}
	client.closed = true
	if client.connection == nil {
		return nil
	}
	err := client.connection.Close()
	client.connection = nil
	return err
}
