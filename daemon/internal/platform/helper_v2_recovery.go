//go:build linux && amd64

package platform

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	linuxgate "github.com/wxxb789/symmetry/daemon/native/linux-gate/protocol"
	"golang.org/x/sys/unix"
)

func quarantineLinuxOwnerAnchorRun(grant LinuxOwnerAnchorGrant, owner linuxgate.OwnerConfig, helper authority.LinuxCgroupProcessIdentity, pidfd *os.File, leaf *LinuxCgroupV2Leaf) *linuxOwnerAnchorRun {
	leafCopy, err := duplicateLinuxOwnerAnchorLeaf(leaf)
	if err != nil {
		return nil
	}
	var pidfdCopy *os.File
	if pidfd != nil {
		fd, duplicateErr := unix.FcntlInt(pidfd.Fd(), unix.F_DUPFD_CLOEXEC, 0)
		if duplicateErr != nil {
			_ = leafCopy.Close()
			return nil
		}
		pidfdCopy = os.NewFile(uintptr(fd), "symmetry-owner-quarantined-helper-pidfd")
		if pidfdCopy == nil {
			_ = unix.Close(fd)
			_ = leafCopy.Close()
			return nil
		}
	}
	return &linuxOwnerAnchorRun{
		grant: grant, owner: owner, helper: helper, helperPIDFD: pidfdCopy, leaf: leafCopy,
		children: make(map[int]linuxOwnerAnchorTrackedProcess), reaped: make(map[int]LinuxOwnerAnchorReapEvidence),
	}
}

func (helper *linuxOwnerHelperV2) beginFinalization(request linuxOwnerHelperV2Request) (*linuxOwnerHelperV2Finalization, bool, bool, error) {
	if helper == nil {
		return nil, false, false, errors.New("Linux owner helper finalizer is unavailable")
	}
	if request.Operation != "release-run" || request.Helper != nil || request.Launcher != nil || request.Gate != nil ||
		request.LauncherExit != nil || request.Sequence != 0 || request.LeaseNanos != 0 || request.Accepted ||
		request.Command != nil || request.CheckoutReceipt != nil || request.Receipt != nil || request.PreGateReceipt != nil {
		return nil, false, false, errors.New("Linux owner helper finalization request carries unexpected fields")
	}
	var record linuxOwnerHelperV2Finalization
	switch {
	case request.AbortProof != nil && request.ReleaseProof == nil && request.PreGateReleaseProof == nil:
		if request.AbortProof.Validate() != nil {
			return nil, false, false, errors.New("Linux owner helper abort finalization proof is invalid")
		}
		record.kind = "abort"
		proof := request.AbortProof.Clone()
		record.abortProof = &proof
	case request.PreGateReleaseProof != nil && request.ReleaseProof == nil && request.AbortProof == nil:
		if request.PreGateReleaseProof.Validate() != nil {
			return nil, false, false, errors.New("Linux owner helper pre-gate finalization proof is invalid")
		}
		record.kind = "pre-gate"
		proof := request.PreGateReleaseProof.Clone()
		record.preGateProof = &proof
	case request.ReleaseProof != nil && request.PreGateReleaseProof == nil && request.AbortProof == nil:
		if request.ReleaseProof.Validate() != nil {
			return nil, false, false, errors.New("Linux owner helper normal finalization proof is invalid")
		}
		record.kind = "normal"
		proof := request.ReleaseProof.Clone()
		record.releaseProof = &proof
	default:
		return nil, false, false, errors.New("Linux owner helper finalization requires exactly one durable proof")
	}
	helper.stateMu.Lock()
	defer helper.stateMu.Unlock()
	if helper.finalized {
		if helper.finalization != nil && helper.finalization.matches(request) && helper.finalization.err == nil {
			return helper.finalization, false, true, nil
		}
		return nil, false, false, errors.New("Linux owner helper was finalized with a different proof")
	}
	if helper.finalizing {
		if helper.finalization == nil || !helper.finalization.matches(request) {
			return nil, false, false, errors.New("Linux owner helper is finalizing a different proof")
		}
		return helper.finalization, false, false, nil
	}
	record.done = make(chan struct{})
	helper.finalization = &record
	helper.finalizing = true
	return helper.finalization, true, false, nil
}

func (helper *linuxOwnerHelperV2) finishFinalization(record *linuxOwnerHelperV2Finalization, err error, retryable bool) {
	if helper == nil || record == nil {
		return
	}
	helper.stateMu.Lock()
	if helper.finalization != record || record.completed {
		helper.stateMu.Unlock()
		return
	}
	record.err = err
	record.completed = true
	takeover := false
	if err == nil {
		helper.finalized = true
		helper.finalizing = false
	} else if retryable {
		helper.finalization = nil
		helper.finalizing = false
		takeover = helper.ownerLost
	} else {
		takeover = helper.ownerLost
	}
	close(record.done)
	helper.stateMu.Unlock()
	if takeover {
		helper.requestAnchorTakeover()
	}
}

