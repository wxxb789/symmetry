//go:build linux && amd64

package protocol

import (
	"context"
	"errors"
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// Bounded release sub-step vocabulary for the helper's unresolved-response
// detail; keep it closed, that field is redacted.
const (
	ReleaseSubStepGateAuthorize  = "gate_authorize"
	ReleaseSubStepCloneBootstrap = "clone_bootstrap"
	ReleaseSubStepCloneCheckout  = "clone_checkout"
	ReleaseSubStepNativeImage    = "native_image"
	ReleaseSubStepNativeExec     = "native_exec"
	ReleaseSubStepRegister       = "register"
)

// Bounded release arm vocabulary: one code per failure site, so the helper's
// unresolved-response detail can name the failing arm instead of the error text.
const (
	ReleaseArmGateMissingIdentity = "missing_gate_identity"
	ReleaseArmGateAuthorize       = "anchor_authorize"
	ReleaseArmGateIdentity        = "gate_identity"

	ReleaseArmBootstrapInstalled = "installed_bootstrap"
	ReleaseArmBootstrapAttempt   = "bootstrap_attempt"
	ReleaseArmBootstrapImage     = "bootstrap_image"
	ReleaseArmBootstrapProcess   = "bootstrap_process"
	ReleaseArmLeafMembership     = "leaf_membership"

	ReleaseArmCheckoutReceipt         = "checkout_receipt"
	ReleaseArmCheckoutReceiptMismatch = "checkout_receipt_mismatch"
	ReleaseArmCheckoutCallback        = "checkout_callback"
	ReleaseArmCheckoutAckEncode       = "checkout_ack_encode"
	ReleaseArmCheckoutAckSend         = "checkout_ack_send"

	ReleaseArmNativeImagePin    = "image_pin"
	ReleaseArmNativeAwaitResult = "await_result"
	ReleaseArmNativeErrno       = "exec_errno"
	ReleaseArmNativeNoAttempt   = "no_exec_attempt"
	ReleaseArmNativeProcess     = "native_process"
	ReleaseArmNativeReadback    = "exec_readback"
	ReleaseArmNativeCloneProof  = "clone_exec_proof"

	ReleaseArmRegisterProcess = "native_register"
	ReleaseArmRegisterWaiter  = "gate_waiter"
)

// Bounded wait-error classes for the arms that read the exec-status channel.
const (
	ReleaseWaitClassDeadline   = "deadline"
	ReleaseWaitClassPeerClosed = "peer_closed"
	ReleaseWaitClassOther      = "other"
)

// Bounded guest stages of a decoded clone-bootstrap failure frame (the numbers
// come from CloneBootstrapFailureStage in wire.go, sent by the C gate).
const (
	ReleaseGuestStageRequest     = "request"
	ReleaseGuestStageSeed        = "seed"
	ReleaseGuestStageTarget      = "target"
	ReleaseGuestStageGit         = "git"
	ReleaseGuestStageCheckout    = "checkout"
	ReleaseGuestStageNativeImage = "native_image"
	ReleaseGuestStageExec        = "exec"
	// Gate-side pre-clone guard stages (the gate names the exact guard in the
	// same closed numeric vocabulary a clone release binds).
	ReleaseGuestStageGateClose            = "gate_close"
	ReleaseGuestStageGateDrop             = "gate_drop"
	ReleaseGuestStageGateParentDeath      = "gate_parent_death"
	ReleaseGuestStageGateFence            = "gate_fence"
	ReleaseGuestStageGateDropGroups       = "gate_drop_groups"
	ReleaseGuestStageGateDropBoundingSet  = "gate_drop_bounding_set"
	ReleaseGuestStageGateDropCredentials  = "gate_drop_credentials"
	ReleaseGuestStageGateDropCapabilities = "gate_drop_capabilities"
	ReleaseGuestStageGateDropAmbient      = "gate_drop_ambient"
	ReleaseGuestStageGateDropNoNewPrivs   = "gate_drop_no_new_privs"
	ReleaseGuestStageGateDropStatus       = "gate_drop_status"
)

// ReleaseArmShape is the bounded detail shape an arm can carry.
type ReleaseArmShape struct {
	SubStep        string
	WaitClass      bool
	GuestBootstrap bool
	CloneRead      bool
}

// ReleaseSubStepError labels the release sub-step and arm that failed so the
// helper can report a bounded, redacted detail without re-parsing error text.
type ReleaseSubStepError struct {
	SubStep    string
	Arm        string
	WaitClass  string
	ReadClass  string
	GuestStage string
	Errno      int
	Err        error
}

// LookupReleaseArmShape resolves a closed arm code to its sub-step and the
// detail fields the arm can legitimately carry.
func LookupReleaseArmShape(arm string) (ReleaseArmShape, bool) {
	switch arm {
	case ReleaseArmGateMissingIdentity, ReleaseArmGateAuthorize, ReleaseArmGateIdentity:
		return ReleaseArmShape{SubStep: ReleaseSubStepGateAuthorize}, true
	case ReleaseArmBootstrapInstalled, ReleaseArmBootstrapImage, ReleaseArmBootstrapProcess, ReleaseArmLeafMembership:
		return ReleaseArmShape{SubStep: ReleaseSubStepCloneBootstrap}, true
	case ReleaseArmBootstrapAttempt:
		return ReleaseArmShape{SubStep: ReleaseSubStepCloneBootstrap, WaitClass: true, GuestBootstrap: true, CloneRead: true}, true
	case ReleaseArmCheckoutReceipt:
		return ReleaseArmShape{SubStep: ReleaseSubStepCloneCheckout, WaitClass: true, GuestBootstrap: true, CloneRead: true}, true
	case ReleaseArmCheckoutReceiptMismatch, ReleaseArmCheckoutCallback,
		ReleaseArmCheckoutAckEncode, ReleaseArmCheckoutAckSend:
		return ReleaseArmShape{SubStep: ReleaseSubStepCloneCheckout}, true
	case ReleaseArmNativeImagePin:
		return ReleaseArmShape{SubStep: ReleaseSubStepNativeImage}, true
	case ReleaseArmNativeAwaitResult:
		return ReleaseArmShape{SubStep: ReleaseSubStepNativeExec, WaitClass: true}, true
	case ReleaseArmNativeCloneProof:
		return ReleaseArmShape{SubStep: ReleaseSubStepNativeExec, WaitClass: true, GuestBootstrap: true, CloneRead: true}, true
	case ReleaseArmNativeErrno, ReleaseArmNativeNoAttempt, ReleaseArmNativeProcess, ReleaseArmNativeReadback:
		return ReleaseArmShape{SubStep: ReleaseSubStepNativeExec}, true
	case ReleaseArmRegisterProcess, ReleaseArmRegisterWaiter:
		return ReleaseArmShape{SubStep: ReleaseSubStepRegister}, true
	default:
		return ReleaseArmShape{}, false
	}
}

// ReleaseWaitErrorClass reduces a failed exec-status read to its closed class;
// the raw error stays out of the bounded detail.
func ReleaseWaitErrorClass(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded):
		return ReleaseWaitClassDeadline
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF),
		errors.Is(err, unix.ENOTCONN), errors.Is(err, unix.EPIPE), errors.Is(err, unix.ECONNRESET):
		return ReleaseWaitClassPeerClosed
	default:
		return ReleaseWaitClassOther
	}
}

