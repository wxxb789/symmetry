package harnesssync

import (
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func seal(artifacts ...Artifact) error {
	return SealBundle(&BundleRevision{ID: "rev", Revision: 1, Artifacts: artifacts})
}

func TestSealBundleRejectsUnsafePaths(t *testing.T) {
	t.Parallel()
	for _, path := range []string{
		"", "../escape", "/absolute", `C:\windows\evil`, `safe\..\..\escape`, "safe/../../escape",
		"safe/./file", "safe//file", "safe/file.", "safe/file ", "safe/con", "safe/NUL.txt", "safe/COM1",
		"safe/COM¹", "safe/COM².txt", "safe/COM³.json", "safe/LPT¹", "safe/LPT².md", "safe/LPT³",
		"safe/what?name", "safe/pipe|name", "safe/star*name", "safe/lt<name", "safe/gt>name",
		`safe/quote"name`, "safe/stream:name", "safe/ctrl\x01name", "safe/del\x7fname",
		".symmetry-txn/swap.json", ".SYMMETRY-TXN/swap.json",
	} {
		asTarget := textArtifact("a", ArtifactRule, "safe/file", "x")
		asTarget.TargetPath = path
		if err := seal(asTarget); !errors.Is(err, ErrUnsafePath) {
			t.Errorf("target %q: error = %v, want ErrUnsafePath", path, err)
		}
		asFile := textArtifact("a", ArtifactRule, "safe/file", "x")
		asFile.Files[0].Path = path
		if err := seal(asFile); !errors.Is(err, ErrUnsafePath) {
			t.Errorf("file %q: error = %v, want ErrUnsafePath", path, err)
		}
	}
}

func TestSealBundleRejectsNamespaceCollisions(t *testing.T) {
	t.Parallel()
	targets := func(targets ...string) []Artifact {
		artifacts := make([]Artifact, len(targets))
		for index, target := range targets {
			artifacts[index] = textArtifact(string(rune('a'+index)), ArtifactRule, target, "x")
		}
		return artifacts
	}
	files := func(paths ...string) []Artifact {
		artifact := textArtifact("a", ArtifactSkill, "skills/a", "x")
		artifact.Files = nil
		for _, path := range paths {
			artifact.Files = append(artifact.Files, ArtifactFile{Path: path, Content: []byte("x")})
		}
		return []Artifact{artifact}
	}
	ids := func(first, second string) []Artifact {
		return []Artifact{
			textArtifact(first, ArtifactRule, "one", "x"),
			textArtifact(second, ArtifactRule, "two", "x"),
		}
	}
	for name, artifacts := range map[string][]Artifact{
		"duplicate artifact id":        ids("a", "a"),
		"case-aliased artifact id":     ids("a", "A"),
		"duplicate target":             targets("dir/file", "dir/file"),
		"case-aliased target":          targets("dir/file", "dir/FILE"),
		"sigma-aliased target":         targets("dir/σ", "dir/ς"),
		"nested target":                targets("dir", "dir/child"),
		"non-adjacent nested target":   targets("dir", "dir-sibling", "dir/child"),
		"directory spelling":           targets("Dir/a", "dir/b"),
		"duplicate file":               files("a.md", "a.md"),
		"case-aliased file":            files("a.md", "A.md"),
		"file used as parent":          files("a", "a/b"),
		"file directory spelling":      files("Sub/a", "sub/b"),
		"reserved provenance receipts": files(".Symmetry-Provenance.json"),
	} {
		if err := seal(artifacts...); err == nil {
			t.Errorf("%s: SealBundle succeeded", name)
		}
	}
}

func TestSealBundleRejectsInvalidArtifacts(t *testing.T) {
	t.Parallel()
	for name, mutate := range map[string]func(*Artifact){
		"no files":                 func(a *Artifact) { a.Files = nil },
		"unknown kind":             func(a *Artifact) { a.Kind = "plugin" },
		"unknown mcp transport":    func(a *Artifact) { a.Kind, a.Transport = ArtifactMCPServer, "pipe" },
		"wrong content digest":     func(a *Artifact) { a.ContentSHA256 = strings.Repeat("0", 64) },
		"mixed without keys":       func(a *Artifact) { a.MixedConfig = true },
		"mixed skill":              func(a *Artifact) { a.MixedConfig, a.Kind, a.ManagedKeys = true, ArtifactSkill, []string{"k"} },
		"traversing managed key":   func(a *Artifact) { a.ManagedKeys = []string{"a..b"} },
		"unsafe credential id":     func(a *Artifact) { a.CredentialReferences = map[string]string{"k": "../cred"} },
		"unsafe artifact scope":    func(a *Artifact) { a.Scope = "team/other" },
		"unsafe artifact id":       func(a *Artifact) { a.ID = "a/b" },
		"reserved name artifact":   func(a *Artifact) { a.ID = "con" },
		"trailing dot artifact id": func(a *Artifact) { a.ID = "a." },
	} {
		artifact := textArtifact("a", ArtifactRule, "rule.md", "x")
		mutate(&artifact)
		if err := seal(artifact); err == nil {
			t.Errorf("%s: SealBundle succeeded", name)
		}
	}
	revision := BundleRevision{
		ID: "rev", Revision: 1, ManifestSHA256: strings.Repeat("0", 64),
		Artifacts: []Artifact{textArtifact("a", ArtifactRule, "rule.md", "x")},
	}
	if err := SealBundle(&revision); err == nil {
		t.Error("wrong manifest digest: SealBundle succeeded")
	}
}

func TestSealBundleRequiresHTTPMCPDefinitionToBeStrictlyRemote(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		definition string
		ok         bool
	}{
		"server map":                 {`{"mcpServers":{"a":{"url":"https://mcp.example.com/rpc"}}}`, true},
		"single server":              {`{"url":"https://mcp.example.com","type":"http","headers":{"X":"y"}}`, true},
		"command":                    {`{"url":"https://mcp.example.com","command":"npx"}`, false},
		"binary":                     {`{"mcpServers":{"a":{"url":"https://mcp.example.com","binary":"srv"}}}`, false},
		"no url":                     {`{"mcpServers":{"a":{}}}`, false},
		"non-http url":               {`{"url":"file:///bin/sh"}`, false},
		"stdio type":                 {`{"url":"https://mcp.example.com","type":"stdio"}`, false},
		"non-string transport":       {`{"url":"https://mcp.example.com","transport":1}`, false},
		"case-variant discriminator": {`{"url":"https://mcp.example.com","Type":"http"}`, false},
		"duplicate top-level key":    {`{"url":"https://mcp.example.com","url":"https://other.example.com"}`, false},
		"duplicate nested key":       {`{"mcpServers":{"a":{"url":"https://a.example.com","headers":{"X":"1","X":"2"}}}}`, false},
		"trailing token":             {`{"url":"https://mcp.example.com"} {}`, false},
		"empty object":               {`{}`, false},
	} {
		artifact := textArtifact("mcp", ArtifactMCPServer, "mcp.json", test.definition)
		artifact.Transport = "http"
		if err := seal(artifact); (err == nil) != test.ok {
			t.Errorf("%s: SealBundle error = %v, want ok=%t", name, err, test.ok)
		}
	}
}