func waitLinuxOwnerHelperV2Finalization(record *linuxOwnerHelperV2Finalization) error {
	if record == nil || record.done == nil {
		return errors.New("Linux owner helper finalization wait is incomplete")
	}
	timer := time.NewTimer(linuxOwnerHelperV2Timeout)
	defer timer.Stop()
	select {
	case <-record.done:
		return record.err
	case <-timer.C:
		return errors.New("Linux owner helper finalization remained in progress")
	}
}

func (helper *linuxOwnerHelperV2) watchOwnerPipe(ctx context.Context) {
	fd := int(helper.ownerPipe.Fd())
	for ctx.Err() == nil {
		poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN | unix.POLLHUP | unix.POLLERR}}
		_, err := unix.Poll(poll, int(linuxOwnerHelperV2PollInterval/time.Millisecond))
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			if stopErr := helper.markOwnerLost(); stopErr != nil {
				helper.requestAnchorTakeover()
			}
			return
		}
		if poll[0].Revents&(unix.POLLIN|unix.POLLHUP|unix.POLLERR|unix.POLLNVAL) == 0 {
			continue
		}
		var byteValue [1]byte
		n, readErr := unix.Read(fd, byteValue[:])
		if readErr == nil && n == 0 || readErr != nil && !errors.Is(readErr, unix.EINTR) && !errors.Is(readErr, unix.EAGAIN) {
			if stopErr := helper.markOwnerLost(); stopErr != nil {
				helper.requestAnchorTakeover()
			}
			return
		}
		if n != 0 {
			if stopErr := helper.markOwnerLost(); stopErr != nil {
				helper.requestAnchorTakeover()
			}
			return
		}
	}
}

func (helper *linuxOwnerHelperV2) watchLease(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-helper.lease.wake:
			if stopErr := helper.markOwnerLost(); stopErr != nil {
				helper.requestAnchorTakeover()
			}
		}
	}
}

func (helper *linuxOwnerHelperV2) markOwnerLost() error {
	if helper == nil {
		return nil
	}
	helper.stateMu.Lock()
	if helper.finalized || helper.ownerLost {
		helper.stateMu.Unlock()
		return nil
	}
	helper.ownerLost = true
	finalizing := helper.finalizing
	takeover := finalizing && helper.finalization != nil && helper.finalization.completed && helper.finalization.err != nil
	if !finalizing {
		if helper.prepareCancel != nil {
			helper.prepareCancel()
		}
		if helper.releaseCancel != nil {
			helper.releaseCancel()
		}
		if helper.prepared != nil && !helper.released {
			_ = helper.prepared.Abort()
		}
	}
	connections := make([]*net.UnixConn, 0, len(helper.activeConns))
	for connection := range helper.activeConns {
		connections = append(connections, connection)
	}
	helper.stateMu.Unlock()
	helper.lease.stop()
	for _, connection := range connections {
		_ = connection.Close()
	}
	if finalizing {
		if takeover {
			helper.requestAnchorTakeover()
		}
		return nil
	}
	stopContext, cancel := context.WithTimeout(context.Background(), linuxOwnerHelperV2StopTimeout)
	_, err := helper.stopOwned(stopContext)
	cancel()
	return err
}

func (helper *linuxOwnerHelperV2) requestAnchorTakeover() {
	if helper == nil {
		return
	}
	helper.stateMu.Lock()
	if helper.anchorTakeoverRequested {
		helper.stateMu.Unlock()
		return
	}
	helper.anchorTakeoverRequested = true
	connections := make([]*net.UnixConn, 0, len(helper.activeConns))
	for connection := range helper.activeConns {
		connections = append(connections, connection)
	}
	listener := helper.listener
	helper.stateMu.Unlock()
	if listener != nil {
		_ = listener.Close()
	}
	for _, connection := range connections {
		_ = connection.Close()
	}
	// An unresolved helper cannot keep detached B alive by staying resident;
	// its anchor owns the independent pidfd watcher and pinned-leaf fallback.
	if err := syscall.Kill(os.Getpid(), syscall.SIGKILL); err != nil {
		os.Exit(1)
	}
}

func (helper *linuxOwnerHelperV2) isFinalized() bool {
	helper.stateMu.Lock()
	defer helper.stateMu.Unlock()
	return helper.finalized
}

func (helper *linuxOwnerHelperV2) isWitnessExitRequested() bool {
	if helper == nil {
		return false
	}
	helper.stateMu.Lock()
	defer helper.stateMu.Unlock()
	return helper.witnessExitRequested
}

