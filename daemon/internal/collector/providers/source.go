package providers

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

const (
	maxHeadBytes      = 1 << 20
	maxPendingTools   = 256
	maxToolTargets    = 32
	maxMessageLedger  = 512
	initialToolLedger = 8
)

type jsonObject map[string]json.RawMessage

type discovered struct {
	NativeID       string
	OwnerSessionID string
	CWD            string
	GitBranch      string
	HarnessVersion string
	OK             bool
}

// toolCallInfo is the in-memory resolved tool call record extracted either from
// the current delta or reconstructed by a bounded read of the call record at
// Offset in the source file.
type toolCallInfo struct {
	Name     string
	Class    collector.ToolClass
	Targets  []collector.ToolTarget
	Overflow bool
}

func targetPaths(targets []collector.ToolTarget) []string {
	if len(targets) == 0 {
		return nil
	}
	paths := make([]string, len(targets))
	for i, t := range targets {
		paths[i] = t.Path
	}
	return paths
}

// pendingToolRef is the ONLY per-call state persisted in durable cursor
// continuation: opaque hashed call key, native tool class, target overflow
// flag, source byte offset, and the SHA-256 fingerprint of the captured call
// record line. Reconstruction MUST authenticate the reread record bytes against
// RecordSHA256 so an in-place mutation cannot forge targets or class.
type pendingToolRef struct {
	Class        collector.ToolClass `json:"c"`
	Offset       int64               `json:"o"`
	RecordSHA256 string              `json:"h"`
	Overflow     bool                `json:"ov,omitempty"`
}

// toolLedger tracks outstanding (uncompleted) tool calls across delta
// boundaries. Completed calls are consumed when their final result is observed,
// so completed calls never evict older still-pending calls. Overflow and failed
// reconstructions are counted in LostEvents so providers surface them through
// ParseDelta.Unsupported (and Engine OnError) instead of dropping silently.
type toolLedger struct {
	Pending  map[string]pendingToolRef `json:"p,omitempty"`
	Order    []string                  `json:"o,omitempty"`
	Overflow bool                      `json:"ov,omitempty"`
	live     map[string]toolCallInfo
	lost     int
}

func newToolLedger(ledger *toolLedger) *toolLedger {
	if ledger == nil {
		return &toolLedger{
			Pending: make(map[string]pendingToolRef, initialToolLedger),
			live:    make(map[string]toolCallInfo, initialToolLedger),
		}
	}
	if ledger.Pending == nil {
		ledger.Pending = make(map[string]pendingToolRef, initialToolLedger)
	}
	ledger.live = make(map[string]toolCallInfo, initialToolLedger)
	return ledger
}

func opaqueKey(kind, raw string) string {
	if raw == "" {
		return ""
	}
	h := sha256.New()
	h.Write([]byte(kind))
	h.Write([]byte{0})
	h.Write([]byte(raw))
	return hex.EncodeToString(h.Sum(nil))[:24]
}

func opaqueSourceID(kind, canonicalPath string) string {
	h := sha256.New()
	h.Write([]byte("source"))
	h.Write([]byte{0})
	h.Write([]byte(kind))
	h.Write([]byte{0})
	h.Write([]byte(canonicalPath))
	return kind + ":" + hex.EncodeToString(h.Sum(nil))
}

func lineSHA256(line []byte) string {
	sum := sha256.Sum256(line)
	return hex.EncodeToString(sum[:])
}

func (l *toolLedger) record(callID string, record collector.Record, info toolCallInfo) {
	if callID == "" {
		return
	}
	key := opaqueKey("call", callID)
	l.live[key] = info
	if _, exists := l.Pending[key]; !exists {
		l.Order = append(l.Order, key)
	}
	l.Pending[key] = pendingToolRef{
		Class:        info.Class,
		Offset:       record.Offset,
		RecordSHA256: lineSHA256(record.Line),
		Overflow:     info.Overflow,
	}
	for len(l.Order) > maxPendingTools {
		oldest := l.Order[0]
		l.Order = l.Order[1:]
		delete(l.Pending, oldest)
		delete(l.live, oldest)
		l.Overflow = true
		l.lost++
	}
}

