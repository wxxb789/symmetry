package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/claudecode"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
)

type recordingUploader struct {
	batches []collector.EncodedBatch
}

func (r *recordingUploader) Upload(_ context.Context, batch collector.EncodedBatch) error {
	r.batches = append(r.batches, batch)
	return nil
}

func symmetryAuthority(t *testing.T) collector.SourceAuthority {
	t.Helper()
	return collector.AuthorityFunc(func(_ context.Context, ref collector.SourceRef) (collector.Authorization, bool, error) {
		if ref.CWD == "" {
			return collector.Authorization{}, false, nil
		}
		return collector.Authorization{
			Origin: collector.OriginSymmetryRun, RepositorySlug: "symmetry", RunID: "run-1",
		}, true, nil
	})
}

func claudeLine(t *testing.T, cwd, uuid, role, text string) string {
	t.Helper()
	cwdJSON, err := json.Marshal(cwd)
	if err != nil {
		t.Fatal(err)
	}
	textJSON, err := json.Marshal(text)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf(
		`{"type":%q,"uuid":%q,"sessionId":"s1","cwd":%s,"gitBranch":"main","timestamp":"2026-01-01T00:00:00Z","message":{"role":%q,"content":%s}}`,
		role, uuid, cwdJSON, role, textJSON,
	)
}

func TestEngineRewriteKeepsEarlierIncarnationImmutable(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "sessions", "s1.jsonl")
	writeSession(t, path,
		claudeLine(t, root, "u1", "user", "original prompt"),
		claudeLine(t, root, "a1", "assistant", "original answer"),
	)
	uploader := &recordingUploader{}
	engine, err := collector.NewEngine(collector.EngineOptions{
		Providers: []collector.Provider{claudecode.Collector()},
		Roots:     []string{root},
		Authority: symmetryAuthority(t),
		Scrubber:  collector.ScrubberFunc{},
		Uploader:  uploader,
		Cursors:   collector.NewMemoryCursorStore(),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := engine.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if len(uploader.batches) != 1 {
		t.Fatalf("first sync batches = %d", len(uploader.batches))
	}
	firstPayload := append([]byte(nil), uploader.batches[0].Payload...)
	first, err := collector.DecodeBoundedIngestBatch(bytes.NewReader(firstPayload))
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Turns) != 2 || first.Turns[0].IncarnationSeq != 1 || first.Turns[1].TurnSeq != 2 {
		t.Fatalf("first batch = %#v", first.Turns)
	}

	writeSession(t, path, claudeLine(t, root, "u9", "user", "replacement"))
	if err := engine.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if len(uploader.batches) != 2 {
		t.Fatalf("rewrite batches = %d", len(uploader.batches))
	}
	second, err := collector.DecodeBoundedIngestBatch(bytes.NewReader(uploader.batches[1].Payload))
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Turns) != 1 || second.Turns[0].IncarnationSeq != 2 || second.Turns[0].TurnSeq != 1 {
		t.Fatalf("rewrite batch = %#v", second.Turns)
	}

	replayed, err := collector.DecodeBoundedIngestBatch(bytes.NewReader(firstPayload))
	if err != nil {
		t.Fatal(err)
	}
	if replayed.Turns[0].ContentText != "original prompt" ||
		replayed.Turns[1].ContentText != "original answer" ||
		replayed.Turns[0].IncarnationSeq != 1 {
		t.Fatalf("earlier incarnation mutated: %#v", replayed.Turns)
	}
}

