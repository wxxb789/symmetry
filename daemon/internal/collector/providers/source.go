package providers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	CWD            string
	GitBranch      string
	HarnessVersion string
	OK             bool
}

type toolMeta struct {
	Name  string   `json:"name"`
	Paths []string `json:"paths,omitempty"`
}

// toolLedger is the bounded provider continuation for pending call ids: a
// result appended in a later delta still resolves its tool name and targets.
type toolLedger struct {
	Entries map[string]toolMeta `json:"entries,omitempty"`
	Order   []string            `json:"order,omitempty"`
}

func newToolLedger(ledger *toolLedger) *toolLedger {
	if ledger == nil {
		return &toolLedger{Entries: make(map[string]toolMeta, initialToolLedger)}
	}
	if ledger.Entries == nil {
		ledger.Entries = make(map[string]toolMeta, initialToolLedger)
	}
	return ledger
}

func (l *toolLedger) put(id string, meta toolMeta) {
	if id == "" {
		return
	}
	if meta.Paths != nil && len(meta.Paths) > maxToolTargets {
		meta.Paths = meta.Paths[:maxToolTargets]
	}
	if _, exists := l.Entries[id]; !exists {
		l.Order = append(l.Order, id)
	}
	l.Entries[id] = meta
	for len(l.Order) > maxPendingTools {
		oldest := l.Order[0]
		l.Order = l.Order[1:]
		delete(l.Entries, oldest)
	}
}

func (l *toolLedger) get(id string) toolMeta {
	if l == nil || id == "" {
		return toolMeta{}
	}
	return l.Entries[id]
}

func (l *toolLedger) seen(id string) bool {
	if l == nil {
		return false
	}
	_, ok := l.Entries[id]
	return ok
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
		if !json.Valid([]byte(trimmed)) {
			return nil
		}
		raw = json.RawMessage(trimmed)
	}
	var compacted bytes.Buffer
	if json.Compact(&compacted, raw) != nil {
		return nil
	}
	return compacted.Bytes()
}

func toolPaths(input json.RawMessage) []string {
	object, ok := decodeObject(input)
	if !ok {
		return nil
	}
	var paths []string
	for _, key := range []string{
		"file_path", "filePath", "path", "notebook_path", "notebookPath",
		"file", "target_file", "targetFile", "filepath",
	} {
		if value := fieldString(object, key); value != "" {
			paths = append(paths, value)
		}
	}
	for _, key := range []string{"files", "paths", "file_paths"} {
		raw := fieldRaw(object, key)
		if len(raw) == 0 {
			continue
		}
		var many []string
		if json.Unmarshal(raw, &many) == nil {
			paths = append(paths, many...)
			continue
		}
		var one string
		if json.Unmarshal(raw, &one) == nil && one != "" {
			paths = append(paths, one)
		}
	}
	if len(paths) > maxToolTargets {
		paths = paths[:maxToolTargets]
	}
	return paths
}

func timestampFromAny(raw json.RawMessage) time.Time {
	if len(raw) == 0 {
		return time.Time{}
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		if parsed, err := time.Parse(time.RFC3339Nano, text); err == nil {
			return parsed.UTC()
		}
		return time.Time{}
	}
	var millis int64
	if json.Unmarshal(raw, &millis) == nil && millis > 0 {
		if millis > 1e12 {
			return time.UnixMilli(millis).UTC()
		}
		return time.Unix(millis, 0).UTC()
	}
	return time.Time{}
}

func readHead(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("not a regular file: %s", path)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() {
		if err == nil {
			err = errors.New("not a regular file")
		}
		return nil, err
	}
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
