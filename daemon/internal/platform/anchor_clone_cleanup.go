//go:build linux && amd64

package platform

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/authority"
	"golang.org/x/sys/unix"
)

func (anchor *linuxOwnerAnchor) waitForCloneCleanupWorkers() error {
	if anchor == nil {
		return nil
	}
	deadline := time.Now().Add(linuxOwnerAnchorCleanupTimeout)
	timedOut := false
	for anchor.cloneCleanupWorkers.Load() != 0 {
		if !timedOut && !time.Now().Before(deadline) {
			timedOut = true
		}
		// Keep the State reader pinned until every worker exits. Its own
		// context and the owner unit's bounded stop timeout bound this wait.
		timer := time.NewTimer(linuxOwnerAnchorWaitPoll)
		<-timer.C
	}
	if timedOut {
		return context.DeadlineExceeded
	}
	return nil
}

// runCloneCleanupAfterStateReadback runs only after the socket request, pinned descriptor, exact
// intent and prior proof pass anchor-side checks; State stays authoritative for Begin/receipt facts.
func (anchor *linuxOwnerAnchor) runCloneCleanupAfterStateReadback(
	ctx context.Context,
	request linuxOwnerAnchorRequest,
	rootFD, targetFD int,
	cloneGrant authority.LinuxCloneGrant,
	cleanup authority.LinuxCloneCleanupIntent,
	priorRemoval *authority.LinuxCloneTargetRemovalProof,
) (authority.LinuxCloneTargetRemovalProof, error) {
	if anchor == nil || ctx == nil || ctx.Err() != nil || request.Operation != linuxOwnerAnchorOperationCloneCleanup ||
		request.Cleanup == nil || request.CloneGrant == nil || request.RunKey != (LinuxOwnerAnchorRunKey{RunID: cleanup.Intent.RunID, Generation: cleanup.Intent.Generation}) ||
		request.FenceDigest != cleanup.FenceDigest || !request.Cleanup.Equal(cleanup) || !request.CloneGrant.Equal(cloneGrant) {
		return authority.LinuxCloneTargetRemovalProof{}, errors.New("Linux owner anchor clone cleanup worker is not bound to its exact request")
	}
	if rootFD < 0 || targetFD < -1 || request.TargetFDPresent != (targetFD >= 0) ||
		(request.TargetFDPresent && priorRemoval != nil) || (!request.TargetFDPresent && priorRemoval == nil) ||
		(request.PriorRemovalProof == nil) != (priorRemoval == nil) ||
		request.PriorRemovalProof != nil && !request.PriorRemovalProof.Equal(*priorRemoval) {
		return authority.LinuxCloneTargetRemovalProof{}, errors.New("Linux owner anchor clone cleanup descriptors differ from the exact prior-removal request")
	}
	if anchor.cleanupVerifier == nil {
		return authority.LinuxCloneTargetRemovalProof{}, errLinuxOwnerAnchorCleanupAuthority
	}
	if err := anchor.cleanupVerifier.Verify(
		request.RunKey.RunID, request.RunKey.Generation, cloneGrant, cleanup, priorRemoval, request.TargetFDPresent,
	); err != nil {
		return authority.LinuxCloneTargetRemovalProof{}, errors.Join(errLinuxOwnerAnchorCleanupAuthority, err)
	}
	if err := ctx.Err(); err != nil {
		return authority.LinuxCloneTargetRemovalProof{}, fmt.Errorf("State cleanup readback outlasted its bounded anchor request: %w", err)
	}
	if anchor.cloneCleanupWorker == nil {
		return authority.LinuxCloneTargetRemovalProof{}, errors.New("Linux owner anchor clone cleanup worker is unavailable")
	}
	return anchor.cloneCleanupWorker(ctx, rootFD, targetFD, cloneGrant, cleanup, priorRemoval)
}

