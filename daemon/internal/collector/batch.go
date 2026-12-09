package collector

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"
)

// BatchSource is the qualified identity of a batch: harness kind separates two
// harnesses that share a native id, and the binding carries the authority
// decision that allowed the upload.
type BatchSource struct {
	HarnessKind           string    `json:"harness_kind"`
	HarnessVersion        string    `json:"harness_version,omitempty"`
	NativeSessionID       string    `json:"native_session_id"`
	OwnerSessionID        string    `json:"owner_session_id,omitempty"`
	Origin                Origin    `json:"origin"`
	RepositorySlug        string    `json:"repository_slug,omitempty"`
	RunID                 string    `json:"run_id,omitempty"`
	GitBranch             string    `json:"git_branch,omitempty"`
	Title                 string    `json:"title,omitempty"`
	SeedSwitchID          string    `json:"seed_switch_id,omitempty"`
	SeedReceiptSHA256     string    `json:"seed_receipt_sha256,omitempty"`
	SeedSourceSessionID   string    `json:"seed_source_session_id,omitempty"`
	SeedIncarnationSeq    int       `json:"seed_incarnation_seq,omitempty"`
	SeedTargetIncarnation int       `json:"seed_target_incarnation,omitempty"`
	SeedUpToTurnSeq       int       `json:"seed_up_to_turn_seq,omitempty"`
	SeedEntryDigests      []string  `json:"seed_entry_digests,omitempty"`
	StartedAt             time.Time `json:"started_at"`
}

type IngestBatch struct {
	BatchID        string          `json:"batch_id"`
	Source         BatchSource     `json:"source"`
	IncarnationSeq int             `json:"incarnation_seq"`
	Turns          []CollectedTurn `json:"turns"`
}

type EncodedBatch struct {
	BatchID           string `json:"batch_id"`
	IncarnationSeq    int    `json:"incarnation_seq"`
	TurnCount         int    `json:"turn_count"`
	FirstTurnSeq      int    `json:"first_turn_seq"`
	LastTurnSeq       int    `json:"last_turn_seq"`
	DecompressedBytes int    `json:"decompressed_bytes"`
	CompressedBytes   int    `json:"compressed_bytes"`
	Payload           []byte `json:"payload"`
}

// EncodeIngestBatch splits turns into batches of at most 100 turns, 2 MiB
// decompressed, and 512 KiB gzip. Batch ids are derived from the payload so an
// ACK-loss replay is idempotent, and the caller's exact bytes are what is
// staged in the durable outbox.
func EncodeIngestBatch(source BatchSource, incarnationSeq int, turns []CollectedTurn) ([]EncodedBatch, error) {
	if err := validateBatchSource(source); err != nil {
		return nil, err
	}
	if incarnationSeq < 1 {
		return nil, fmt.Errorf("%w: invalid incarnation", ErrInvalidBatch)
	}
	source.StartedAt = normalizeTimestamp(source.StartedAt, time.Unix(0, 0).UTC())
	var batches []EncodedBatch
	for start := 0; start < len(turns); start += MaxTurnsPerBatch {
		end := start + MaxTurnsPerBatch
		if end > len(turns) {
			end = len(turns)
		}
		encoded, err := encodeChunk(source, incarnationSeq, turns[start:end])
		if err != nil {
			return nil, err
		}
		batches = append(batches, encoded...)
	}
	return batches, nil
}

// encodeIngestBatchesAtomic splits turns into batches respecting all wire
// limits (100 turns, 2 MiB decompressed, 512 KiB compressed) while keeping
// turns from the same native source record or snapshot row atomic. If a single
// native record or row produces more drafts than fit in one batch (>100 turns
// or exceeding decompressed/compressed wire caps), fail closed with
// ErrRecordExceedsBatchLimits before staging or sending any batch of it so a
// partial ACK + revocation can never re-emit already-ACKed drafts at new
// turn sequences.
func encodeIngestBatchesAtomic(source BatchSource, incarnationSeq int, turns []CollectedTurn, marks []turnSourceMark) ([]EncodedBatch, error) {
	if err := validateBatchSource(source); err != nil {
		return nil, err
	}
	return encodeIngestBatchesAtomicWithSource(func(int, int) BatchSource { return source }, incarnationSeq, turns, marks)
}