func (l *toolLedger) has(callID string) bool {
	if l == nil || callID == "" {
		return false
	}
	key := opaqueKey("call", callID)
	if _, ok := l.live[key]; ok {
		return true
	}
	_, ok := l.Pending[key]
	return ok
}

// resolve looks up callID in the pending ledger. If the call originated in an
// earlier delta, reconstruct decodes the single source record at ref.Offset
// AFTER verifying its SHA-256 fingerprint matches ref.RecordSHA256. On missing
// or mismatched call records, resolve fails closed (ToolClassOther, no targets,
// Overflow=true) and increments l.lost so the loss is surfaced explicitly.
func (l *toolLedger) resolve(
	callID string,
	consume bool,
	sourcePath string,
	expectedFileID string,
	reconstruct func(line []byte, callID string) (toolCallInfo, bool),
) (toolCallInfo, bool) {
	if l == nil || callID == "" {
		return toolCallInfo{}, false
	}
	key := opaqueKey("call", callID)
	info, inLive := l.live[key]
	ref, inPending := l.Pending[key]
	if !inLive && !inPending {
		if l.Overflow {
			l.lost++
		}
		return toolCallInfo{}, false
	}
	if !inLive {
		reconstructed := false
		info = toolCallInfo{
			Class:    collector.ToolClassOther,
			Overflow: true,
		}
		if reconstruct != nil && sourcePath != "" && ref.Offset >= 0 && ref.RecordSHA256 != "" {
			if line, err := readRecordAt(sourcePath, ref.Offset, expectedFileID); err == nil {
				if lineSHA256(line) == ref.RecordSHA256 {
					if recovered, ok := reconstruct(line, callID); ok && recovered.Class == ref.Class {
						recovered.Overflow = ref.Overflow || recovered.Overflow
						info = recovered
						reconstructed = true
					}
				}
			}
		}
		if !reconstructed {
			l.lost++
		}
	}
	if consume {
		delete(l.live, key)
		delete(l.Pending, key)
		for i, entry := range l.Order {
			if entry == key {
				l.Order = append(l.Order[:i], l.Order[i+1:]...)
				break
			}
		}
	}
	return info, true
}

func (l *toolLedger) lostCount() int {
	if l == nil {
		return 0
	}
	return l.lost
}

func readRecordAt(path string, offset int64, expectedFileID string) ([]byte, error) {
	return readRecordAtBudgeted(path, offset, expectedFileID, nil)
}

