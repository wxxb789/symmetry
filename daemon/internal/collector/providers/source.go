package providers

import (
	"bufio"
	"bytes"
	"context"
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

const maxHeadBytes = 1 << 20

type jsonObject map[string]json.RawMessage

type discovered struct {
	NativeID  string
	CWD       string
	GitBranch string
	OK        bool
}

type toolMeta struct {
	name  string
	paths []string
}

type acceptFunc func(path string, head []byte) discovered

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

func normalizeArguments(raw json.RawMessage) (string, json.RawMessage) {
	if len(raw) == 0 {
		return "", nil
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		trimmed := strings.TrimSpace(text)
		if json.Valid([]byte(trimmed)) && (strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[")) {
			return trimmed, json.RawMessage(trimmed)
		}
		return text, nil
	}
	return string(raw), raw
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
	file, err := os.Open(path)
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
	consider := func(path string) {
		if !strings.HasSuffix(strings.ToLower(path), ".jsonl") {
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
			Kind:             kind,
			SourceID:         sourceID,
			Path:             absolute,
			NativeSessionID:  match.NativeID,
			CWD:              match.CWD,
			GitBranch:        match.GitBranch,
			Origin:           originForPath(absolute),
			WorktreeToplevel: resolveWorktreeRoot(match.CWD),
			ModifiedAt:       modifiedAt,
		}
		collector.AttachSeedMarker(&ref, absolute)
		refs = append(refs, ref)
	}
	for _, root := range roots {
		if ctx.Err() != nil {
			return refs, ctx.Err()
		}
		info, err := os.Stat(root)
		if err != nil {
			if !os.IsNotExist(err) {
				errs = append(errs, err)
			}
			continue
		}
		if !info.IsDir() {
			consider(root)
			continue
		}
		walkErr := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if entry.IsDir() {
				switch entry.Name() {
				case ".git", "node_modules":
					return filepath.SkipDir
				}
				return nil
			}
			consider(path)
			return nil
		})
		if walkErr != nil && !errors.Is(walkErr, context.Canceled) && !errors.Is(walkErr, context.DeadlineExceeded) {
			errs = append(errs, walkErr)
		}
	}
	sort.Slice(refs, func(i, j int) bool { return refs[i].SourceID < refs[j].SourceID })
	return refs, errors.Join(errs...)
}

func resolveWorktreeRoot(cwd string) string {
	if cwd == "" || !filepath.IsAbs(cwd) {
		return ""
	}
	dir := filepath.Clean(cwd)
	for range 32 {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return ""
}

func parseJSONLSource(
	ctx context.Context,
	ref collector.SourceRef,
	cursor collector.SourceCursor,
	decode func([]collector.Record, collector.SourceRef) ([]collector.TurnDraft, *collector.CollectedSession),
) (collector.ParseDelta, error) {
	scan, err := collector.ScanJSONL(ctx, ref.Path, cursor)
	if err != nil {
		return collector.ParseDelta{}, err
	}
	drafts, session := decode(scan.Records, ref)
	delta := collector.DeltaFromScan(scan, drafts)
	delta.FallbackTime = session.StartedAt
	delta.Session = session
	return delta, nil
}

func newCollectedSession(kind string, ref collector.SourceRef) *collector.CollectedSession {
	return &collector.CollectedSession{
		HarnessKind:      kind,
		NativeSessionID:  ref.NativeSessionID,
		CWD:              ref.CWD,
		GitBranch:        ref.GitBranch,
		Origin:           ref.Origin,
		WorktreeToplevel: ref.WorktreeToplevel,
		Seed:             ref.Seed,
	}
}

func roleOf(role string) collector.Role {
	if role == "assistant" {
		return collector.RoleAssistant
	}
	return collector.RoleUser
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func originForPath(path string) collector.Origin {
	lower := strings.ToLower(filepath.ToSlash(path))
	if strings.Contains(lower, "/switch-staging/") || strings.Contains(lower, "/.symmetry/") ||
		strings.Contains(lower, "symmetry_run") {
		return collector.OriginSymmetryRun
	}
	return collector.OriginLocalAdhoc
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
