package collector

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

// BatchSource is the qualified identity of a batch: harness kind separates two
// harnesses that share a native id, and the binding carries the authority
// decision that allowed the upload.
type BatchSource struct {
	InstanceID            string    `json:"instance_id,omitempty"`
	HarnessKind           string    `json:"harness_kind"`
	HarnessVersion        string    `json:"harness_version,omitempty"`
	NativeSessionID       string    `json:"native_session_id"`
	OwnerSessionID        string    `json:"owner_session_id,omitempty"`
	Origin                Origin    `json:"origin"`
	RepositorySlug        string    `json:"repository_slug,omitempty"`
	RunID                 string    `json:"run_id,omitempty"`
	GitBranch             string    `json:"git_branch,omitempty"`
	HeadOID               string    `json:"head_oid,omitempty"`
	Title                 string    `json:"title,omitempty"`
	SeedSwitchID          string    `json:"seed_switch_id,omitempty"`
	SeedReceiptSHA256     string    `json:"seed_receipt_sha256,omitempty"`
	SeedSourceSessionID   string    `json:"seed_source_session_id,omitempty"`
	SeedSourceHarnessKind string    `json:"seed_source_harness_kind,omitempty"`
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

// IsValidWireHarnessKind reports whether kind is in the contract HarnessKind enum.
func IsValidWireHarnessKind(kind string) bool {
	switch kind {
	case "claude_code", "codex", "omp", "pi", "omo", "opencode", "dsh", "antigravity", "copilot":
		return true
	default:
		return false
	}
}

func isLowerUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := range 36 {
		c := s[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
				return false
			}
		}
	}
	return true
}

func isLowerHexOID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// formatV2Timestamp formats ts strictly matching the schema regex
// ^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}([.][0-9]{1,6})?Z$.
func formatV2Timestamp(ts time.Time) string {
	t := normalizeTimestamp(ts, time.Unix(0, 0).UTC()).UTC()
	micro := t.Nanosecond() / 1000
	if micro == 0 {
		return t.Format("2006-01-02T15:04:05Z")
	}
	frac := fmt.Sprintf("%06d", micro)
	frac = strings.TrimRight(frac, "0")
	return t.Format("2006-01-02T15:04:05") + "." + frac + "Z"
}

func parseV2Timestamp(raw string) (time.Time, error) {
	if len(raw) < 20 || raw[len(raw)-1] != 'Z' {
		return time.Time{}, fmt.Errorf("%w: invalid timestamp %q", ErrInvalidBatch, raw)
	}
	if dot := strings.IndexByte(raw, '.'); dot >= 0 {
		fracLen := len(raw) - 1 - (dot + 1)
		if fracLen < 1 || fracLen > 6 {
			return time.Time{}, fmt.Errorf("%w: timestamp fractional precision out of bounds %q", ErrInvalidBatch, raw)
		}
	}
	parsed, err := time.Parse("2006-01-02T15:04:05.999999Z", raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: invalid timestamp %q", ErrInvalidBatch, raw)
	}
	return parsed.UTC(), nil
}

func wireRunID(runID string) string {
	if isLowerUUID(runID) {
		return runID
	}
	return ""
}

func wireHarnessKind(kind string) string {
	if IsValidWireHarnessKind(kind) {
		return kind
	}
	// Non-production synthetic harness names (e.g. unit-test stubs) default to
	// "dsh" so every encoded wire payload still conforms to the binding enum.
	return "dsh"
}

