package collector

import "errors"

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
)
