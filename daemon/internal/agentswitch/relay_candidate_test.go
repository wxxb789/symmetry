package agentswitch

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/egress"
	"github.com/wxxb789/symmetry/daemon/internal/scrubber"
	"github.com/wxxb789/symmetry/daemon/internal/testkit/gitrepo"
)

// relayBundle stages the source worktree and exports its candidate bundle.
func relayBundle(t *testing.T, source gitrepo.Repo, opts RelayStageOptions) (RelayCandidate, string) {
	t.Helper()
	candidate, err := StageRelayCandidate(context.Background(), source.Dir, opts)
	if err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(t.TempDir(), "candidate.bundle")
	if err := ExportCandidateBundle(context.Background(), source.Dir, candidate, bundle); err != nil {
		t.Fatal(err)
	}
	return candidate, bundle
}

func entryPaths(candidate RelayCandidate) []string {
	paths := make([]string, len(candidate.Entries))
	for i, entry := range candidate.Entries {
		paths[i] = entry.Path
	}
	return paths
}

func TestRelayCandidateIsAnImmutableScannedSnapshot(t *testing.T) {
	t.Parallel()
	const enrolled = "enrolled-instance-credential-7f3a"
	source := gitrepo.New(t)
	source.Write(t, ".gitattributes", "*.txt text eol=crlf\n")
	source.Write(t, "crlf.txt", "kept\r\nas-is\r\n")
	source.Write(t, "detected.txt", "ghp_0123456789abcdefghijklmnopqrstuvwxyz\n")
	source.Write(t, "enrolled.txt", enrolled+"\n")
	boundary := egress.New(scrubber.NewRegistry())
	if err := boundary.Register([]string{enrolled}); err != nil {
		t.Fatal(err)
	}
	staged, err := StageRelayCandidate(context.Background(), source.Dir, RelayStageOptions{Boundary: boundary})
	if err != nil {
		t.Fatal(err)
	}

	if want := []string{".gitattributes", "README.md", "crlf.txt"}; !slices.Equal(entryPaths(staged), want) {
		t.Fatalf("entries = %q, want %q", entryPaths(staged), want)
	}
	if want := []string{"detected.txt", "enrolled.txt"}; !slices.Equal(staged.ExcludedPaths, want) {
		t.Fatalf("excluded = %q, want %q", staged.ExcludedPaths, want)
	}

	source.Write(t, "crlf.txt", "edited after staging\n")
	bundle := filepath.Join(t.TempDir(), "candidate.bundle")
	if err := ExportCandidateBundle(context.Background(), source.Dir, staged, bundle); err != nil {
		t.Fatal(err)
	}
	destination := gitrepo.New(t)
	destination.Git(t, "fetch", "-q", bundle, "refs/symmetry-relay/"+staged.CandidateOID[:12])
	if parents := destination.Git(t, "rev-list", "--parents", "-n", "1", staged.CandidateOID); parents != staged.CandidateOID {
		t.Fatalf("candidate has history: %s", parents)
	}
	if content := destination.Git(t, "cat-file", "blob", staged.CandidateOID+":crlf.txt"); content != "kept\r\nas-is" {
		t.Fatalf("bundled content = %q", content)
	}
	if objects := destination.Git(t, "ls-tree", "-r", "--name-only", staged.CandidateOID); strings.Contains(objects, "detected") || strings.Contains(objects, "enrolled") {
		t.Fatalf("excluded files reached the destination: %s", objects)
	}
}

func TestEmptyRelayCandidateSerializesAnEmptyManifest(t *testing.T) {
	t.Parallel()
	candidate, err := StageRelayCandidate(context.Background(), gitrepo.New(t).Dir, RelayStageOptions{ExcludeGlobs: []string{"README.md"}})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(candidate)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"entries":[]`) || !strings.Contains(string(raw), `"total_bytes":0`) {
		t.Fatalf("candidate = %s", raw)
	}
}