func encodeIngestBatchesAtomicWithSource(sourceFor func(firstIdx, lastIdx int) BatchSource, incarnationSeq int, turns []CollectedTurn, marks []turnSourceMark) ([]EncodedBatch, error) {
	if sourceFor == nil {
		return nil, fmt.Errorf("%w: missing batch source", ErrInvalidBatch)
	}
	if incarnationSeq < 1 {
		return nil, fmt.Errorf("%w: invalid incarnation", ErrInvalidBatch)
	}
	if len(turns) == 0 {
		return nil, nil
	}
	if len(marks) != len(turns) {
		source := sourceFor(0, len(turns)-1)
		return EncodeIngestBatch(source, incarnationSeq, turns)
	}
	groups := groupTurnIndicesByRecord(marks)
	var batches []EncodedBatch
	groupStart := 0
	for groupStart < len(groups) {
		turnStart := groups[groupStart].start
		turnEnd := groups[groupStart].end
		nextGroup := groupStart + 1
		for nextGroup < len(groups) && (groups[nextGroup].end-turnStart) <= MaxTurnsPerBatch {
			turnEnd = groups[nextGroup].end
			nextGroup++
		}
		if turnEnd-turnStart > MaxTurnsPerBatch {
			return nil, fmt.Errorf("%w: %d turns exceed %d-turn batch cap", ErrRecordExceedsBatchLimits, turnEnd-turnStart, MaxTurnsPerBatch)
		}
		encoded, err := encodeChunkAtomic(sourceFor, incarnationSeq, turns[turnStart:turnEnd], groups[groupStart:nextGroup], turnStart, turnStart)
		if err != nil {
			return nil, err
		}
		batches = append(batches, encoded...)
		groupStart = nextGroup
	}
	return batches, nil
}

type recordGroup struct {
	start int
	end   int
}

func groupTurnIndicesByRecord(marks []turnSourceMark) []recordGroup {
	if len(marks) == 0 {
		return nil
	}
	groups := make([]recordGroup, 0, len(marks))
	start := 0
	for i := 1; i < len(marks); i++ {
		if !sameSourceRecord(marks[start], marks[i]) {
			groups = append(groups, recordGroup{start: start, end: i})
			start = i
		}
	}
	groups = append(groups, recordGroup{start: start, end: len(marks)})
	return groups
}

func sameSourceRecord(a, b turnSourceMark) bool {
	if a.deferred || b.deferred {
		return false
	}
	if a.rowKey != "" || b.rowKey != "" {
		return a.rowKey != "" && a.rowKey == b.rowKey
	}
	if a.offsetEnd > 0 || b.offsetEnd > 0 {
		return a.offsetEnd > 0 && a.offsetEnd == b.offsetEnd
	}
	return false
}

func encodeChunkAtomic(sourceFor func(firstIdx, lastIdx int) BatchSource, incarnationSeq int, turns []CollectedTurn, groups []recordGroup, base int, globalOffset int) ([]EncodedBatch, error) {
	source := sourceFor(globalOffset, globalOffset+len(turns)-1)
	if err := validateBatchSource(source); err != nil {
		return nil, err
	}
	source.StartedAt = normalizeTimestamp(source.StartedAt, time.Unix(0, 0).UTC())
	payload, batchID, err := marshalBatch(source, incarnationSeq, turns)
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
	if len(groups) <= 1 {
		if len(turns) <= 1 {
			return nil, ErrTurnExceedsBatchLimits
		}
		return nil, fmt.Errorf("%w: %d turns exceed batch payload limits", ErrRecordExceedsBatchLimits, len(turns))
	}
	mid := len(groups) / 2
	splitTurn := groups[mid].start - base
	left, err := encodeChunkAtomic(sourceFor, incarnationSeq, turns[:splitTurn], groups[:mid], base, globalOffset)
	if err != nil {
		return nil, err
	}
	right, err := encodeChunkAtomic(sourceFor, incarnationSeq, turns[splitTurn:], groups[mid:], base+splitTurn, globalOffset+splitTurn)
	if err != nil {
		return nil, err
	}
	return append(left, right...), nil
}