func readRecordAtBudgeted(path string, offset int64, expectedFileID string, budget *codexPollBudget) ([]byte, error) {
	file, info, err := collector.OpenRegularFile(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	if expectedFileID != "" {
		if actual := collector.FileID(file, info); actual != "" && actual != expectedFileID {
			return nil, collector.ErrSourceChangedDuringRead
		}
	}
	if offset < 0 || offset >= info.Size() {
		return nil, io.EOF
	}
	// P2-R15b: Enforce shared pollBudget pre-I/O on read-at-offset
	// reconstruction so model/event/meta/tool reconstruction never reads
	// uncharged bytes past the poll cap!
	var readLimit int64 = info.Size() - offset
	if budget != nil {
		if budget.bytesLeft <= 0 && budget.recordsConsumed > 0 {
			budget.exhausted = true
			return nil, collector.ErrSourceChangedDuringRead
		}
		// Cap reconstruction to remaining budget when prior multi-record work
		// ran in this poll, while still allowing a single referenced oversized
		// line (<=16 MiB) to reconstruct when <=1 record was consumed so far.
		if budget.bytesLeft > 0 && readLimit > budget.bytesLeft && budget.recordsConsumed > 1 {
			readLimit = budget.bytesLeft
		}
	}
	var bytesRead int64
	section := io.NewSectionReader(file, offset, info.Size()-offset)
	bufSz := 64 << 10
	if budget != nil && readLimit > 0 && readLimit < int64(bufSz) {
		bufSz = int(readLimit)
	}
	if bufSz < 16 {
		bufSz = 16
	}
	if budget != nil && readLimit < info.Size()-offset {
		section = io.NewSectionReader(file, offset, readLimit)
	}
	reader := bufio.NewReaderSize(section, bufSz)
	var line []byte
	for {
		fragment, readErr := reader.ReadSlice('\n')
		bytesRead += int64(len(fragment))
		line = append(line, fragment...)
		if len(line) > 16<<20 {
			if budget != nil {
				budget.chargeRawBytes(bytesRead)
			}
			return nil, errors.New("record exceeds line limit")
		}
		if readErr == nil {
			if budget != nil {
				budget.chargeRawBytes(bytesRead)
			}
			return bytes.TrimSuffix(line, []byte("\n")), nil
		}
		if errors.Is(readErr, bufio.ErrBufferFull) {
			continue
		}
		if budget != nil {
			budget.chargeRawBytes(bytesRead)
		}
		return nil, readErr
	}
}

// targetExtraction holds the statically extracted targets from a built-in file
// tool's arguments. Overflow is true when more than maxToolTargets paths are
// present OR when any target field has a malformed/non-string type so ad-hoc
// scope fails closed instead of silently dropping unverified paths.
type targetExtraction struct {
	Targets  []collector.ToolTarget
	Overflow bool
}

func extractTargets(input json.RawMessage, allowMissing bool) targetExtraction {
	object, ok := decodeObject(input)
	if !ok {
		return targetExtraction{}
	}
	var targets []collector.ToolTarget
	var overflow bool
	for _, key := range []string{
		"file_path", "filePath", "path", "notebook_path", "notebookPath",
		"file", "target_file", "targetFile", "filepath",
	} {
		raw := fieldRaw(object, key)
		if len(raw) == 0 || string(raw) == "null" {
			continue
		}
		var value string
		if json.Unmarshal(raw, &value) != nil {
			overflow = true
			continue
		}
		if strings.TrimSpace(value) == "" {
			overflow = true
			continue
		}
		targets = append(targets, collector.ToolTarget{Path: value, AllowMissing: allowMissing})
	}
	for _, key := range []string{"files", "paths", "file_paths"} {
		raw := fieldRaw(object, key)
		if len(raw) == 0 || string(raw) == "null" {
			continue
		}
		var many []json.RawMessage
		if json.Unmarshal(raw, &many) == nil {
			for _, elem := range many {
				var value string
				if json.Unmarshal(elem, &value) != nil || strings.TrimSpace(value) == "" {
					overflow = true
					continue
				}
				targets = append(targets, collector.ToolTarget{Path: value, AllowMissing: allowMissing})
			}
			continue
		}
		var one string
		if json.Unmarshal(raw, &one) == nil {
			if strings.TrimSpace(one) == "" {
				overflow = true
			} else {
				targets = append(targets, collector.ToolTarget{Path: one, AllowMissing: allowMissing})
			}
			continue
		}
		overflow = true
	}
	if len(targets) > maxToolTargets {
		overflow = true
		targets = targets[:maxToolTargets]
	}
	return targetExtraction{Targets: targets, Overflow: overflow}
}

// extractApplyPatchTargets extracts every file path referenced by a patch
// document with per-operand missing-leaf permission:
//   - `*** Add File:` and `*** Move to:` are creation-capable (AllowMissing: true)
//   - `*** Update File:` and `*** Delete File:` require an existing target (AllowMissing: false)
//
// Any missing envelope (`*** Begin Patch` / `*** End Patch`), unknown `*** `
// file header, empty/malformed header, missing target, or overflow fails
// closed. Never falls back to generic path extraction.
func extractApplyPatchTargets(input json.RawMessage) targetExtraction {
	text, ok := extractPatchDocumentText(input)
	if !ok {
		return targetExtraction{Overflow: true}
	}
	return parseApplyPatchDocument(text)
}

// extractPatchDocumentText extracts the single canonical patch text from a
// JSON string or a JSON object containing ONLY one recognized patch text field
// ("input", "patch", or "diff") with no competing/unknown keys.
func extractPatchDocumentText(input json.RawMessage) (string, bool) {
	if len(input) == 0 {
		return "", false
	}
	var text string
	if json.Unmarshal(input, &text) == nil {
		return text, strings.TrimSpace(text) != ""
	}
	object, ok := decodeObject(input)
	if !ok || len(object) == 0 {
		return "", false
	}
	var found string
	foundCount := 0
	for key, raw := range object {
		switch key {
		case "input", "patch", "diff":
			var v string
			if json.Unmarshal(raw, &v) != nil || strings.TrimSpace(v) == "" {
				return "", false
			}
			found = v
			foundCount++
		default:
			// Reject any extra/competing key (e.g., a decoy "path"/"file_path"
			// or competing payload field) so classification and parsing can
			// never disagree on operands.
			return "", false
		}
	}
	if foundCount != 1 {
		return "", false
	}
	return found, true
}

// parseApplyPatchDocument performs an exhaustive parse of an apply_patch
// document: it requires `*** Begin Patch` and `*** End Patch`, rejects any
// unknown `*** ` directive, enforces per-operand missing-leaf permission, and
// fails closed if zero targets are found or the target cap is exceeded.
func parseApplyPatchDocument(text string) targetExtraction {
	type headerSpec struct {
		prefix       string
		allowMissing bool
	}
	headers := []headerSpec{
		{prefix: "*** Add File:", allowMissing: true},
		{prefix: "*** Move to:", allowMissing: true},
		{prefix: "*** Update File:", allowMissing: false},
		{prefix: "*** Delete File:", allowMissing: false},
	}
	var targets []collector.ToolTarget
	inPatch := false
	sawBegin := false
	sawEnd := false
	for _, rawLine := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(strings.TrimSuffix(rawLine, "\r"))
		if !inPatch {
			if trimmed == "" {
				continue
			}
			if trimmed == "*** Begin Patch" && !sawBegin {
				inPatch = true
				sawBegin = true
				continue
			}
			return targetExtraction{Overflow: true}
		}
		if trimmed == "*** End Patch" {
			inPatch = false
			sawEnd = true
			continue
		}
		if trimmed == "*** End of File" {
			continue
		}
		if strings.HasPrefix(trimmed, "*** ") {
			matched := false
			for _, spec := range headers {
				if rest, ok := strings.CutPrefix(trimmed, spec.prefix); ok {
					p := strings.TrimSpace(rest)
					if p == "" {
						return targetExtraction{Overflow: true}
					}
					targets = append(targets, collector.ToolTarget{
						Path:         p,
						AllowMissing: spec.allowMissing,
					})
					matched = true
					break
				}
			}
			if !matched {
				return targetExtraction{Overflow: true}
			}
		}
	}
	if !sawBegin || !sawEnd || inPatch || len(targets) == 0 {
		return targetExtraction{Overflow: true}
	}
	if len(targets) > maxToolTargets {
		return targetExtraction{Targets: targets[:maxToolTargets], Overflow: true}
	}
	return targetExtraction{Targets: targets}
}

