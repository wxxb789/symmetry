package collector

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
)

// DecodeSnapshotFile scans one mutable JSONL snapshot generation through a
// record decoder. Ownership of row identity, canonical winner selection,
// pagination, and the digest ledger stays inside the engine.
func DecodeSnapshotFile(
	ctx context.Context,
	ref SourceRef,
	cursor SourceCursor,
	decoder LineDecoder,
	identity func(Record) (id, version string, ok bool),
) (ParseDelta, error) {
	scan, err := ScanSnapshotVerified(ctx, ref, cursor, identity)
	if err != nil {
		return ParseDelta{}, err
	}
	if scan.Incomplete {
		return DeltaFromSnapshot(scan, nil), nil
	}
	session, err := decoder.Open(ref, cursor, false)
	if err != nil {
		return ParseDelta{}, err
	}
	drafts, err := decodeSnapshotRecords(session, scan.Records)
	if err != nil {
		return ParseDelta{}, err
	}
	delta := DeltaFromSnapshot(scan, drafts)
	delta.Continuation = session.Continuation()
	delta.Session = session.Session()
	delta.Unsupported = session.Unsupported()
	if delta.Session != nil {
		delta.FallbackTime = delta.Session.StartedAt
	}
	return delta, nil
}

// DecodeSnapshotSource polls one adapter-owned mutable-row snapshot generation
// through the engine-owned row ledger and page budget.
func DecodeSnapshotSource(
	ctx context.Context,
	ref SourceRef,
	cursor SourceCursor,
	source SnapshotSource,
	decoder LineDecoder,
) (ParseDelta, error) {
	generation, err := source.OpenGeneration(ctx, ref, cursor)
	if err != nil {
		return ParseDelta{}, err
	}
	defer generation.Close()
	rows, err := generation.Rows(ctx)
	if err != nil {
		return ParseDelta{}, err
	}
	incarnation := cursor.IncarnationSeq
	if incarnation < 1 {
		incarnation = 1
	}
	fileID := generation.FileID()
	if fileID == "" {
		fileID = cursor.FileID
	}

	type winner struct {
		row    SnapshotRow
		digest string
	}
	winners := make(map[string]winner, len(rows))
	for _, row := range rows {
		if row.ID == "" || len(row.Line) == 0 {
			continue
		}
		key := snapshotRowKey(row.ID)
		digest := hashHex(row.Line)
		current, seen := winners[key]
		if !seen || canonicalBetter(row.Version, digest, current.row.Version, current.digest) {
			winners[key] = winner{row: row, digest: digest}
		}
	}
	committed := maps.Clone(cursor.RowDigests)
	if committed == nil {
		committed = make(map[string]RowDigest, len(winners))
	}
	newRowCount := 0
	for key := range winners {
		if _, present := committed[key]; !present {
			newRowCount++
		}
	}
	if len(committed)+newRowCount > maxSnapshotRowBudget {
		return ParseDelta{}, fmt.Errorf("%w: exceeds %d active rows", ErrSnapshotBudgetExceeded, maxSnapshotRowBudget)
	}

	pageRows := generation.PageRows()
	if pageRows <= 0 || pageRows > maxSnapshotPageRows {
		pageRows = maxSnapshotPageRows
	}
	pageBytes := generation.PageBytes()
	if pageBytes < 0 {
		pageBytes = int64(^uint64(0) >> 1)
	} else if pageBytes == 0 || pageBytes > maxSnapshotPageBytes {
		pageBytes = maxSnapshotPageBytes
	}

	changed := make([]winner, 0, len(winners))
	committedRows := make([]SnapshotRow, 0, len(winners))
	for key, win := range winners {
		if previous, seen := committed[key]; seen && previous.Digest == win.digest {
			committedRows = append(committedRows, win.row)
			continue
		}
		changed = append(changed, win)
	}
	slices.SortFunc(changed, func(a, b winner) int {
		if d := cmp.Compare(a.row.Version, b.row.Version); d != 0 {
			return d
		}
		if d := cmp.Compare(a.row.ID, b.row.ID); d != 0 {
			return d
		}
		return cmp.Compare(a.digest, b.digest)
	})

	var page []winner
	var emittedBytes int64
	for _, win := range changed {
		if len(page) > 0 && (len(page) >= pageRows || emittedBytes+int64(len(win.row.Line)) > pageBytes) {
			break
		}
		page = append(page, win)
		emittedBytes += int64(len(win.row.Line))
	}
	more := len(page) < len(changed)

	session, err := decoder.Open(ref, cursor, false)
	if err != nil {
		return ParseDelta{}, err
	}
	records := make([]Record, 0, len(page))
	for _, win := range page {
		records = append(records, Record{
			Offset:    0,
			EndOffset: 0,
			Line:      win.row.Line,
			RowKey:    snapshotRowKey(win.row.ID),
			RowDigest: win.digest,
		})
	}
	drafts, err := decodeSnapshotRecords(session, records)
	if err != nil {
		return ParseDelta{}, err
	}
	for _, record := range records {
		committed[record.RowKey] = RowDigest{Digest: record.RowDigest}
	}
	for _, win := range page {
		committedRows = append(committedRows, win.row)
	}
	var pruned []string
	if !more && generation.Prunable() {
		for key := range committed {
			if _, present := winners[key]; !present {
				delete(committed, key)
				pruned = append(pruned, key)
			}
		}
		slices.Sort(pruned)
	}
	if len(committed) > maxSnapshotRowBudget {
		return ParseDelta{}, fmt.Errorf("%w: persisted row ledger exceeds %d rows", ErrSnapshotBudgetExceeded, maxSnapshotRowBudget)
	}

	// Continuation carries the source watermark for rows that are durably
	// committed. While more changed rows remain uncommitted, ONLY this page's
	// rows may advance it: unchanged rows can carry newer versions, and letting
	// them advance the watermark would push it past older uncommitted rows,
	// whose next-poll window (watermark - overlap) would then exclude them
	// permanently. Changed rows are sorted ascending, so this page's rows are
	// always at or below every uncommitted row.
	continuationRows := committedRows
	if more {
		continuationRows = make([]SnapshotRow, 0, len(page))
		for _, win := range page {
			continuationRows = append(continuationRows, win.row)
		}
	}

	delta := ParseDelta{
		IncarnationSeq: incarnation,
		Turns:          drafts,
		NextOffset:     cursor.CommittedOffset,
		PrefixSHA256:   cursor.PrefixSHA256,
		TailSHA256:     cursor.TailSHA256,
		FileID:         fileID,
		More:           more,
		RowDigests:     committed,
		PrunedRowKeys:  pruned,
		Continuation:   generation.Continuation(continuationRows),
		Session:        overlaySnapshotSession(session.Session(), generation.Session()),
		Unsupported:    session.Unsupported(),
	}
	if delta.Session != nil {
		delta.FallbackTime = delta.Session.StartedAt
	}
	return delta, nil
}

