package native

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

const MaxHeadBytes = 1 << 20

// Discovered is the native identity a decoder's header classifier accepted.
type Discovered struct {
	NativeID       string
	OwnerSessionID string
	CWD            string
	GitBranch      string
	HarnessVersion string
	OK             bool
}

// AcceptFunc classifies one JSONL header line for one harness kind.
type AcceptFunc func(path string, head []byte) Discovered

// OpaqueSourceID derives the stable durable source key for one native path.
func OpaqueSourceID(kind, canonicalPath string) string {
	h := sha256Hex("source\x00" + kind + "\x00" + canonicalPath)
	return kind + ":" + h
}

// SourceIdentityKind seeds a kind's durable SourceRef.SourceID. A kind whose
// wire HarnessKind was renamed keeps the retired seed: reseeding it would look
// up no cursor, re-read the whole transcript from offset 0, and strand every
// staged batch under the previous key.
func SourceIdentityKind(kind string) string {
	if kind == "claude_code" {
		return "claude"
	}
	return kind
}

// WalkSources discovers every JSONL transcript under roots accepted by accept.
// Only regular files are considered and directories named .git/node_modules are
// skipped.
func WalkSources(
	ctx context.Context,
	kind string,
	roots []string,
	accept AcceptFunc,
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
		head, fileID, headerSHA, modTime, err := collector.ReadHeaderAndFileID(ctx, path, MaxHeadBytes)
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
		sourceID := OpaqueSourceID(SourceIdentityKind(kind), canonical)
		if _, ok := seen[sourceID]; ok {
			return
		}
		seen[sourceID] = struct{}{}
		ref := collector.SourceRef{
			Kind:                  kind,
			SourceID:              sourceID,
			Path:                  absolute,
			NativeSessionID:       match.NativeID,
			OwnerSessionID:        match.OwnerSessionID,
			CWD:                   match.CWD,
			GitBranch:             match.GitBranch,
			HarnessVersion:        match.HarnessVersion,
			DiscoveryFileID:       fileID,
			DiscoveryHeaderSHA256: headerSHA,
			ModifiedAt:            modTime,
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

// ReadHead reads the bounded first non-empty header line of path.
func ReadHead(ctx context.Context, path string) ([]byte, error) {
	head, _, _, _, err := collector.ReadHeaderAndFileID(ctx, path, MaxHeadBytes)
	return head, err
}

// ReadRecordAt reads one newline-terminated JSONL line starting at offset from
// path after checking expectedFileID (when non-empty). Decoders use it to
// reconstruct model/tool/deferred metadata from opaque continuation offsets
// without storing raw transcript text in durable cursor state.
func ReadRecordAt(path string, offset int64, expectedFileID string) ([]byte, error) {
	return collector.ReadRecordAt(path, offset, expectedFileID)
}

// DecodeContinuation unmarshals a decoder's opaque continuation into target.
func DecodeContinuation(cursor collector.SourceCursor, target any) bool {
	if len(cursor.Continuation) == 0 {
		return false
	}
	return json.Unmarshal(cursor.Continuation, target) == nil
}

// EncodeContinuation marshals a decoder's continuation state.
func EncodeContinuation(value any) json.RawMessage {
	if value == nil {
		return nil
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	return encoded
}

// NewCollectedSession seeds the authoritative session metadata of one source.
func NewCollectedSession(kind string, ref collector.SourceRef) *collector.CollectedSession {
	return &collector.CollectedSession{
		HarnessKind:     kind,
		HarnessVersion:  ref.HarnessVersion,
		NativeSessionID: ref.NativeSessionID,
		OwnerSessionID:  ref.OwnerSessionID,
		GitBranch:       ref.GitBranch,
	}
}

// RoleOf maps the two prose native roles.
func RoleOf(role string) (collector.Role, bool) {
	switch role {
	case "user":
		return collector.RoleUser, true
	case "assistant":
		return collector.RoleAssistant, true
	default:
		return "", false
	}
}

// FirstNonEmpty returns the first non-empty value.
func FirstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

// FamilyPathAllowed separates the pi/omp/omo transcript home directories.
func FamilyPathAllowed(kind, path string) bool {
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

// PathLooksLikeOpencode reports whether the path lives under an opencode home.
func PathLooksLikeOpencode(path string) bool {
	return strings.Contains(strings.ToLower(filepath.ToSlash(path)), "opencode")
}

// FallbackSessionID derives a native session id from the transcript filename.
func FallbackSessionID(path string) string {
	base := filepath.Base(path)
	return strings.TrimSuffix(base, filepath.Ext(base))
}

// Itoa is a compact decimal conversion for native identity construction.
func Itoa(value int) string { return strconv.Itoa(value) }