func wireFilesTouched(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	out := make([]string, 0, min(len(paths), MaxFilesTouched))
	for _, p := range paths {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if len(p) > 512 {
			p = truncateUTF8(p, 512)
		}
		if p == "" {
			continue
		}
		out = append(out, p)
		if len(out) >= MaxFilesTouched {
			break
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// EncodeIngestBatch splits turns into batches of at most 100 turns, 2 MiB
// decompressed, and 512 KiB gzip. Batch ids are derived from the payload so an
// ACK-loss replay is idempotent, and the caller's exact bytes are what is
// staged in the durable outbox.
func EncodeIngestBatch(source BatchSource, incarnationSeq int, turns []CollectedTurn) ([]EncodedBatch, error) {
	if err := validateBatchSource(source); err != nil {
		return nil, err
	}
	if !isSafeWireSeq(incarnationSeq) {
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
// limits (100 turns, 2 MiB decompressed, 512 KiB compressed). Distinct native
// source records are kept on clean batch boundaries whenever they fit in a
// batch; when a single valid native record fans out to > 100 derived turns (or
// exceeds the 2 MiB / 512 KiB wire payload cap), its turns are chunked cleanly
// into consecutive <= 100-turn batches (P2-2) rather than deadlocking the
// source.
func encodeIngestBatchesAtomic(source BatchSource, incarnationSeq int, turns []CollectedTurn, marks []turnSourceMark) ([]EncodedBatch, error) {
	if err := validateBatchSource(source); err != nil {
		return nil, err
	}
	return encodeIngestBatchesAtomicWithSource(func(int, int) (BatchSource, error) { return source, nil }, incarnationSeq, turns, marks)
}

func encodeIngestBatchesAtomicWithSource(sourceFor func(firstIdx, lastIdx int) (BatchSource, error), incarnationSeq int, turns []CollectedTurn, marks []turnSourceMark) ([]EncodedBatch, error) {
	if sourceFor == nil {
		return nil, fmt.Errorf("%w: missing batch source", ErrInvalidBatch)
	}
	if !isSafeWireSeq(incarnationSeq) {
		return nil, fmt.Errorf("%w: invalid incarnation", ErrInvalidBatch)
	}
	if len(turns) == 0 {
		return nil, nil
	}
	if len(marks) != len(turns) {
		source, err := sourceFor(0, len(turns)-1)
		if err != nil {
			return nil, err
		}
		return EncodeIngestBatch(source, incarnationSeq, turns)
	}
	groups := groupTurnIndicesByRecord(marks)
	var batches []EncodedBatch
	groupStart := 0
	for groupStart < len(groups) {
		turnStart := groups[groupStart].start
		turnEnd := groups[groupStart].end
		if turnEnd-turnStart > MaxTurnsPerBatch {
			// P2-2: A single valid native record fanned out to >100 derived
			// turns. Split that single record's derived turns cleanly into
			// consecutive <=100-turn upload batches (still enforcing 2 MiB
			// decompressed and 512 KiB compressed limits per batch).
			for chunkStart := turnStart; chunkStart < turnEnd; chunkStart += MaxTurnsPerBatch {
				chunkEnd := min(chunkStart+MaxTurnsPerBatch, turnEnd)
				encoded, err := encodeTurnSliceBounded(sourceFor, incarnationSeq, turns[chunkStart:chunkEnd], chunkStart)
				if err != nil {
					return nil, err
				}
				batches = append(batches, encoded...)
			}
			groupStart++
			continue
		}
		nextGroup := groupStart + 1
		for nextGroup < len(groups) && (groups[nextGroup].end-turnStart) <= MaxTurnsPerBatch {
			turnEnd = groups[nextGroup].end
			nextGroup++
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

func encodeChunkAtomic(sourceFor func(firstIdx, lastIdx int) (BatchSource, error), incarnationSeq int, turns []CollectedTurn, groups []recordGroup, base int, globalOffset int) ([]EncodedBatch, error) {
	source, err := sourceFor(globalOffset, globalOffset+len(turns)-1)
	if err != nil {
		return nil, err
	}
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
		// P2-2: Single native record produced <= 100 turns whose combined wire
		// payload exceeded 2 MiB / 512 KiB; split cleanly at turn granularity.
		return encodeTurnSliceBounded(sourceFor, incarnationSeq, turns, globalOffset)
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

func encodeTurnSliceBounded(sourceFor func(firstIdx, lastIdx int) (BatchSource, error), incarnationSeq int, turns []CollectedTurn, globalOffset int) ([]EncodedBatch, error) {
	source, err := sourceFor(globalOffset, globalOffset+len(turns)-1)
	if err != nil {
		return nil, err
	}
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
	if len(turns) <= 1 {
		return nil, ErrTurnExceedsBatchLimits
	}
	mid := len(turns) / 2
	left, err := encodeTurnSliceBounded(sourceFor, incarnationSeq, turns[:mid], globalOffset)
	if err != nil {
		return nil, err
	}
	right, err := encodeTurnSliceBounded(sourceFor, incarnationSeq, turns[mid:], globalOffset+mid)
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

// marshalBatch serializes one batch strictly conforming to the binding v2 wire
// schema `contracts/generated/schemas/archive-ingest-request.schema.json`. The deterministic
// UUID-form batch_id is derived from the canonical wire session/turn bytes so
// ACK-loss replays are byte-identical and idempotent.
func marshalBatch(source BatchSource, incarnationSeq int, turns []CollectedTurn) ([]byte, string, error) {
	for _, turn := range turns {
		if err := validateCollectedTurnCaps(turn); err != nil {
			return nil, "", err
		}
	}
	instanceID := source.InstanceID
	if instanceID == "" {
		instanceID = DefaultInstanceID
	}
	startedAt := normalizeTimestamp(source.StartedAt, time.Unix(0, 0).UTC())
	lastActivity := startedAt
	wireTurns := make([]ArchiveIngestTurn, len(turns))
	for i, turn := range turns {
		occ := normalizeTimestamp(turn.OccurredAt, startedAt)
		if occ.After(lastActivity) {
			lastActivity = occ
		}
		wireTurns[i] = ArchiveIngestTurn{
			IncarnationSeq:    turn.IncarnationSeq,
			TurnSeq:           turn.TurnSeq,
			NativeEntryID:     truncateUTF8(turn.NativeEntryID, MaxEntryIDBytes),
			ParentEntryID:     truncateUTF8(turn.ParentEntryID, MaxEntryIDBytes),
			Role:              turn.Role,
			Model:             truncateUTF8(turn.Model, MaxModelBytes),
			ToolName:          truncateUTF8(turn.ToolName, MaxToolNameBytes),
			FilesTouched:      wireFilesTouched(turn.FilesTouched),
			ContentText:       turn.ContentText,
			ContentSHA256:     turn.ContentSHA256,
			StructuredPayload: wireStructuredPayload(turn.StructuredPayload),
			ContentTruncated:  turn.ContentTruncated,
			OmittedBytes:      turn.OmittedBytes,
			IsImportedSeed:    turn.IsImportedSeed,
			OccurredAt:        formatV2Timestamp(occ),
		}
	}
	gitBranch := truncateUTF8(source.GitBranch, 255)
	headOID := ""
	if isLowerHexOID(source.HeadOID) {
		headOID = source.HeadOID
	}
	session := ArchiveIngestSession{
		NativeSessionID: source.NativeSessionID,
		HarnessKind:     wireHarnessKind(source.HarnessKind),
		Origin:          source.Origin,
		RepositorySlug:  truncateUTF8(source.RepositorySlug, MaxRepositorySlugBytes),
		RunID:           wireRunID(source.RunID),
		GitBranch:       gitBranch,
		HeadOID:         headOID,
		StartedAt:       formatV2Timestamp(startedAt),
		LastActivityAt:  formatV2Timestamp(lastActivity),
		Turns:           wireTurns,
	}
	if source.SeedSourceSessionID != "" {
		session.SeededFromSessionID = source.SeedSourceSessionID
	}
	if source.SeedSourceHarnessKind != "" && IsValidWireHarnessKind(source.SeedSourceHarnessKind) {
		session.SeededFromHarnessKind = source.SeedSourceHarnessKind
	}
	if source.SeedIncarnationSeq > 0 {
		v := source.SeedIncarnationSeq
		session.SeededFromIncarnationSeq = &v
	}
	if source.SeedUpToTurnSeq > 0 {
		v := source.SeedUpToTurnSeq
		session.SeededUpToTurnSeq = &v
	}
	sessionsBytes, err := encodeJSON([]ArchiveIngestSession{session})
	if err != nil {
		return nil, "", err
	}
	batchID := computeBatchUUID(instanceID, sessionsBytes)
	req := ArchiveIngestRequest{
		SchemaVersion: ArchiveIngestSchemaVersion,
		BatchID:       batchID,
		InstanceID:    instanceID,
		Sessions:      []ArchiveIngestSession{session},
	}
	payload, err := encodeJSON(req)
	if err != nil {
		return nil, "", err
	}
	return payload, batchID, nil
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

// computeBatchUUID derives a deterministic RFC 4122 UUID-v5-shaped lowercase
// hex batch_id from (schema_version, instance_id, sessions) so identical wire
// payloads always produce the exact same UUID-form batch_id.
func computeBatchUUID(instanceID string, sessionsBytes []byte) string {
	hasher := sha256.New()
	hasher.Write([]byte(ArchiveIngestSchemaVersion))
	hasher.Write([]byte{0})
	hasher.Write([]byte(instanceID))
	hasher.Write([]byte{0})
	hasher.Write(sessionsBytes)
	sum := hasher.Sum(nil)
	sum[6] = (sum[6] & 0x0f) | 0x50
	sum[8] = (sum[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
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

// DecodeBoundedArchiveIngestRequest enforces both compressed (512 KiB) and
// decompressed (2 MiB) ceilings with preallocated, capacity-bounded buffers,
// decodes the binding v2 ArchiveIngestRequest strictly (rejecting unknown
// fields), and validates every contract constraint including batch_id.
func DecodeBoundedArchiveIngestRequest(reader io.Reader) (ArchiveIngestRequest, error) {
	compressed, ok, err := readBounded(reader, MaxBatchCompressedBytes)
	if err != nil {
		return ArchiveIngestRequest{}, err
	}
	if !ok {
		return ArchiveIngestRequest{}, ErrCompressedBatchTooLarge
	}
	gzipReader, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return ArchiveIngestRequest{}, fmt.Errorf("%w: %v", ErrInvalidBatch, err)
	}
	defer gzipReader.Close()
	decompressed, ok, err := readBounded(gzipReader, MaxBatchDecompressedBytes)
	if err != nil {
		return ArchiveIngestRequest{}, fmt.Errorf("%w: %v", ErrInvalidBatch, err)
	}
	if !ok {
		return ArchiveIngestRequest{}, ErrDecompressedBatchTooLarge
	}
	req, err := decodeStrictArchiveIngestRequest(decompressed)
	if err != nil {
		return ArchiveIngestRequest{}, err
	}
	if err := ValidateArchiveIngestRequest(req); err != nil {
		return ArchiveIngestRequest{}, err
	}
	return req, nil
}

// DecodeBoundedIngestBatch decodes and validates a compressed v2
// ArchiveIngestRequest and projects its single session into an IngestBatch view
// for callers and tests inspecting session/turn data.
func DecodeBoundedIngestBatch(reader io.Reader) (IngestBatch, error) {
	req, err := DecodeBoundedArchiveIngestRequest(reader)
	if err != nil {
		return IngestBatch{}, err
	}
	if len(req.Sessions) != 1 || len(req.Sessions[0].Turns) == 0 {
		return IngestBatch{}, fmt.Errorf("%w: expected single non-empty session", ErrInvalidBatch)
	}
	sess := req.Sessions[0]
	startedAt, err := parseV2Timestamp(sess.StartedAt)
	if err != nil {
		return IngestBatch{}, err
	}
	incarnation := sess.Turns[0].IncarnationSeq
	turns := make([]CollectedTurn, len(sess.Turns))
	for i, wt := range sess.Turns {
		var occ time.Time
		if wt.OccurredAt != "" {
			occ, err = parseV2Timestamp(wt.OccurredAt)
			if err != nil {
				return IngestBatch{}, err
			}
		}
		turns[i] = CollectedTurn{
			SessionID:         sess.NativeSessionID,
			IncarnationSeq:    wt.IncarnationSeq,
			TurnSeq:           wt.TurnSeq,
			NativeEntryID:     wt.NativeEntryID,
			ParentEntryID:     wt.ParentEntryID,
			Role:              wt.Role,
			Model:             wt.Model,
			ToolName:          wt.ToolName,
			FilesTouched:      wt.FilesTouched,
			FilesTouchedText:  FilesTouchedText(wt.FilesTouched),
			ContentText:       wt.ContentText,
			ContentSHA256:     wt.ContentSHA256,
			StructuredPayload: wt.StructuredPayload,
			ContentTruncated:  wt.ContentTruncated,
			OmittedBytes:      wt.OmittedBytes,
			IsImportedSeed:    wt.IsImportedSeed,
			OccurredAt:        occ,
		}
	}
	seedInc := 0
	if sess.SeededFromIncarnationSeq != nil {
		seedInc = *sess.SeededFromIncarnationSeq
	}
	seedUpTo := 0
	if sess.SeededUpToTurnSeq != nil {
		seedUpTo = *sess.SeededUpToTurnSeq
	}
	return IngestBatch{
		BatchID: req.BatchID,
		Source: BatchSource{
			InstanceID:            req.InstanceID,
			HarnessKind:           sess.HarnessKind,
			NativeSessionID:       sess.NativeSessionID,
			Origin:                sess.Origin,
			RepositorySlug:        sess.RepositorySlug,
			RunID:                 sess.RunID,
			GitBranch:             sess.GitBranch,
			HeadOID:               sess.HeadOID,
			SeedSourceSessionID:   sess.SeededFromSessionID,
			SeedSourceHarnessKind: sess.SeededFromHarnessKind,
			SeedIncarnationSeq:    seedInc,
			SeedUpToTurnSeq:       seedUpTo,
			StartedAt:             startedAt,
		},
		IncarnationSeq: incarnation,
		Turns:          turns,
	}, nil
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

// ValidateArchiveIngestRequest enforces every rule of
// contracts/generated/schemas/archive-ingest-request.schema.json plus batch_id integrity.
func ValidateArchiveIngestRequest(req ArchiveIngestRequest) error {
	if req.SchemaVersion != ArchiveIngestSchemaVersion {
		return fmt.Errorf("%w: invalid schema_version %q", ErrInvalidBatch, req.SchemaVersion)
	}
	if !isLowerUUID(req.InstanceID) {
		return fmt.Errorf("%w: invalid instance_id %q", ErrInvalidBatch, req.InstanceID)
	}
	if !isLowerUUID(req.BatchID) {
		return fmt.Errorf("%w: invalid batch_id %q", ErrInvalidBatch, req.BatchID)
	}
	if len(req.Sessions) < 1 || len(req.Sessions) > 32 {
		return fmt.Errorf("%w: sessions count %d out of [1,32]", ErrInvalidBatch, len(req.Sessions))
	}
	for _, sess := range req.Sessions {
		if len(sess.NativeSessionID) < 1 || len(sess.NativeSessionID) > 256 {
			return fmt.Errorf("%w: invalid native_session_id", ErrInvalidBatch)
		}
		if !IsValidWireHarnessKind(sess.HarnessKind) {
			return fmt.Errorf("%w: invalid harness_kind %q", ErrInvalidBatch, sess.HarnessKind)
		}
		if !sess.Origin.Valid() {
			return fmt.Errorf("%w: invalid origin %q", ErrInvalidBatch, sess.Origin)
		}
		if len(sess.GitBranch) > 255 {
			return fmt.Errorf("%w: git_branch exceeds 255 bytes", ErrInvalidBatch)
		}
		if sess.HeadOID != "" && !isLowerHexOID(sess.HeadOID) {
			return fmt.Errorf("%w: invalid head_oid", ErrInvalidBatch)
		}
		if _, err := parseV2Timestamp(sess.StartedAt); err != nil {
			return err
		}
		if _, err := parseV2Timestamp(sess.LastActivityAt); err != nil {
			return err
		}
		if len(sess.SeededFromSessionID) > MaxNativeSessionIDBytes {
			return fmt.Errorf("%w: seeded_from_session_id exceeds 256 bytes", ErrInvalidBatch)
		}
		if sess.SeededFromHarnessKind != "" && !IsValidWireHarnessKind(sess.SeededFromHarnessKind) {
			return fmt.Errorf("%w: invalid seeded_from_harness_kind %q", ErrInvalidBatch, sess.SeededFromHarnessKind)
		}
		if sess.Outcome != "" && !isValidSessionOutcome(sess.Outcome) {
			return fmt.Errorf("%w: invalid outcome %q", ErrInvalidBatch, sess.Outcome)
		}
		if sess.SeededFromIncarnationSeq != nil && !isSafeWireSeq(*sess.SeededFromIncarnationSeq) {
			return fmt.Errorf("%w: invalid seeded_from_incarnation_seq", ErrInvalidBatch)
		}
		if sess.SeededUpToTurnSeq != nil && !isSafeWireSeq(*sess.SeededUpToTurnSeq) {
			return fmt.Errorf("%w: invalid seeded_up_to_turn_seq", ErrInvalidBatch)
		}
		if len(sess.Turns) > MaxTurnsPerBatch {
			return ErrBatchTurnLimit
		}
		for _, turn := range sess.Turns {
			if !isSafeWireSeq(turn.IncarnationSeq) || !isSafeWireSeq(turn.TurnSeq) {
				return fmt.Errorf("%w: invalid turn sequence", ErrInvalidBatch)
			}
			if !turn.Role.Valid() {
				return fmt.Errorf("%w: invalid role %q", ErrInvalidBatch, turn.Role)
			}
			if len(turn.NativeEntryID) > MaxEntryIDBytes ||
				len(turn.ParentEntryID) > MaxEntryIDBytes ||
				len(turn.Model) > MaxModelBytes ||
				len(turn.ToolName) > MaxToolNameBytes ||
				len(turn.ContentText) > MaxContentTextBytes ||
				len(turn.FilesTouched) > MaxFilesTouched {
				return fmt.Errorf("%w: turn field exceeds cap", ErrInvalidBatch)
			}
			if turn.OmittedBytes < 0 || turn.OmittedBytes > MaxPGInt32 {
				return fmt.Errorf("%w: omitted_bytes out of int32 range", ErrInvalidBatch)
			}
			if turn.InputTokens < 0 || turn.InputTokens > MaxSafeWireInteger ||
				turn.OutputTokens < 0 || turn.OutputTokens > MaxSafeWireInteger ||
				turn.CostMicroUSD < 0 || turn.CostMicroUSD > MaxSafeWireInteger {
				return fmt.Errorf("%w: usage metric out of range", ErrInvalidBatch)
			}
			if len(turn.StructuredPayload) > 0 {
				wire := encodedPayloadBytes(turn.StructuredPayload)
				if wire < 0 || wire > MaxStructuredPayloadBytes {
					return fmt.Errorf("%w: structured_payload invalid or exceeds cap", ErrInvalidBatch)
				}
				if !isJSONObject(turn.StructuredPayload) {
					return fmt.Errorf("%w: structured_payload must be JSON object", ErrInvalidBatch)
				}
			}
			for _, f := range turn.FilesTouched {
				if len(f) < 1 || len(f) > 512 {
					return fmt.Errorf("%w: files_touched path length invalid", ErrInvalidBatch)
				}
			}
			if metadataBytes(turn.FilesTouched) > MaxFileMetadataBytes {
				return fmt.Errorf("%w: file metadata exceeds cap", ErrInvalidBatch)
			}
			if !isHexSHA256(turn.ContentSHA256) {
				return fmt.Errorf("%w: invalid content_sha256", ErrInvalidBatch)
			}
			if turn.OccurredAt != "" {
				if _, err := parseV2Timestamp(turn.OccurredAt); err != nil {
					return err
				}
			}
		}
	}
	sessionsBytes, err := encodeJSON(req.Sessions)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidBatch, err)
	}
	if computeBatchUUID(req.InstanceID, sessionsBytes) != req.BatchID {
		return ErrBatchIDMismatch
	}
	return nil
}

func validateCollectedTurnCaps(turn CollectedTurn) error {
	if !isSafeWireSeq(turn.TurnSeq) || !isSafeWireSeq(turn.IncarnationSeq) {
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
	if !isHexSHA256(turn.ContentSHA256) {
		return fmt.Errorf("%w: missing content digest", ErrInvalidBatch)
	}
	if turn.OmittedBytes < 0 || turn.OmittedBytes > MaxPGInt32 {
		return fmt.Errorf("%w: omitted_bytes out of range", ErrInvalidBatch)
	}
	return nil
}

// ValidateIngestBatch re-checks the batch contract on an IngestBatch view.
func ValidateIngestBatch(batch IngestBatch) error {
	if !isLowerUUID(batch.BatchID) || !isSafeWireSeq(batch.IncarnationSeq) {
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
	for _, turn := range batch.Turns {
		if turn.IncarnationSeq != batch.IncarnationSeq || turn.SessionID != batch.Source.NativeSessionID {
			return fmt.Errorf("%w: inconsistent turn identity", ErrInvalidBatch)
		}
		if err := validateCollectedTurnCaps(turn); err != nil {
			return err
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
	if source.InstanceID != "" && !isLowerUUID(source.InstanceID) {
		return fmt.Errorf("%w: invalid instance_id", ErrInvalidBatch)
	}
	if source.HeadOID != "" && !isLowerHexOID(source.HeadOID) {
		return fmt.Errorf("%w: invalid head_oid", ErrInvalidBatch)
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
	if source.SeedIncarnationSeq != 0 && !isSafeWireSeq(source.SeedIncarnationSeq) {
		return fmt.Errorf("%w: invalid seed_incarnation_seq", ErrInvalidBatch)
	}
	if source.SeedUpToTurnSeq != 0 && !isSafeWireSeq(source.SeedUpToTurnSeq) {
		return fmt.Errorf("%w: invalid seed_up_to_turn_seq", ErrInvalidBatch)
	}
	if !source.StartedAt.IsZero() && !isMarshalableTime(source.StartedAt) {
		return fmt.Errorf("%w: invalid started_at timestamp", ErrInvalidBatch)
	}
	return nil
}

func isSafeWireSeq(seq int) bool {
	return seq >= 1 && seq <= MaxPGInt32
}

func isValidSessionOutcome(v string) bool {
	switch v {
	case "active", "succeeded", "failed", "aborted", "unknown":
		return true
	default:
		return false
	}
}

func isJSONObject(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) >= 2 && trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}'
}

func wireStructuredPayload(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	compacted, ok := compactJSON(raw)
	if !ok || !isJSONObject(compacted) {
		return nil
	}
	if pgSize := pgJSONBTextBytes(compacted); pgSize < 0 || pgSize > MaxStructuredPayloadBytes {
		return json.RawMessage(OmittedStructuredPayloadRaw)
	}
	return compacted
}
