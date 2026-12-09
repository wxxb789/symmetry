package collector

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
)

type IngestBatch struct {
	BatchID        string          `json:"batch_id"`
	SessionID      string          `json:"session_id"`
	IncarnationSeq int             `json:"incarnation_seq"`
	Turns          []CollectedTurn `json:"turns"`
}

type EncodedBatch struct {
	BatchID           string
	SessionID         string
	IncarnationSeq    int
	TurnCount         int
	FirstTurnSeq      int
	LastTurnSeq       int
	DecompressedBytes int
	CompressedBytes   int
	Payload           []byte
}

// EncodeIngestBatch splits turns into batches of at most 100 turns, 2 MiB
// decompressed, and 512 KiB gzip. Batch ids are derived from the payload so an
// ACK-loss replay is idempotent.
func EncodeIngestBatch(sessionID string, incarnationSeq int, turns []CollectedTurn) ([]EncodedBatch, error) {
	if sessionID == "" {
		return nil, fmt.Errorf("%w: missing session id", ErrInvalidBatch)
	}
	if incarnationSeq < 1 {
		return nil, fmt.Errorf("%w: invalid incarnation", ErrInvalidBatch)
	}
	var batches []EncodedBatch
	for start := 0; start < len(turns); start += MaxTurnsPerBatch {
		end := start + MaxTurnsPerBatch
		if end > len(turns) {
			end = len(turns)
		}
		encoded, err := encodeChunk(sessionID, incarnationSeq, turns[start:end])
		if err != nil {
			return nil, err
		}
		batches = append(batches, encoded...)
	}
	return batches, nil
}

func encodeChunk(sessionID string, incarnationSeq int, turns []CollectedTurn) ([]EncodedBatch, error) {
	payload, batchID, err := marshalBatch(sessionID, incarnationSeq, turns)
	if err != nil {
		return nil, err
	}
	if len(payload) <= MaxBatchDecompressedBytes {
		compressed, err := compressPayload(payload)
		if err != nil {
			return nil, err
		}
		if len(compressed) <= MaxBatchCompressedBytes {
			return []EncodedBatch{{
				BatchID:           batchID,
				SessionID:         sessionID,
				IncarnationSeq:    incarnationSeq,
				TurnCount:         len(turns),
				FirstTurnSeq:      turns[0].TurnSeq,
				LastTurnSeq:       turns[len(turns)-1].TurnSeq,
				DecompressedBytes: len(payload),
				CompressedBytes:   len(compressed),
				Payload:           compressed,
			}}, nil
		}
	}
	if len(turns) <= 1 {
		return nil, ErrTurnExceedsBatchLimits
	}
	middle := len(turns) / 2
	left, err := encodeChunk(sessionID, incarnationSeq, turns[:middle])
	if err != nil {
		return nil, err
	}
	right, err := encodeChunk(sessionID, incarnationSeq, turns[middle:])
	if err != nil {
		return nil, err
	}
	return append(left, right...), nil
}

func marshalBatch(sessionID string, incarnationSeq int, turns []CollectedTurn) ([]byte, string, error) {
	turnBytes, err := json.Marshal(turns)
	if err != nil {
		return nil, "", err
	}
	batchID := computeBatchID(sessionID, incarnationSeq, turnBytes)
	payload, err := json.Marshal(IngestBatch{
		BatchID:        batchID,
		SessionID:      sessionID,
		IncarnationSeq: incarnationSeq,
		Turns:          turns,
	})
	if err != nil {
		return nil, "", err
	}
	return payload, batchID, nil
}

func computeBatchID(sessionID string, incarnationSeq int, turnBytes []byte) string {
	hasher := sha256.New()
	hasher.Write([]byte(sessionID))
	hasher.Write([]byte{0})
	hasher.Write([]byte(strconv.Itoa(incarnationSeq)))
	hasher.Write([]byte{0})
	hasher.Write(turnBytes)
	return hex.EncodeToString(hasher.Sum(nil))
}

