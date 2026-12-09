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
	SidechainID    string
	CWD            string
	GitBranch      string
	HarnessVersion string
	OK             bool
}

// toolCallInfo is the in-memory resolved tool call record extracted either from
// the current delta or reconstructed by a bounded read of the call record at
// Offset in the source file.
type toolCallInfo struct {
	Name         string
	Class        collector.ToolClass
	Paths        []string
	Overflow     bool
	AllowMissing bool
}

// pendingToolRef is the ONLY per-call state persisted in durable cursor
// continuation: opaque hashed call key, native tool class, target flags, and
// the source byte offset of the call record so tool name and targets can be
// reconstructed on demand without persisting raw unredacted strings in durable
// continuation state.
type pendingToolRef struct {
	Class        collector.ToolClass `json:"c"`
	Offset       int64               `json:"o"`
	Overflow     bool                `json:"ov,omitempty"`
	AllowMissing bool                `json:"am,omitempty"`
}

// toolLedger tracks outstanding (uncompleted) tool calls across delta
// boundaries. Completed calls are consumed when their final result is observed,
// so completed calls never evict older still-pending calls.
type toolLedger struct {
	Pending  map[string]pendingToolRef `json:"p,omitempty"`
	Order    []string                  `json:"o,omitempty"`
	Overflow bool                      `json:"ov,omitempty"`
	live     map[string]toolCallInfo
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

func (l *toolLedger) record(callID string, offset int64, info toolCallInfo) {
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
		Offset:       offset,
		Overflow:     info.Overflow,
		AllowMissing: info.AllowMissing,
	}
	for len(l.Order) > maxPendingTools {
		oldest := l.Order[0]
		l.Order = l.Order[1:]
		delete(l.Pending, oldest)
		delete(l.live, oldest)
		l.Overflow = true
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
// earlier delta, reconstruct decodes the single source record at ref.Offset to
// recover the tool name and target paths without storing raw strings in cursor
// continuation. When consume is true, the pending entry is removed so completed
// calls never evict still-outstanding calls.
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
		return toolCallInfo{}, false
	}
	if !inLive {
		info = toolCallInfo{
			Class:        ref.Class,
			Overflow:     ref.Overflow,
			AllowMissing: ref.AllowMissing,
		}
		if reconstruct != nil && sourcePath != "" && ref.Offset >= 0 {
			if line, err := readRecordAt(sourcePath, ref.Offset, expectedFileID); err == nil {
				if recovered, ok := reconstruct(line, callID); ok {
					recovered.Class = ref.Class
					recovered.Overflow = ref.Overflow || recovered.Overflow
					recovered.AllowMissing = ref.AllowMissing
					info = recovered
				}
			}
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

func readRecordAt(path string, offset int64, expectedFileID string) ([]byte, error) {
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
	section := io.NewSectionReader(file, offset, info.Size()-offset)
	reader := bufio.NewReaderSize(section, 64<<10)
	var line []byte
	for {
		fragment, readErr := reader.ReadSlice('\n')
		line = append(line, fragment...)
		if len(line) > 16<<20 {
			return nil, errors.New("record exceeds line limit")
		}
		if readErr == nil {
			return bytes.TrimSuffix(line, []byte("\n")), nil
		}
		if errors.Is(readErr, bufio.ErrBufferFull) {
			continue
		}
		return nil, readErr
	}
}

// targetExtraction holds the statically extracted targets from a built-in file
// tool's arguments. Overflow is true when more than maxToolTargets paths are
// present OR when any target field has a malformed/non-string type so ad-hoc
// scope fails closed instead of silently dropping unverified paths.
type targetExtraction struct {
	Paths    []string
	Overflow bool
}

func extractTargets(input json.RawMessage) targetExtraction {
	object, ok := decodeObject(input)
	if !ok {
		return targetExtraction{}
	}
	var paths []string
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
		paths = append(paths, value)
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
				paths = append(paths, value)
			}
			continue
		}
		var one string
		if json.Unmarshal(raw, &one) == nil {
			if strings.TrimSpace(one) == "" {
				overflow = true
			} else {
				paths = append(paths, one)
			}
			continue
		}
		overflow = true
	}
	if len(paths) > maxToolTargets {
		overflow = true
		paths = paths[:maxToolTargets]
	}
	return targetExtraction{Paths: paths, Overflow: overflow}
}

// extractApplyPatchTargets extracts every file path referenced by a patch
// document (`*** Add File:`, `*** Update File:`, `*** Delete File:`,
// `*** Move to:`). Any empty/malformed header or overflow fails closed.
func extractApplyPatchTargets(input json.RawMessage) targetExtraction {
	var text string
	if object, ok := decodeObject(input); ok {
		for _, key := range []string{"input", "patch", "diff"} {
			if v := fieldString(object, key); v != "" {
				text = v
				break
			}
		}
		if text == "" {
			return extractTargets(input)
		}
	} else if json.Unmarshal(input, &text) != nil {
		return targetExtraction{Overflow: len(input) > 0}
	}
	var paths []string
	var overflow bool
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		for _, prefix := range []string{"*** Add File:", "*** Update File:", "*** Delete File:", "*** Move to:"} {
			if rest, ok := strings.CutPrefix(trimmed, prefix); ok {
				p := strings.TrimSpace(rest)
				if p == "" {
					overflow = true
				} else {
					paths = append(paths, p)
				}
			}
		}
	}
	if len(paths) > maxToolTargets {
		overflow = true
		paths = paths[:maxToolTargets]
	}
	return targetExtraction{Paths: paths, Overflow: overflow}
}

func extractToolTargets(name string, input json.RawMessage) targetExtraction {
	if strings.EqualFold(strings.TrimSpace(name), "apply_patch") {
		return extractApplyPatchTargets(input)
	}
	return extractTargets(input)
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

func readHead(path string) ([]byte, error) {
	file, _, err := collector.OpenRegularFile(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	reader := bufio.NewReaderSize(file, 64<<10)
	var line []byte
	for {
		fragment, readErr := reader.ReadSlice('\n')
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
		head, err := readHead(path)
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
		sourceID := kind + ":" + absolute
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
			SidechainID:     match.SidechainID,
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