func TestEngineCarriesAuthorityBindingIntoBatches(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "sessions", "s1.jsonl")
	writeSession(t, path, claudeLine(t, root, "u1", "user", "prompt"))
	uploader := &recordingUploader{}
	authority := collector.AuthorityFunc(func(_ context.Context, ref collector.SourceRef) (collector.Authorization, bool, error) {
		return collector.Authorization{
			Origin: collector.OriginLocalAdhoc, RepositorySlug: "team/symmetry", WorktreeRoot: root,
		}, true, nil
	})
	engine, err := collector.NewEngine(collector.EngineOptions{
		Providers: []collector.Provider{claudecode.Collector()},
		Roots:     []string{root},
		Authority: authority,
		Scrubber:  collector.ScrubberFunc{},
		Uploader:  uploader,
		Cursors:   collector.NewMemoryCursorStore(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(uploader.batches) != 1 {
		t.Fatalf("batches = %d", len(uploader.batches))
	}
	decoded, err := collector.DecodeBoundedIngestBatch(bytes.NewReader(uploader.batches[0].Payload))
	if err != nil {
		t.Fatal(err)
	}
	if decoded.Source.HarnessKind != "claude_code" || decoded.Source.NativeSessionID != "s1" ||
		decoded.Source.Origin != collector.OriginLocalAdhoc ||
		decoded.Source.GitBranch != "main" || decoded.Source.StartedAt.IsZero() {
		t.Fatalf("batch provenance = %#v", decoded.Source)
	}
}

func TestEnrolledAuthorityBindsOnlyEnrolledRemotes(t *testing.T) {
	base := t.TempDir()
	repo := filepath.Join(base, "repo")
	personal := filepath.Join(base, "personal")
	initGitRepo(t, repo, "https://example.com/team/symmetry.git")
	initGitRepo(t, personal, "https://example.com/lhan/private.git")
	authority, err := collector.NewEnrolledAuthority([]collector.Repository{{
		Slug: "team/symmetry", OriginURL: "https://example.com/team/symmetry",
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	authorization, ok, err := authority.Authorize(ctx, collector.SourceRef{SourceID: "s", CWD: repo})
	if err != nil || !ok {
		t.Fatalf("enrolled repository denied: %#v ok=%v err=%v", authorization, ok, err)
	}
	if authorization.Origin != collector.OriginLocalAdhoc || authorization.RepositorySlug != "team/symmetry" {
		t.Fatalf("authorization = %#v", authorization)
	}
	if _, ok, err := authority.Authorize(ctx, collector.SourceRef{SourceID: "p", CWD: personal}); ok || err != nil {
		t.Fatalf("unregistered personal repository authorized: ok=%v err=%v", ok, err)
	}
	if _, ok, _ := authority.Authorize(ctx, collector.SourceRef{SourceID: "h", CWD: base}); ok {
		t.Fatal("a directory with no checkout was authorized")
	}
	launched, err := collector.NewLaunchedManagedWorktree(ctx, collector.ManagedWorktree{
		RunID: "run-1", RepositorySlug: "team/symmetry", Path: repo,
		HarnessKind: "claude_code", NativeSessionID: "s1",
	})
	if err != nil {
		t.Fatal(err)
	}
	managed, err := collector.NewEnrolledAuthority([]collector.Repository{{
		Slug: "team/symmetry", OriginURL: "https://example.com/team/symmetry",
	}}, []collector.ManagedWorktree{launched})
	if err != nil {
		t.Fatal(err)
	}
	authorization, ok, err = managed.Authorize(ctx, collector.SourceRef{
		SourceID: "m", Kind: "claude_code", NativeSessionID: "s1", CWD: repo,
	})
	if err != nil || !ok || authorization.Origin != collector.OriginSymmetryRun || authorization.RunID != "run-1" {
		t.Fatalf("managed worktree binding = %#v ok=%v err=%v", authorization, ok, err)
	}
	// An unrelated ad-hoc session in the same managed directory must NOT get symmetry_run.
	adhoc, ok, err := managed.Authorize(ctx, collector.SourceRef{
		SourceID: "other", Kind: "claude_code", NativeSessionID: "ad-hoc-session", CWD: repo,
	})
	if err != nil || !ok || adhoc.Origin != collector.OriginLocalAdhoc || adhoc.RunID != "" {
		t.Fatalf("unrelated session granted managed authority: %#v ok=%v err=%v", adhoc, ok, err)
	}
}

func TestEngineSkipsSessionsFromUnenrolledCheckouts(t *testing.T) {
	base := t.TempDir()
	enrolled := filepath.Join(base, "enrolled")
	personal := filepath.Join(base, "personal")
	initGitRepo(t, enrolled, "https://example.com/team/symmetry.git")
	initGitRepo(t, personal, "https://example.com/lhan/private.git")
	writeSession(t, filepath.Join(enrolled, "sessions", "a.jsonl"), claudeLine(t, enrolled, "u1", "user", "team prompt"))
	writeSession(t, filepath.Join(personal, "sessions", "b.jsonl"), claudeLine(t, personal, "u2", "user", "personal prompt"))

	authority, err := collector.NewEnrolledAuthority([]collector.Repository{{
		Slug: "team/symmetry", OriginURL: "https://example.com/team/symmetry",
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	uploader := &recordingUploader{}
	engine, err := collector.NewEngine(collector.EngineOptions{
		Providers: []collector.Provider{claudecode.Collector()},
		Roots:     []string{base},
		Authority: authority,
		Scrubber:  collector.ScrubberFunc{},
		Uploader:  uploader,
		Cursors:   collector.NewMemoryCursorStore(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(uploader.batches) != 1 {
		t.Fatalf("batches = %d", len(uploader.batches))
	}
	decoded, err := collector.DecodeBoundedIngestBatch(bytes.NewReader(uploader.batches[0].Payload))
	if err != nil {
		t.Fatal(err)
	}
	if decoded.Turns[0].ContentText != "team prompt" {
		t.Fatalf("unbound session leaked: %#v", decoded.Turns)
	}
}

func TestEngineMalformedRecordIsReportedNotCommitted(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "sessions", "s1.jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	content := claudeLine(t, root, "u1", "user", "kept") + "\n" + `{"type":"user",` + "\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	var reported []error
	engine, err := collector.NewEngine(collector.EngineOptions{
		Providers: []collector.Provider{claudecode.Collector()},
		Roots:     []string{root},
		Authority: symmetryAuthority(t),
		Scrubber:  collector.ScrubberFunc{},
		Uploader:  &recordingUploader{},
		Cursors:   collector.NewMemoryCursorStore(),
		OnError:   func(err error) { reported = append(reported, err) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, err := range reported {
		if strings.Contains(err.Error(), "malformed") {
			found = true
		}
	}
	if !found {
		t.Fatalf("malformed record was silent: %#v", reported)
	}
}

func initGitRepo(t *testing.T, dir, originURL string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	run("init", "-q")
	run("remote", "add", "origin", originURL)
}