func encodeChunk(source BatchSource, incarnationSeq int, turns []CollectedTurn) ([]EncodedBatch, error) {
	payload, batchID, err := marshalBatch(source, incarnationSeq, turns)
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
	left, err := encodeChunk(source, incarnationSeq, turns[:middle])
	if err != nil {
		return nil, err
	}
	right, err := encodeChunk(source, incarnationSeq, turns[middle:])
	if err != nil {
		return nil, err
	}
	return append(left, right...), nil
}

// marshalBatch serializes the turns once and assembles the envelope around the
// exact turn bytes, so the batch id covers the same bytes that are uploaded.
func marshalBatch(source BatchSource, incarnationSeq int, turns []CollectedTurn) ([]byte, string, error) {
	turnBytes, err := encodeJSON(turns)
	if err != nil {
		return nil, "", err
	}
	sourceBytes, err := encodeJSON(source)
	if err != nil {
		return nil, "", err
	}
	batchID := computeBatchID(sourceBytes, incarnationSeq, turnBytes)
	var out bytes.Buffer
	out.Grow(len(turnBytes) + len(sourceBytes) + 128)
	out.WriteString(`{"batch_id":"`)
	out.WriteString(batchID)
	out.WriteString(`","source":`)
	out.Write(sourceBytes)
	out.WriteString(`,"incarnation_seq":`)
	out.WriteString(strconv.Itoa(incarnationSeq))
	out.WriteString(`,"turns":`)
	out.Write(turnBytes)
	out.WriteString(`}`)
	return out.Bytes(), batchID, nil
}

// encodeJSON is the single canonical encoder shared by the sender and the
// validator. HTML escaping is disabled so a raw payload's wire bytes are its
// compacted bytes, which is what the structured-payload cap measures.
func encodeJSON(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}

func computeBatchID(sourceBytes []byte, incarnationSeq int, turnBytes []byte) string {
	hasher := sha256.New()
	hasher.Write(sourceBytes)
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

// DecodeBoundedIngestBatch enforces both ceilings with preallocated,
// capacity-bounded buffers: at most 512 KiB + 1 of compressed input and 2 MiB
// + 1 of inflated output are ever allocated before JSON decoding.
func DecodeBoundedIngestBatch(reader io.Reader) (IngestBatch, error) {
	compressed, ok, err := readBounded(reader, MaxBatchCompressedBytes)
	if err != nil {
		return IngestBatch{}, err
	}
	if !ok {
		return IngestBatch{}, ErrCompressedBatchTooLarge
	}
	gzipReader, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return IngestBatch{}, fmt.Errorf("%w: %v", ErrInvalidBatch, err)
	}
	defer gzipReader.Close()
	decompressed, ok, err := readBounded(gzipReader, MaxBatchDecompressedBytes)
	if err != nil {
		return IngestBatch{}, fmt.Errorf("%w: %v", ErrInvalidBatch, err)
	}
	if !ok {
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

// readBounded reads at most limit bytes and reports whether the input ended.
func readBounded(reader io.Reader, limit int) ([]byte, bool, error) {
	buffer := make([]byte, limit+1)
	filled := 0
	for filled < len(buffer) {
		read, err := reader.Read(buffer[filled:])
		filled += read
		if errors.Is(err, io.EOF) {
			return buffer[:filled], filled <= limit, nil
		}
		if err != nil {
			return nil, false, err
		}
	}
	return buffer[:filled], false, nil
}

// ValidateIngestBatch re-checks the server-aligned batch contract, including
// recomputing the batch id from the canonical bytes the sender used.
func ValidateIngestBatch(batch IngestBatch) error {
	if batch.BatchID == "" || batch.IncarnationSeq < 1 {
		return fmt.Errorf("%w: missing identity", ErrInvalidBatch)
	}
	if err := validateBatchSource(batch.Source); err != nil {
		return err
	}
	if len(batch.Turns) == 0 {
		return fmt.Errorf("%w: empty batch", ErrInvalidBatch)
	}
	if len(batch.Turns) > MaxTurnsPerBatch {
		return ErrBatchTurnLimit
	}
	turnBytes, err := encodeJSON(batch.Turns)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidBatch, err)
	}
	sourceBytes, err := encodeJSON(batch.Source)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidBatch, err)
	}
	if computeBatchID(sourceBytes, batch.IncarnationSeq, turnBytes) != batch.BatchID {
		return ErrBatchIDMismatch
	}
	for _, turn := range batch.Turns {
		if turn.TurnSeq < 1 || turn.IncarnationSeq != batch.IncarnationSeq ||
			turn.SessionID != batch.Source.NativeSessionID {
			return fmt.Errorf("%w: inconsistent turn identity", ErrInvalidBatch)
		}
		if !turn.Role.Valid() {
			return fmt.Errorf("%w: invalid role", ErrInvalidBatch)
		}
		if len(turn.ContentText) > MaxContentTextBytes ||
			len(turn.FilesTouched) > MaxFilesTouched ||
			len(turn.FilesTouchedText) > MaxFilesTouchedTextBytes ||
			len(turn.ToolName) > MaxToolNameBytes ||
			len(turn.NativeEntryID) > MaxEntryIDBytes ||
			len(turn.ParentEntryID) > MaxEntryIDBytes ||
			len(turn.Model) > MaxModelBytes {
			return fmt.Errorf("%w: field exceeds cap", ErrInvalidBatch)
		}
		if metadataBytes(turn.FilesTouched) > MaxFileMetadataBytes {
			return fmt.Errorf("%w: file metadata exceeds cap", ErrInvalidBatch)
		}
		if wire := encodedPayloadBytes(turn.StructuredPayload); wire > MaxStructuredPayloadBytes {
			return fmt.Errorf("%w: structured payload exceeds cap", ErrInvalidBatch)
		} else if len(turn.StructuredPayload) > 0 && wire < 0 {
			return fmt.Errorf("%w: structured payload is not JSON", ErrInvalidBatch)
		}
		if len(turn.ContentSHA256) != 64 {
			return fmt.Errorf("%w: missing content digest", ErrInvalidBatch)
		}
	}
	return nil
}