// ReleaseGuestStageName maps a decoded guest clone-bootstrap failure to its
// closed stage name.
func ReleaseGuestStageName(stage CloneBootstrapFailureStage) (string, bool) {
	switch stage {
	case CloneFailureRequest:
		return ReleaseGuestStageRequest, true
	case CloneFailureSeed:
		return ReleaseGuestStageSeed, true
	case CloneFailureTarget:
		return ReleaseGuestStageTarget, true
	case CloneFailureGit:
		return ReleaseGuestStageGit, true
	case CloneFailureCheckout:
		return ReleaseGuestStageCheckout, true
	case CloneFailureNativeImage:
		return ReleaseGuestStageNativeImage, true
	case CloneFailureExec:
		return ReleaseGuestStageExec, true
	case CloneFailureGateClose:
		return ReleaseGuestStageGateClose, true
	case CloneFailureGateDrop:
		return ReleaseGuestStageGateDrop, true
	case CloneFailureGateParentDeath:
		return ReleaseGuestStageGateParentDeath, true
	case CloneFailureGateFence:
		return ReleaseGuestStageGateFence, true
	case CloneFailureGateDropGroups:
		return ReleaseGuestStageGateDropGroups, true
	case CloneFailureGateDropBoundingSet:
		return ReleaseGuestStageGateDropBoundingSet, true
	case CloneFailureGateDropCredentials:
		return ReleaseGuestStageGateDropCredentials, true
	case CloneFailureGateDropCapabilities:
		return ReleaseGuestStageGateDropCapabilities, true
	case CloneFailureGateDropAmbient:
		return ReleaseGuestStageGateDropAmbient, true
	case CloneFailureGateDropNoNewPrivs:
		return ReleaseGuestStageGateDropNoNewPrivs, true
	case CloneFailureGateDropStatus:
		return ReleaseGuestStageGateDropStatus, true
	default:
		return "", false
	}
}