func (anchor *linuxOwnerAnchor) serveCloneCleanup(
	connection *net.UnixConn,
	peer linuxOwnerAnchorPeer,
	request linuxOwnerAnchorRequest,
	receivedFDs []int,
) bool {
	if linuxOwnerCgroupPathsOverlap(peer.CgroupPath, anchor.managerPath) {
		return false
	}
	expectedAnchor := authority.LinuxCgroupProcessIdentity{
		PID:      request.Cleanup.NormalReleaseProof.AnchorPID,
		Identity: request.Cleanup.NormalReleaseProof.AnchorIdentity,
	}
	if err := validateLinuxOwnerAnchorCloneCleanup(*request.CloneGrant, *request.Cleanup, anchor.owner.AUID); err != nil ||
		!expectedAnchor.Equal(anchor.identity) || request.Cleanup.NormalReleaseProof.CgroupIdentity == nil ||
		!request.Cleanup.NormalReleaseProof.CgroupIdentity.Parent.Equal(anchor.parent.Identity()) {
		anchor.writeResponse(connection, anchor.baseResponse(request, "request_rejected"))
		return false
	}
	if !request.TargetFDPresent {
		if err := verifyLinuxOwnerAnchorPriorRemoval(receivedFDs[0], *request.Cleanup, request.PriorRemovalProof, anchor.owner); err != nil {
			anchor.writeResponse(connection, anchor.baseResponse(request, "request_rejected"))
			return false
		}
	}
	if err := connection.SetDeadline(time.Now().Add(linuxOwnerAnchorTimeoutFor(request.Operation))); err != nil {
		return false
	}
	if err := verifyLinuxOwnerAnchorManagerMembership(os.Getpid(), anchor.managerPath); err != nil {
		anchor.writeResponse(connection, anchor.baseResponse(request, "request_rejected"))
		return false
	}
	if err := anchor.parent.verifyPinnedParent(); err != nil {
		anchor.writeResponse(connection, anchor.baseResponse(request, "request_rejected"))
		return false
	}
	if anchor.cloneCleanupWorkers.Add(1) > 1 {
		anchor.cloneCleanupWorkers.Add(-1)
		anchor.writeResponse(connection, anchor.baseResponse(request, "cleanup_busy"))
		return false
	}
	rootFile, err := dupLinuxOwnerAnchorFD(receivedFDs[0], "symmetry-owner-anchor-clone-root")
	if err != nil {
		anchor.cloneCleanupWorkers.Add(-1)
		anchor.writeResponse(connection, anchor.baseResponse(request, "cleanup_unproven"))
		return false
	}
	targetFD := -1
	var targetFile *os.File
	if request.TargetFDPresent {
		targetFile, err = dupLinuxOwnerAnchorFD(receivedFDs[1], "symmetry-owner-anchor-clone-target")
		if err != nil {
			_ = rootFile.Close()
			anchor.cloneCleanupWorkers.Add(-1)
			anchor.writeResponse(connection, anchor.baseResponse(request, "cleanup_unproven"))
			return false
		}
		targetFD = int(targetFile.Fd())
	}
	requestCopy := request
	cloneGrant := request.CloneGrant.Clone()
	cleanup := request.Cleanup.Clone()
	var priorRemoval *authority.LinuxCloneTargetRemovalProof
	if request.PriorRemovalProof != nil {
		priorCopy := request.PriorRemovalProof.Clone()
		priorRemoval = &priorCopy
	}
	go func() {
		defer func() {
			if targetFile != nil {
				_ = targetFile.Close()
			}
			_ = rootFile.Close()
			anchor.cloneCleanupWorkers.Add(-1)
			_ = connection.Close()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), linuxOwnerAnchorCleanupTimeout)
		proof, err := anchor.runCloneCleanupAfterStateReadback(
			ctx, requestCopy, int(rootFile.Fd()), targetFD, cloneGrant, cleanup, priorRemoval,
		)
		cancel()
		if err != nil || proof.Validate() != nil || !proof.Intent.Equal(cleanup) ||
			priorRemoval == nil && proof.Disposition != authority.LinuxCloneTargetDispositionRemoved ||
			priorRemoval != nil && !proof.Equal(*priorRemoval) {
			status := "clone_cleanup_unproven"
			if errors.Is(err, errLinuxOwnerAnchorCleanupAuthority) {
				status = "cleanup_authority_unproven"
			}
			anchor.writeResponse(connection, anchor.baseResponse(requestCopy, status))
			return
		}
		response := anchor.baseResponse(requestCopy, "clone_removed")
		response.CloneRemoval = &proof
		anchor.writeResponse(connection, response)
	}()
	return true
}

func dupLinuxOwnerAnchorFD(fd int, name string) (*os.File, error) {
	duplicated, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(duplicated), name)
	if file == nil {
		_ = unix.Close(duplicated)
		return nil, errors.New("wrap duplicated Linux owner anchor descriptor")
	}
	return file, nil
}