func metadataBytes(paths []string) int {
	total := 0
	for _, path := range paths {
		total += len(path) + 1
	}
	return total
}

func validateBatchSource(source BatchSource) error {
	if source.NativeSessionID == "" || source.HarnessKind == "" || !source.Origin.Valid() {
		return fmt.Errorf("%w: missing source identity", ErrInvalidBatch)
	}
	if len(source.HarnessKind) > MaxHarnessKindBytes ||
		len(source.HarnessVersion) > MaxHarnessVersionBytes ||
		len(source.NativeSessionID) > MaxNativeSessionIDBytes ||
		len(source.OwnerSessionID) > MaxNativeSessionIDBytes ||
		len(source.RepositorySlug) > MaxRepositorySlugBytes ||
		len(source.RunID) > MaxRunIDBytes ||
		len(source.GitBranch) > MaxGitBranchBytes ||
		len(source.Title) > MaxTitleBytes ||
		len(source.SeedSwitchID) > MaxSwitchIDBytes ||
		len(source.SeedSourceSessionID) > MaxNativeSessionIDBytes {
		return fmt.Errorf("%w: source envelope exceeds cap", ErrInvalidBatch)
	}
	if source.SeedReceiptSHA256 != "" && !isHexSHA256(source.SeedReceiptSHA256) {
		return fmt.Errorf("%w: invalid seed_receipt_sha256", ErrInvalidBatch)
	}
	if len(source.SeedEntryDigests) > MaxSeedEntryDigests {
		return fmt.Errorf("%w: seed_entry_digests exceeds cap", ErrInvalidBatch)
	}
	for _, digest := range source.SeedEntryDigests {
		if !isHexSHA256(digest) {
			return fmt.Errorf("%w: invalid seed entry digest", ErrInvalidBatch)
		}
	}
	if source.SeedTargetIncarnation < 0 {
		return fmt.Errorf("%w: invalid seed_target_incarnation", ErrInvalidBatch)
	}
	if !source.StartedAt.IsZero() && !isMarshalableTime(source.StartedAt) {
		return fmt.Errorf("%w: invalid started_at timestamp", ErrInvalidBatch)
	}
	return nil
}