// nativeExecProcessSideError labels verifyNativeImage's process-side failures
// (pidfd, exit, identity, credentials, namespace, boot); Error stays verbatim.
type nativeExecProcessSideError struct{ cause error }

func (failure *nativeExecProcessSideError) Error() string { return failure.cause.Error() }

func (failure *nativeExecProcessSideError) Unwrap() error { return failure.cause }

// NativeExecProcessSide wraps a process-side verify failure; Error is verbatim.
func NativeExecProcessSide(err error) error { return &nativeExecProcessSideError{cause: err} }

// NativeExecVerifyArm names the bounded arm of a verifyNativeImage failure.
func NativeExecVerifyArm(err error) string {
	var processSide *nativeExecProcessSideError
	if errors.As(err, &processSide) {
		return ReleaseArmNativeProcess
	}
	return ReleaseArmNativeReadback
}

// NewReleaseSubStepError bounds one failed release arm and never re-labels an already-labelled
// error; an arm outside the closed table is not shape-classified, and the wire validator refuses it.
func NewReleaseSubStepError(subStep, arm string, errno int, err error) *ReleaseSubStepError {
	var existing *ReleaseSubStepError
	if errors.As(err, &existing) {
		return existing
	}
	failure := &ReleaseSubStepError{SubStep: subStep, Arm: arm, Errno: errno, Err: err}
	shape, ok := LookupReleaseArmShape(arm)
	if !ok {
		return failure
	}
	if shape.WaitClass {
		failure.WaitClass = ReleaseWaitErrorClass(err)
	}
	if shape.CloneRead {
		var readFailure *CloneStatusReadError
		if errors.As(err, &readFailure) {
			failure.ReadClass = readFailure.Class
			if failure.Errno == 0 && readFailure.Errno > 0 {
				failure.Errno = readFailure.Errno
			}
		}
	}
	if shape.GuestBootstrap {
		var guest *CloneBootstrapFailureError
		if errors.As(err, &guest) {
			if stage, found := ReleaseGuestStageName(guest.Stage); found {
				failure.GuestStage = stage
				if failure.Errno == 0 {
					failure.Errno = int(guest.Errno)
				}
			}
		}
	}
	return failure
}

func (failure *ReleaseSubStepError) Error() string {
	if failure == nil || failure.Err == nil {
		return "Linux owner RELEASE sub-step failed"
	}
	return failure.Err.Error()
}

func (failure *ReleaseSubStepError) Unwrap() error {
	if failure == nil {
		return nil
	}
	return failure.Err
}