func extractToolTargets(name string, input json.RawMessage, allowMissing bool) targetExtraction {
	if strings.EqualFold(strings.TrimSpace(name), "apply_patch") {
		return extractApplyPatchTargets(input)
	}
	return extractTargets(input, allowMissing)
}

type acceptFunc func(path string, head []byte) discovered

type parseOutput struct {
	Session      *collector.CollectedSession
	Turns        []collector.TurnDraft
	Continuation any
	Unsupported  int
}

type decodeFunc func(
	records []collector.Record,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
) parseOutput

func decodeContinuation(cursor collector.SourceCursor, target any) bool {
	if len(cursor.Continuation) == 0 {
		return false
	}
	return json.Unmarshal(cursor.Continuation, target) == nil
}

func encodeContinuation(value any) json.RawMessage {
	if value == nil {
		return nil
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	return encoded
}

// stampRecordCheckpoint attaches the parser-bound byte offset, verified head/tail
// digests from the same ScanJSONL read generation, and the post-record provider
// continuation snapshot onto every draft emitted from record.
func stampRecordCheckpoint(drafts []collector.TurnDraft, start int, record collector.Record, cont any) {
	if start >= len(drafts) {
		return
	}
	encoded := encodeContinuation(cont)
	for i := start; i < len(drafts); i++ {
		drafts[i].SourceOffsetEnd = record.EndOffset
		drafts[i].SourcePrefixSHA256 = record.PrefixSHA256
		drafts[i].SourceTailSHA256 = record.TailSHA256
		drafts[i].RecordContinuation = encoded
	}
}

func decodeObject(raw []byte) (jsonObject, bool) {
	var object jsonObject
	if len(raw) == 0 || json.Unmarshal(raw, &object) != nil {
		return nil, false
	}
	return object, true
}

func fieldRaw(object jsonObject, key string) json.RawMessage {
	if object == nil {
		return nil
	}
	return object[key]
}

func fieldString(object jsonObject, key string) string {
	var value string
	if json.Unmarshal(fieldRaw(object, key), &value) != nil {
		return ""
	}
	return value
}

func fieldBool(object jsonObject, key string) bool {
	var value bool
	if json.Unmarshal(fieldRaw(object, key), &value) != nil {
		return false
	}
	return value
}

func fieldInt(object jsonObject, key string) int64 {
	var value int64
	if json.Unmarshal(fieldRaw(object, key), &value) != nil {
		return 0
	}
	return value
}

func nested(object jsonObject, key string) jsonObject {
	child, _ := decodeObject(fieldRaw(object, key))
	return child
}

func blocksOf(raw json.RawMessage) ([]jsonObject, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var blocks []json.RawMessage
	if json.Unmarshal(raw, &blocks) != nil {
		return nil, false
	}
	objects := make([]jsonObject, 0, len(blocks))
	for _, block := range blocks {
		if object, ok := decodeObject(block); ok {
			objects = append(objects, object)
		}
	}
	return objects, true
}

func contentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return text
	}
	blocks, ok := blocksOf(raw)
	if !ok {
		return ""
	}
	parts := make([]string, 0, len(blocks))
	for _, block := range blocks {
		switch fieldString(block, "type") {
		case "text", "input_text", "output_text":
			if value := fieldString(block, "text"); value != "" {
				parts = append(parts, value)
			}
		}
	}
	return strings.Join(parts, "\n")
}

