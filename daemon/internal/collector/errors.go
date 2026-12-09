package collector

import "errors"

var (
	ErrEngineConfig              = errors.New("collector: engine requires providers, uploader, and cursor store")
	ErrCompressedBatchTooLarge   = errors.New("collector: compressed batch exceeds 512 KiB")
	ErrDecompressedBatchTooLarge = errors.New("collector: decompressed batch exceeds 2 MiB")
	ErrBatchTurnLimit            = errors.New("collector: batch exceeds 100 turns")
	ErrInvalidBatch              = errors.New("collector: invalid ingest batch")
	ErrBatchIDMismatch           = errors.New("collector: ingest batch id does not match payload")
	ErrSnapshotTooLarge          = errors.New("collector: snapshot source exceeds size limit")
	ErrSnapshotTooManyRows       = errors.New("collector: snapshot source exceeds row ledger limit")
	ErrNotSessionFile            = errors.New("collector: source is not a supported native session file")
	ErrTurnExceedsBatchLimits    = errors.New("collector: single turn exceeds batch limits")
)