// decodeSnapshotRecords stamps engine-owned snapshot row checkpoints onto every
// draft. Snapshot decoders may not defer or flush: snapshot emission is already
// page-scoped and row-atomic.
func decodeSnapshotRecords(session DecoderSession, records []Record) ([]TurnDraft, error) {
	var drafts []TurnDraft
	for _, record := range records {
		step, err := session.Decode(record, DecodeRecordContext{})
		if err != nil {
			return nil, err
		}
		if len(step.Defer) > 0 || step.Flush != nil || step.Cancel != nil {
			return nil, fmt.Errorf("%w: snapshot decoder requested deferral", ErrEngineConfig)
		}
		for i := range step.Drafts {
			draft := &step.Drafts[i]
			draft.SourceOffsetEnd = record.EndOffset
			draft.SnapshotRowKey = record.RowKey
			draft.SnapshotRowDigest = record.RowDigest
			draft.RecordContinuation = step.State
			draft.RecordSession = cloneSession(step.Session)
		}
		drafts = append(drafts, step.Drafts...)
	}
	return drafts, nil
}

// overlaySnapshotSession merges authoritative native session metadata over the
// decoder's record-derived view without replacing settled fields.
func overlaySnapshotSession(decoded, native *CollectedSession) *CollectedSession {
	if decoded == nil {
		return cloneSession(native)
	}
	merged := *decoded
	if native == nil {
		return &merged
	}
	if native.Title != "" {
		merged.Title = native.Title
	}
	if !native.StartedAt.IsZero() && (merged.StartedAt.IsZero() || native.StartedAt.Before(merged.StartedAt)) {
		merged.StartedAt = native.StartedAt
	}
	return &merged
}