// normalizeArguments returns the canonical structured value of a tool argument
// payload. Text-only or unparseable arguments have no structured value; the
// assembly layer derives every text projection from the scrubbed value.
func normalizeArguments(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		trimmed := strings.TrimSpace(text)
		var compacted bytes.Buffer
		if trimmed == "" || json.Compact(&compacted, []byte(trimmed)) != nil {
			return nil
		}
		return compacted.Bytes()
	}
	var compacted bytes.Buffer
	if json.Compact(&compacted, raw) != nil {
		return nil
	}
	return compacted.Bytes()
}

// decodeStructuredOrText distinguishes actual prose from structured JSON
// tool values at decode time so structured object/array outputs always pass
// through ScrubPayload instead of bypassing it as raw prose.
func decodeStructuredOrText(raw json.RawMessage) (text string, structured json.RawMessage) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	if json.Unmarshal(raw, &text) == nil {
		return text, nil
	}
	if value := contentText(raw); value != "" {
		return value, nil
	}
	var compacted bytes.Buffer
	if json.Compact(&compacted, raw) == nil {
		return "", compacted.Bytes()
	}
	return "", nil
}

func timestampFromAny(raw json.RawMessage) time.Time {
	if len(raw) == 0 {
		return time.Time{}
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		if parsed, err := time.Parse(time.RFC3339Nano, text); err == nil {
			return validRFC3339Time(parsed)
		}
		return time.Time{}
	}
	var millis int64
	if json.Unmarshal(raw, &millis) == nil && millis > 0 {
		var ts time.Time
		if millis > 1e12 {
			ts = time.UnixMilli(millis).UTC()
		} else {
			ts = time.Unix(millis, 0).UTC()
		}
		return validRFC3339Time(ts)
	}
	return time.Time{}
}