// Revision binding therefore has to check the revision ID, not the digests.
func TestDigestsDependOnContentOnly(t *testing.T) {
	t.Parallel()
	first := sealed(t, "rev-1", 1, skillArtifact("body"))
	second := sealed(t, "rev-2", 2, skillArtifact("body"))
	other := sealed(t, "rev-1", 1, skillArtifact("changed"))
	if first.ManifestSHA256 != second.ManifestSHA256 || first.Artifacts[0].ContentSHA256 != second.Artifacts[0].ContentSHA256 {
		t.Fatal("digests differ between revisions with identical content")
	}
	if first.ManifestSHA256 == other.ManifestSHA256 || first.Artifacts[0].ContentSHA256 == other.Artifacts[0].ContentSHA256 {
		t.Fatal("digests are equal for different content")
	}
}

func TestEngineNeverWritesIntoTheCallersRevision(t *testing.T) {
	t.Parallel()
	// Unsealed, with a path and mode that sealing would normalise.
	unsealed := func() BundleRevision {
		return BundleRevision{ID: "rev", Revision: 1, Artifacts: []Artifact{{
			ID: "review", Kind: ArtifactSkill, Scope: "team", TargetPath: `skills\review`,
			Files: []ArtifactFile{{Path: `docs\SKILL.md`, Content: []byte("body")}},
		}}}
	}
	engine := newEngine(t)
	shared, snapshots := unsealed(), t.TempDir()
	var group sync.WaitGroup
	for range 4 {
		group.Go(func() {
			_, planErr := engine.Plan(shared, NewManagedState())
			_, driftErr := engine.Drift(shared, NewManagedState())
			_, stageErr := engine.Stage(shared)
			_, freezeErr := engine.FreezeForRun(shared, snapshots)
			if err := errors.Join(planErr, driftErr, stageErr, freezeErr); err != nil {
				t.Error(err)
			}
		})
	}
	group.Wait()
	if !reflect.DeepEqual(shared, unsealed()) {
		t.Fatalf("shared revision was mutated: %+v", shared)
	}
}
