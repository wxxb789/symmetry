package collector

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v5"
)

// P1-1: Relative HOME containing symlink-parent traversal (e.g. HOME=link/..
// where link -> enrolled-home/child) MUST resolve symlink components BEFORE
// collapsing ".." so the real enrolled-home directory is positively excluded
// in both live ad-hoc admission and cold rediscovery.
func TestR4RelativeHomePreservesSymlinkParents(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	homeRepo := filepath.Join(base, "enrolled-home")
	childDir := filepath.Join(homeRepo, "child")
	if err := os.MkdirAll(childDir, 0o755); err != nil {
		t.Fatal(err)
	}
	initTestGitRepo(t, homeRepo, "https://example.com/Team/HomeRepo.git")

	linkPath := filepath.Join(base, "link")
	if err := os.Symlink(childDir, linkPath); err != nil {
		t.Skipf("symlinks unavailable in this environment: %v", err)
	}

	auth, err := NewEnrolledAuthority([]Repository{{
		Slug: "Team/HomeRepo", OriginURL: "https://example.com/Team/HomeRepo",
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Baseline admission succeeds when HOME is unrelated.
	ref := SourceRef{Kind: "claude", SourceID: "claude:r4-rel-home-link", NativeSessionID: "s-r4-home-link", CWD: homeRepo}
	admitted, ok, err := auth.Authorize(ctx, ref)
	if err != nil || !ok {
		t.Fatalf("baseline admission failed: ok=%v err=%v", ok, err)
	}
	stageRef := OutboxAuthRef{
		Kind:             "claude",
		NativeSessionID:  "s-r4-home-link",
		AuthFingerprint:  admitted.AuthFingerprint,
		EnrollmentDigest: admitted.EnrollmentDigest,
		Binding:          admitted.binding(),
	}

	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(base); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	origHome := userHomeDirFn
	t.Cleanup(func() { userHomeDirFn = origHome })
	userHomeDirFn = func() (string, error) { return "link" + string(filepath.Separator) + "..", nil }

	resolvedHomeRepo, ok := resolveCanonicalExisting(homeRepo)
	if !ok {
		t.Fatalf("cannot canonicalize %s", homeRepo)
	}
	state, herr := checkAdHocCWDExclusion(resolvedHomeRepo)
	if herr != nil || state != cwdExclusionExcluded {
		t.Fatalf("checkAdHocCWDExclusion(enrolled-home) with HOME=link/.. = (%v, %v), want (cwdExclusionExcluded, nil)", state, herr)
	}

	if _, ok, err := auth.Authorize(ctx, ref); ok || err != nil {
		t.Fatalf("Authorize with HOME=link/.. = (ok=%v, err=%v), want (false, nil) excluded as $HOME", ok, err)
	}

	cold, err := NewEnrolledAuthority([]Repository{{
		Slug: "Team/HomeRepo", OriginURL: "https://example.com/Team/HomeRepo",
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	verdict, verr := cold.VerifyUnpinnedRediscovery(ctx, ref, stageRef)
	if verr != nil || verdict != OutboxAuthRevoked {
		t.Fatalf("cold rediscovery with HOME=link/.. = (%v, %v), want (OutboxAuthRevoked, nil)", verdict, verr)
	}
}

// P3: Optional seed coordinates explicitly set to JSON null MUST be rejected
// by DecodeBoundedArchiveIngestRequest, matching contracts/v2/archive-ingest-request.schema.json
// (integer >= 1 or omitted).
func TestR4ExplicitSeedNull(t *testing.T) {
	schemaPath := filepath.Join("..", "..", "..", "contracts", "v2", "archive-ingest-request.schema.json")
	schemaBytes, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatalf("read schema: %v", err)
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource("archive-ingest-request.schema.json", bytes.NewReader(schemaBytes)); err != nil {
		t.Fatal(err)
	}
	schema, err := compiler.Compile("archive-ingest-request.schema.json")
	if err != nil {
		t.Fatal(err)
	}

	validHash := strings.Repeat("b", 64)
	for _, tc := range []struct {
		name  string
		field string
	}{
		{name: "seeded_from_incarnation_seq_null", field: `"seeded_from_incarnation_seq":null`},
		{name: "seeded_up_to_turn_seq_null", field: `"seeded_up_to_turn_seq":null`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := fmt.Sprintf(`{
				"schema_version": %q,
				"batch_id": "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
				"instance_id": "11111111-2222-3333-4444-555555555555",
				"sessions": [{
					"native_session_id": "sess-seed-null",
					"harness_kind": "claude",
					"origin": "symmetry_run",
					"started_at": "2026-06-15T00:00:00Z",
					"last_activity_at": "2026-06-15T00:00:00Z",
					"seeded_from_session_id": "src-0",
					%s,
					"turns": [{
						"incarnation_seq": 1,
						"turn_seq": 1,
						"role": "user",
						"content_text": "hello",
						"content_sha256": %q
					}]
				}]
			}`, ArchiveIngestSchemaVersion, tc.field, validHash)

			comp, err := compressPayload([]byte(raw))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := DecodeBoundedArchiveIngestRequest(bytes.NewReader(comp)); err == nil || !errors.Is(err, ErrInvalidBatch) {
				t.Fatalf("DecodeBoundedArchiveIngestRequest accepted explicit null (%s): err=%v", tc.field, err)
			}
			var doc any
			if err := json.Unmarshal([]byte(raw), &doc); err != nil {
				t.Fatal(err)
			}
			if err := schema.Validate(doc); err == nil {
				t.Fatalf("expected Draft 7 schema to reject %s", tc.field)
			}
		})
	}
}