func compressPayload(payload []byte) ([]byte, error) {
	var buffer bytes.Buffer
	writer, err := gzip.NewWriterLevel(&buffer, gzip.BestSpeed)
	if err != nil {
		return nil, err
	}
	if _, err := writer.Write(payload); err != nil {
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

// DecodeBoundedIngestBatch enforces the compressed and decompressed ceilings
// before JSON decoding, so a zip bomb cannot allocate past 2 MiB.
func DecodeBoundedIngestBatch(reader io.Reader) (IngestBatch, error) {
	compressed, err := io.ReadAll(io.LimitReader(reader, MaxBatchCompressedBytes+1))
	if err != nil {
		return IngestBatch{}, err
	}
	if len(compressed) > MaxBatchCompressedBytes {
		return IngestBatch{}, ErrCompressedBatchTooLarge
	}
	gzipReader, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return IngestBatch{}, fmt.Errorf("%w: %v", ErrInvalidBatch, err)
	}
	defer gzipReader.Close()
	decompressed, err := io.ReadAll(io.LimitReader(gzipReader, MaxBatchDecompressedBytes+1))
	if err != nil {
		return IngestBatch{}, fmt.Errorf("%w: %v", ErrInvalidBatch, err)
	}
	if len(decompressed) > MaxBatchDecompressedBytes {
		return IngestBatch{}, ErrDecompressedBatchTooLarge
	}
	var batch IngestBatch
	if err := json.Unmarshal(decompressed, &batch); err != nil {
		return IngestBatch{}, fmt.Errorf("%w: %v", ErrInvalidBatch, err)
	}
	if err := ValidateIngestBatch(batch); err != nil {
		return IngestBatch{}, err
	}
	return batch, nil
}

// ValidateIngestBatch re-checks the server-aligned batch contract.
func ValidateIngestBatch(batch IngestBatch) error {
	if batch.BatchID == "" || batch.SessionID == "" || batch.IncarnationSeq < 1 {
		return fmt.Errorf("%w: missing identity", ErrInvalidBatch)
	}
	if len(batch.Turns) == 0 {
		return fmt.Errorf("%w: empty batch", ErrInvalidBatch)
	}
	if len(batch.Turns) > MaxTurnsPerBatch {
		return ErrBatchTurnLimit
	}
	turnBytes, err := json.Marshal(batch.Turns)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidBatch, err)
	}
	if computeBatchID(batch.SessionID, batch.IncarnationSeq, turnBytes) != batch.BatchID {
		return ErrBatchIDMismatch
	}
	for _, turn := range batch.Turns {
		if turn.TurnSeq < 1 || turn.IncarnationSeq != batch.IncarnationSeq || turn.SessionID != batch.SessionID {
			return fmt.Errorf("%w: inconsistent turn identity", ErrInvalidBatch)
		}
		if !turn.Role.Valid() {
			return fmt.Errorf("%w: invalid role", ErrInvalidBatch)
		}
		if len(turn.ContentText) > MaxContentTextBytes ||
			len(turn.FilesTouched) > MaxFilesTouched ||
			len(turn.FilesTouchedText) > MaxFilesTouchedTextBytes {
			return fmt.Errorf("%w: field exceeds cap", ErrInvalidBatch)
		}
		if len(turn.StructuredPayload) > MaxStructuredPayloadBytes {
			return fmt.Errorf("%w: structured payload exceeds cap", ErrInvalidBatch)
		}
		if len(turn.StructuredPayload) > 0 && !json.Valid(turn.StructuredPayload) {
			return fmt.Errorf("%w: structured payload is not JSON", ErrInvalidBatch)
		}
		if len(turn.ContentSHA256) != 64 {
			return fmt.Errorf("%w: missing content digest", ErrInvalidBatch)
		}
	}
	return nil
}
