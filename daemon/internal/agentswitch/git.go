package agentswitch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/worktreeid"
)

// GitSnapshot is the post-stop worktree state captured before seeding.
type GitSnapshot struct {
	HEAD          string
	Branch        string
	Dirty         int
	Porcelain     string
	StatusSHA256  string
	ContentSHA256 string
	DiffStat      string
	PatchPreview  string
}

// GitStatus captures HEAD and dirty state using Goal 0012's hardened isolated
// `worktreeid.ReadOnlyGitHead` + `worktreeid.ReadOnlyGitStatus` + `ReadOnlyGitDiff`,
// AND hashes actual working-tree file contents for every modified/untracked path
// plus HEAD OID so editing an already-dirty file ALWAYS changes ContentSHA256 (P1-11).
func GitStatus(ctx context.Context, dir string) (GitSnapshot, error) {
	identity, err := worktreeid.Resolve(ctx, dir)
	if err != nil {
		return GitSnapshot{}, err
	}
	head, branch, err := worktreeid.ReadOnlyGitHead(ctx, identity)
	if err != nil {
		return GitSnapshot{}, err
	}
	statusBytes, err := worktreeid.ReadOnlyGitStatus(ctx, identity.Toplevel)
	if err != nil {
		return GitSnapshot{}, err
	}

	sum := sha256.Sum256(statusBytes)
	dirty := 0
	var lines []string
	var changedPaths []string
	rawEntries := strings.Split(string(statusBytes), "\x00")
	for i := 0; i < len(rawEntries); i++ {
		entry := rawEntries[i]
		if entry == "" {
			continue
		}
		dirty++
		lines = append(lines, entry)
		if len(entry) >= 3 {
			xy := entry[:2]
			rel := entry[3:]
			if rel != "" {
				changedPaths = append(changedPaths, rel)
			}
			// Porcelain v1 -z emits a second NUL-terminated source path for renames/copies.
			if (xy[0] == 'R' || xy[0] == 'C' || xy[1] == 'R' || xy[1] == 'C') && i+1 < len(rawEntries) {
				i++
				if rawEntries[i] != "" {
					changedPaths = append(changedPaths, rawEntries[i])
				}
			}
		}
	}

	contentDigest, err := hashDirtyContents(identity.Toplevel, strings.TrimSpace(head), statusBytes, changedPaths)
	if err != nil {
		return GitSnapshot{}, fmt.Errorf("hash dirty worktree contents: %w", err)
	}

	diffPreview := ""
	if diffBytes, err := worktreeid.ReadOnlyGitDiff(ctx, identity.Toplevel); err == nil && len(diffBytes) > 0 {
		if len(diffBytes) > 4096 {
			diffBytes = diffBytes[:4096]
		}
		diffPreview = string(diffBytes)
	}

	return GitSnapshot{
		HEAD:          strings.TrimSpace(head),
		Branch:        branch,
		Dirty:         dirty,
		Porcelain:     strings.Join(lines, "\n"),
		StatusSHA256:  hex.EncodeToString(sum[:]),
		ContentSHA256: contentDigest,
		DiffStat:      fmt.Sprintf("%d changed paths", dirty),
		PatchPreview:  diffPreview,
	}, nil
}

// hashDirtyContents computes a deterministic SHA-256 over HEAD, porcelain status,
// and the exact on-disk file bytes (or symlink targets / directory trees for untracked
// directories) of every dirty/untracked path without following symlinks outside root (P1-11).
func hashDirtyContents(toplevel, head string, statusBytes []byte, paths []string) (string, error) {
	sort.Strings(paths)
	h := sha256.New()
	_, _ = h.Write([]byte("head:"))
	_, _ = h.Write([]byte(head))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(statusBytes)
	_, _ = h.Write([]byte{0})

	seen := make(map[string]struct{}, len(paths))
	var expand func(rel string) error
	expand = func(rel string) error {
		clean := filepath.Clean(filepath.FromSlash(rel))
		if clean == "." || clean == "" || strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
			return nil
		}
		slash := filepath.ToSlash(clean)
		if _, ok := seen[slash]; ok {
			return nil
		}
		seen[slash] = struct{}{}
		full := filepath.Join(toplevel, clean)
		info, err := os.Lstat(full)
		if err != nil {
			if os.IsNotExist(err) {
				_, _ = fmt.Fprintf(h, "deleted:%s\x00", slash)
				return nil
			}
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, _ := os.Readlink(full)
			_, _ = fmt.Fprintf(h, "symlink:%s:%s\x00", slash, target)
			return nil
		}
		if info.IsDir() {
			entries, err := os.ReadDir(full)
			if err != nil {
				return err
			}
			sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
			_, _ = fmt.Fprintf(h, "dir:%s\x00", slash)
			for _, e := range entries {
				if e.Name() == ".git" {
					continue
				}
				if err := expand(filepath.Join(clean, e.Name())); err != nil {
					return err
				}
			}
			return nil
		}
		f, err := os.Open(full)
		if err != nil {
			return err
		}
		defer f.Close()
		_, _ = fmt.Fprintf(h, "file:%s:%o:%d\x00", slash, info.Mode().Perm(), info.Size())
		if _, err := io.Copy(h, f); err != nil {
			return err
		}
		_, _ = h.Write([]byte{0})
		return nil
	}

	for _, p := range paths {
		if err := expand(p); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