func validRFC3339Time(ts time.Time) time.Time {
	if ts.IsZero() {
		return time.Time{}
	}
	year := ts.UTC().Year()
	if year < 0 || year > 9999 {
		return time.Time{}
	}
	return ts.UTC()
}

func readHead(ctx context.Context, path string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	file, _, err := collector.OpenRegularFile(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	reader := bufio.NewReaderSize(file, 64<<10)
	var line []byte
	inspected := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		fragment, readErr := reader.ReadSlice('\n')
		inspected += len(fragment)
		if inspected > maxHeadBytes {
			return nil, errors.New("session header exceeds limit")
		}
		line = append(line, fragment...)
		if len(bytes.TrimSpace(line)) == 0 && readErr == nil {
			line = line[:0]
			continue
		}
		if len(line) > maxHeadBytes {
			return nil, errors.New("session header exceeds limit")
		}
		if readErr == nil {
			return bytes.TrimSpace(line), nil
		}
		if errors.Is(readErr, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(readErr, io.EOF) {
			if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
				return trimmed, nil
			}
		}
		return nil, readErr
	}
}

func walkSources(
	ctx context.Context,
	kind string,
	roots []string,
	accept acceptFunc,
) ([]collector.SourceRef, error) {
	refs := make([]collector.SourceRef, 0)
	seen := make(map[string]struct{})
	var errs []error
	consider := func(path string, entry fs.DirEntry) {
		if ctx.Err() != nil {
			return
		}
		if !strings.HasSuffix(strings.ToLower(path), ".jsonl") {
			return
		}
		if entry != nil && !entry.Type().IsRegular() {
			return
		}
		head, err := readHead(ctx, path)
		if err != nil {
			return
		}
		match := accept(path, head)
		if !match.OK || match.NativeID == "" {
			return
		}
		absolute, err := filepath.Abs(path)
		if err != nil {
			absolute = path
		}
		canonical := absolute
		if resolved, err := filepath.EvalSymlinks(absolute); err == nil && resolved != "" {
			canonical = resolved
		}
		sourceID := opaqueSourceID(kind, canonical)
		if _, ok := seen[sourceID]; ok {
			return
		}
		seen[sourceID] = struct{}{}
		modifiedAt := time.Time{}
		if info, err := os.Stat(absolute); err == nil {
			modifiedAt = info.ModTime().UTC()
		}
		ref := collector.SourceRef{
			Kind:            kind,
			SourceID:        sourceID,
			Path:            absolute,
			NativeSessionID: match.NativeID,
			OwnerSessionID:  match.OwnerSessionID,
			CWD:             match.CWD,
			GitBranch:       match.GitBranch,
			HarnessVersion:  match.HarnessVersion,
			ModifiedAt:      modifiedAt,
		}
		collector.AttachSeedMarker(&ref, absolute)
		refs = append(refs, ref)
	}
	for _, root := range roots {
		if err := ctx.Err(); err != nil {
			return refs, err
		}
		info, err := os.Stat(root)
		if err != nil {
			if !os.IsNotExist(err) {
				errs = append(errs, err)
			}
			continue
		}
		if !info.IsDir() {
			if info.Mode().IsRegular() {
				consider(root, nil)
			}
			continue
		}
		walkErr := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if entry.IsDir() {
				switch entry.Name() {
				case ".git", "node_modules":
					return filepath.SkipDir
				}
				return nil
			}
			consider(path, entry)
			return nil
		})
		if ctxErr := ctx.Err(); ctxErr != nil {
			return refs, ctxErr
		}
		if walkErr != nil {
			errs = append(errs, walkErr)
		}
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].SourceID < refs[j].SourceID })
	return refs, errors.Join(errs...)
}