func (helper *linuxOwnerHelperV2) witnessExitError() error {
	if helper == nil {
		return errLinuxOwnerHelperV2WitnessExit
	}
	helper.stateMu.Lock()
	defer helper.stateMu.Unlock()
	return errors.Join(errLinuxOwnerHelperV2WitnessExit, helper.witnessExitCause)
}

func verifyLinuxCloneReuseTarget(grant authority.LinuxCloneReuseGrant, owner linuxgate.OwnerConfig) error {
	if err := grant.Validate(); err != nil {
		return err
	}
	target := grant.SourceCheckout.Target
	if !filepath.IsAbs(target) || filepath.Clean(target) != target {
		return errors.New("Linux clone reuse target is not canonical")
	}
	info, err := os.Lstat(target)
	if err != nil {
		return fmt.Errorf("stat Linux clone reuse target: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("Linux clone reuse target is not a real directory")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || uint64(stat.Dev) != grant.SourceCheckout.TargetDevice ||
		uint64(stat.Ino) != grant.SourceCheckout.TargetInode ||
		stat.Uid != uint32(owner.BUID) || stat.Gid != uint32(owner.BGID) {
		return errors.New("Linux clone reuse target identity differs from its receipt or B owner")
	}
	return nil
}

func (helper *linuxOwnerHelperV2) waitForWitnessSelectorUnlink() error {
	if helper == nil {
		return errors.New("Linux owner helper witness selector wait is incomplete")
	}
	helper.stateMu.Lock()
	valid := helper.witnessActionObserved && helper.witnessAction == linuxOwnerHelperV2WitnessCrashAfterRelease &&
		helper.witnessRunKey == helper.grant.RunKey && helper.witnessHoldForReleaseFile && helper.released
	helper.stateMu.Unlock()
	if !valid {
		return errors.New("Linux owner helper witness selector wait lacks the exact successful RELEASE action")
	}
	directoryFD, err := openLinuxOwnerHelperWitnessSelectorDirectory()
	if err != nil {
		return fmt.Errorf("open pinned root witness selector directory: %w", err)
	}
	defer unix.Close(directoryFD)
	timer := time.NewTimer(linuxOwnerHelperV2Timeout)
	defer timer.Stop()
	ticker := time.NewTicker(linuxOwnerHelperV2PollInterval)
	defer ticker.Stop()
	selectorName := filepath.Base(linuxOwnerAnchorWitnessConfigPath)
	for {
		var selectorStat unix.Stat_t
		err := unix.Fstatat(directoryFD, selectorName, &selectorStat, unix.AT_SYMLINK_NOFOLLOW)
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("inspect pinned root witness selector without following links: %w", err)
		}
		helper.stateMu.Lock()
		ownerLost := helper.ownerLost
		helper.stateMu.Unlock()
		if ownerLost {
			return ErrLinuxOwnerHelperV2OwnerLost
		}
		if _, _, leaseLive := helper.lease.releaseGuard(); !leaseLive {
			return ErrLinuxOwnerHelperV2LeaseUnarmed
		}
		select {
		case <-ticker.C:
		case <-timer.C:
			return errors.New("root did not unlink the selected Linux owner witness selector before the bounded wait expired")
		}
	}
}

func openLinuxOwnerHelperWitnessSelectorDirectory() (int, error) {
	rootFD, err := unix.Open("/", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return -1, fmt.Errorf("open filesystem root: %w", err)
	}
	defer unix.Close(rootFD)
	var rootStat unix.Stat_t
	if err := unix.Fstat(rootFD, &rootStat); err != nil || rootStat.Uid != 0 || rootStat.Mode&unix.S_IFMT != unix.S_IFDIR || rootStat.Mode&0022 != 0 {
		return -1, fmt.Errorf("verify filesystem root ownership and mode: %w", errOr(err, errors.New("root is not root-owned and non-writable by group/world")))
	}
	etcFD, err := unix.Openat2(rootFD, "etc", &unix.OpenHow{
		Flags:   uint64(unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC),
		Resolve: uint64(unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS),
	})
	if err != nil {
		return -1, fmt.Errorf("open root-controlled /etc directory: %w", err)
	}
	defer unix.Close(etcFD)
	var etcStat unix.Stat_t
	if err := unix.Fstat(etcFD, &etcStat); err != nil || etcStat.Uid != 0 || etcStat.Mode&unix.S_IFMT != unix.S_IFDIR || etcStat.Mode&0022 != 0 {
		return -1, fmt.Errorf("verify /etc ownership and mode: %w", errOr(err, errors.New("/etc is not root-owned and non-writable by group/world")))
	}
	directoryFD, err := unix.Openat2(etcFD, "symmetry", &unix.OpenHow{
		Flags:   uint64(unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC),
		Resolve: uint64(unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS | unix.RESOLVE_NO_MAGICLINKS),
	})
	if err != nil {
		return -1, fmt.Errorf("open root-controlled /etc/symmetry directory: %w", err)
	}
	var directoryStat unix.Stat_t
	if err := unix.Fstat(directoryFD, &directoryStat); err != nil || directoryStat.Uid != 0 ||
		directoryStat.Mode&unix.S_IFMT != unix.S_IFDIR || directoryStat.Mode&0022 != 0 {
		_ = unix.Close(directoryFD)
		return -1, fmt.Errorf("verify /etc/symmetry ownership and mode: %w", errOr(err, errors.New("directory is not root-owned and non-writable by group/world")))
	}
	return directoryFD, nil
}

func (helper *linuxOwnerHelperV2) exitAtWitnessAction(cause error) error {
	if helper == nil {
		return errors.Join(errLinuxOwnerHelperV2WitnessExit, cause)
	}
	helper.stateMu.Lock()
	valid := helper.witnessActionObserved && helper.witnessAction == linuxOwnerHelperV2WitnessCrashAfterRelease &&
		helper.witnessRunKey == helper.grant.RunKey && helper.released
	if valid {
		helper.witnessExitRequested = true
		helper.witnessExitCause = cause
	}
	helper.stateMu.Unlock()
	if !valid {
		return errors.Join(cause, errors.New("Linux owner helper witness exit lacks the exact observed action"))
	}
	if helper.listener == nil {
		helper.stateMu.Lock()
		helper.witnessExitCause = errors.Join(helper.witnessExitCause, errors.New("Linux owner helper witness exit has no control listener"))
		helper.stateMu.Unlock()
		return helper.witnessExitError()
	}
	if err := helper.listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
		helper.stateMu.Lock()
		helper.witnessExitCause = errors.Join(helper.witnessExitCause, fmt.Errorf("close helper listener at witness exit: %w", err))
		helper.stateMu.Unlock()
		helper.requestAnchorTakeover()
		return helper.witnessExitError()
	}
	return helper.witnessExitError()
}

