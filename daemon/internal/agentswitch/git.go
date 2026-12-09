package agentswitch

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/wxxb789/symmetry/daemon/internal/worktreeid"
)

// GitSnapshot is the post-stop worktree state captured before seeding.
type GitSnapshot struct {
	HEAD         string
	Branch       string
	Dirty        int
	Porcelain    string
	StatusSHA256 string
	DiffStat     string
	PatchPreview string
}

// GitStatus captures HEAD and dirty state using Goal 0012's hardened isolated
// `worktreeid.ReadOnlyGitHead` + `worktreeid.ReadOnlyGitStatus` + `ReadOnlyGitDiff`
// (New P1: never invokes unhardened raw `git status`).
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
	for _, entry := range strings.Split(string(statusBytes), "\x00") {
		if entry == "" {
			continue
		}
		dirty++
		lines = append(lines, entry)
	}

	diffPreview := ""
	if diffBytes, err := worktreeid.ReadOnlyGitDiff(ctx, identity.Toplevel); err == nil && len(diffBytes) > 0 {
		if len(diffBytes) > 4096 {
			diffBytes = diffBytes[:4096]
		}
		diffPreview = string(diffBytes)
	}

	return GitSnapshot{
		HEAD:         strings.TrimSpace(head),
		Branch:       branch,
		Dirty:        dirty,
		Porcelain:    strings.Join(lines, "\n"),
		StatusSHA256: hex.EncodeToString(sum[:]),
		DiffStat:     fmt.Sprintf("%d changed paths", dirty),
		PatchPreview: diffPreview,
	}, nil
}
