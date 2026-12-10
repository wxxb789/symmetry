package collector

import (
	"errors"
	"fmt"
)

var (
	ErrEngineConfig              = errors.New("collector: engine requires providers, authority, scrubber, uploader, and cursor store")
	ErrAuthorityConfig           = errors.New("collector: authority requires a slug and origin url per repository")
	ErrScrubberRequired          = errors.New("collector: a scrubber is required before any upload")
	ErrCompressedBatchTooLarge   = errors.New("collector: compressed batch exceeds 512 KiB")
	ErrDecompressedBatchTooLarge = errors.New("collector: decompressed batch exceeds 2 MiB")
	ErrBatchTurnLimit            = errors.New("collector: batch exceeds 100 turns")
	ErrInvalidBatch              = errors.New("collector: invalid ingest batch")
	ErrBatchIDMismatch           = errors.New("collector: ingest batch id does not match payload")
	ErrTurnExceedsBatchLimits    = errors.New("collector: single turn exceeds batch limits")
	ErrRecordExceedsBatchLimits  = errors.New("collector: single native record exceeds batch limits")
	ErrCursorConflict            = errors.New("collector: cursor revision conflict")
	ErrOutboxStagePending        = errors.New("collector: outbox stage already pending for source")
	ErrOutboxStageMismatch       = errors.New("collector: outbox stage id mismatch")
	ErrSourceIdentityTooLarge    = errors.New("collector: source identity exceeds envelope cap")
	ErrSourceNotRegular          = errors.New("collector: source is not a regular file")
	ErrMalformedRecord           = errors.New("collector: malformed or oversized record")
	ErrUnsupportedRecord         = errors.New("collector: record has no supported semantics")
	ErrSourceChangedDuringRead   = errors.New("collector: source rewrote during read")
	ErrInvalidReceipt            = errors.New("collector: unverified switch receipt")
	ErrSnapshotBudgetExceeded    = errors.New("collector: snapshot exceeds row ledger budget")
	ErrSourceIdentityMismatch    = errors.New("collector: source file identity or header changed since discovery")
	ErrTerminalReject            = errors.New("collector: terminal record-specific upload rejection")
	ErrUploadOutcomeUncertain    = errors.New("collector: upload transport outcome uncertain; remote acceptance unknown")
)

// PermanentRejectError marks a definitive, non-retryable, record-specific
// upload rejection (for example HTTP 413/422 on an unrepresentable single-line
// batch). Wrapping or returning PermanentRejectError allows Engine to retire
// the rejected stage and advance past the failed record's complete-record
// cursor without breaking byte-identical replay for transient/ACK-uncertain
// delivery errors.
type PermanentRejectError struct {
	Reason string
	Err    error
}

func (e *PermanentRejectError) Error() string {
	switch {
	case e == nil:
		return ErrTerminalReject.Error()
	case e.Reason != "" && e.Err != nil:
		return fmt.Sprintf("%s: %s: %v", ErrTerminalReject.Error(), e.Reason, e.Err)
	case e.Reason != "":
		return fmt.Sprintf("%s: %s", ErrTerminalReject.Error(), e.Reason)
	case e.Err != nil:
		return fmt.Sprintf("%s: %v", ErrTerminalReject.Error(), e.Err)
	default:
		return ErrTerminalReject.Error()
	}
}

func (e *PermanentRejectError) Unwrap() error {
	if e != nil && e.Err != nil {
		return e.Err
	}
	return ErrTerminalReject
}

func (e *PermanentRejectError) Is(target error) bool {
	return target == ErrTerminalReject
}

// IsTerminalReject reports whether err represents a definitive record-specific
// upload rejection (as opposed to a transient network or ACK-uncertain error).
func IsTerminalReject(err error) bool {
	var perm *PermanentRejectError
	return errors.Is(err, ErrTerminalReject) || errors.As(err, &perm)
}