func parseJSONLSource(
	ctx context.Context,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
	decode decodeFunc,
) (collector.ParseDelta, error) {
	scan, err := collector.ScanJSONL(ctx, ref.Path, cursor)
	if err != nil {
		return collector.ParseDelta{}, err
	}
	if scan.Rewritten {
		cursor.Continuation = nil
		cursor.LastTurnSeq = 0
	}
	output := decode(scan.Records, ref, cursor)
	delta := collector.DeltaFromScan(scan, output.Turns)
	if output.Session != nil {
		delta.FallbackTime = output.Session.StartedAt
		delta.Session = output.Session
	}
	delta.Unsupported = output.Unsupported
	delta.Continuation = encodeContinuation(output.Continuation)
	return delta, nil
}

func newCollectedSession(kind string, ref collector.SourceRef) *collector.CollectedSession {
	return &collector.CollectedSession{
		HarnessKind:     kind,
		HarnessVersion:  ref.HarnessVersion,
		NativeSessionID: ref.NativeSessionID,
		OwnerSessionID:  ref.OwnerSessionID,
		GitBranch:       ref.GitBranch,
	}
}

func roleOf(role string) (collector.Role, bool) {
	switch role {
	case "user":
		return collector.RoleUser, true
	case "assistant":
		return collector.RoleAssistant, true
	default:
		return "", false
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func familyPathAllowed(kind, path string) bool {
	lower := strings.ToLower(filepath.ToSlash(path))
	has := func(token string) bool {
		return strings.Contains(lower, token)
	}
	switch kind {
	case "omp":
		return has("/.omp/") || has("/omp/") || has(".omp")
	case "omo":
		return has("/.omo/") || has("/omo/") || has(".omo")
	case "pi":
		return !has("/.omp/") && !has("/.omo/") && !has(".omp") && !has(".omo")
	default:
		return true
	}
}

func pathLooksLikeOpencode(path string) bool {
	return strings.Contains(strings.ToLower(filepath.ToSlash(path)), "opencode")
}

func fallbackSessionID(path string) string {
	base := filepath.Base(path)
	return strings.TrimSuffix(base, filepath.Ext(base))
}

func itoa(value int) string { return strconv.Itoa(value) }

// hasCommandArgument reports whether a structured argument value carries a
// command field, which makes the invocation shell semantics regardless of the
// provider's tool spelling.
func hasCommandArgument(structured json.RawMessage) bool {
	object, ok := decodeObject(structured)
	if !ok {
		return false
	}
	for _, key := range []string{"command", "cmd", "script", "shell_command"} {
		if len(fieldRaw(object, key)) > 0 {
			return true
		}
	}
	return false
}

// hasMCPMetadata reports explicit MCP/external-server fields on a tool call.
func hasMCPMetadata(object jsonObject) bool {
	if object == nil {
		return false
	}
	for _, key := range []string{"server", "server_name", "serverName", "mcp_server", "mcpServer"} {
		if fieldString(object, key) != "" {
			return true
		}
	}
	return false
}

func isMCPToolName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	return strings.HasPrefix(lower, "mcp__") || strings.HasPrefix(lower, "mcp_") ||
		strings.HasPrefix(lower, "mcp.") || strings.HasPrefix(lower, "mcp:")
}

func nameIn(name string, set map[string]struct{}) bool {
	_, ok := set[strings.ToLower(strings.TrimSpace(name))]
	return ok
}

func setOf(names ...string) map[string]struct{} {
	set := make(map[string]struct{}, len(names))
	for _, name := range names {
		set[strings.ToLower(name)] = struct{}{}
	}
	return set
}