func (helper *linuxOwnerHelperV2) relayCheckoutReady(
	ctx context.Context,
	connection *net.UnixConn,
	initial linuxOwnerHelperV2Request,
	cloneGrant authority.LinuxCloneGrant,
	receipt authority.LinuxCloneCheckoutReceipt,
) error {
	if helper == nil || ctx == nil || connection == nil || !linuxOwnerHelperV2CheckoutReceiptMatches(receipt, cloneGrant) {
		return errors.New("Linux owner helper checkout-ready relay is incomplete")
	}
	deadline := time.Now().Add(linuxOwnerHelperV2Timeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	if err := connection.SetDeadline(deadline); err != nil {
		return fmt.Errorf("set checkout-ready callback deadline: %w", err)
	}
	response := helper.baseResponse("checkout-ready", "ready")
	copyReceipt := receipt.Clone()
	response.CheckoutReceipt = &copyReceipt
	helper.stateMu.Lock()
	response.OwnerLost = helper.ownerLost
	response.CommitAcknowledged = helper.commitAcknowledged
	response.ReleaseAttempted = helper.releaseAttempted
	response.Released = helper.released
	helper.stateMu.Unlock()
	if err := writeLinuxOwnerHelperV2Response(connection, response); err != nil {
		return fmt.Errorf("send exact B checkout receipt to durable owner: %w", err)
	}
	request, rights, err := readLinuxOwnerHelperV2Request(connection)
	closeLinuxOwnerAnchorFDs(rights)
	if err != nil {
		return fmt.Errorf("read checkout-ready acknowledgement: %w", err)
	}
	peer, err := linuxOwnerHelperPeerFromConn(connection, helper.owner)
	if err != nil || peer.PID != initial.ClientPID || peer.Identity != initial.ClientIdentity ||
		!helper.requestMatchesPeer(request, peer) || request.Operation != "checkout-ready-ack" || len(rights) != 0 ||
		!request.Accepted || request.CheckoutReceipt == nil || !request.CheckoutReceipt.Equal(receipt) ||
		request.Helper != nil || request.Launcher != nil || request.Gate != nil || request.LauncherExit != nil ||
		request.Sequence != 0 || request.LeaseNanos != 0 || request.Command != nil || request.Receipt != nil ||
		request.PreGateReceipt != nil || request.ReleaseProof != nil || request.PreGateReleaseProof != nil || request.AbortProof != nil {
		return errors.Join(errors.New("checkout-ready acknowledgement is absent, rejected, or mismatched"), err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	helper.stateMu.Lock()
	ownerLost := helper.ownerLost || helper.stopRequested || helper.stopAttempted
	_, _, leaseLive := helper.lease.releaseGuard()
	helper.stateMu.Unlock()
	if ownerLost || !leaseLive {
		return errors.New("owner loss or lease expiry fenced the clone checkout acknowledgement")
	}
	return nil
}
