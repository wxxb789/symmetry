package harnesssync

import (
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"runtime"
	"testing"
)

// mixedArtifact is a user+team settings.json owning only keys.
func mixedArtifact(fragment string, keys ...string) Artifact {
	artifact := textArtifact("settings", ArtifactRule, "settings.json", fragment)
	artifact.MixedConfig, artifact.ManagedKeys = true, keys
	return artifact
}

const (
	userSettings = `{"apiKey":"sk-user-secret","a.b":"literal","teamHarness":{"own":"mine","enabled":false}}`
	teamFragment = `{"teamHarness":{"enabled":true,"timeout":30}}`
)

type mergeScenario struct {
	engine   *Engine
	revision BundleRevision
}

func newMergeScenario(t *testing.T) *mergeScenario {
	t.Helper()
	engine := newEngine(t)
	write(t, engine.path("settings.json"), userSettings)
	return &mergeScenario{engine, sealed(t, "rev-1", 1, mixedArtifact(teamFragment, "teamHarness.enabled", "teamHarness.timeout"))}
}

func proposalFor(t *testing.T, engine *Engine, revision BundleRevision) MergeProposal {
	t.Helper()
	action := actionFor(t, mustPlan(t, engine, revision, NewManagedState()), "settings")
	if action.Action != ActionMergeRequired {
		t.Fatalf("action = %s (%s), want merge_required", action.Action, action.Reason)
	}
	return *action.Merge
}

type patch struct {
	Set    map[string]any `json:"set"`
	Delete []string       `json:"delete"`
}

func decodePatch(t *testing.T, proposal MergeProposal) patch {
	t.Helper()
	var decoded patch
	if err := json.Unmarshal(proposal.ManagedPatch, &decoded); err != nil {
		t.Fatal(err)
	}
	return decoded
}

func TestMixedConfigIsProposedNeverAutoWritten(t *testing.T) {
	t.Parallel()
	s := newMergeScenario(t)
	first, second := proposalFor(t, s.engine, s.revision), proposalFor(t, s.engine, s.revision)
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("proposal is not deterministic:\n%+v\n%+v", first, second)
	}
	want := patch{Set: map[string]any{"teamHarness.enabled": true, "teamHarness.timeout": float64(30)}}
	if got := decodePatch(t, first); !reflect.DeepEqual(got, want) {
		t.Fatalf("patch = %+v, want %+v", got, want)
	}
	result, err := s.engine.Apply(s.revision, mustPlan(t, s.engine, s.revision, NewManagedState()), NewManagedState())
	if err != nil || len(result.Skipped) != 1 {
		t.Fatalf("Apply = %+v, %v; want the mixed config skipped", result, err)
	}
	assertContent(t, s.engine.path("settings.json"), userSettings)
}

func TestApplyMergeKeepsUnmanagedSettings(t *testing.T) {
	t.Parallel()
	s := newMergeScenario(t)
	proposal := proposalFor(t, s.engine, s.revision)
	expectedSHA, previewed, err := s.engine.PreviewMergeResult(s.revision, proposal, NewManagedState())
	if err != nil {
		t.Fatalf("PreviewMergeResult: %v", err)
	}
	assertContent(t, s.engine.path("settings.json"), userSettings)
	result, err := s.engine.ApplyMerge(s.revision, proposal, NewManagedState())
	if err != nil || len(result.Applied) != 1 || result.Applied[0].Action != ActionMerged {
		t.Fatalf("ApplyMerge = %+v, %v", result, err)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(read(t, s.engine.path("settings.json"))), &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"apiKey": "sk-user-secret", "a.b": "literal",
		"teamHarness": map[string]any{"own": "mine", "enabled": true, "timeout": float64(30)},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("merged = %v, want %v", got, want)
	}
	if runtime.GOOS != "windows" {
		if info, err := os.Stat(s.engine.path("settings.json")); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("mode = %v, %v; want the private 0600 kept", info.Mode(), err)
		}
	}
	if _, ok := result.State.ProvenanceFor("settings", "settings.json"); !ok {
		t.Fatal("no provenance recorded")
	}
	if digest, err := s.engine.ReadManagedFileSHA256("settings.json"); err != nil || digest != expectedSHA {
		t.Fatalf("post-image = %s, %v; previewed %s", digest, err, expectedSHA)
	}
	if !reflect.DeepEqual(result.State, previewed) {
		t.Fatalf("state %+v differs from the preview %+v", result.State, previewed)
	}
	assertActions(t, mustPlan(t, s.engine, s.revision, result.State), ActionNoop)
	if report, err := s.engine.Drift(s.revision, result.State); err != nil || !report.Clean() {
		t.Fatalf("Drift = %+v, %v; want clean", report, err)
	}
}

func TestApplyMergeRejectsStaleProposal(t *testing.T) {
	t.Parallel()
	s := newMergeScenario(t)
	proposal := proposalFor(t, s.engine, s.revision)
	other := sealed(t, "rev-2", 1, s.revision.Artifacts...)
	if _, err := s.engine.ApplyMerge(other, proposal, NewManagedState()); !errors.Is(err, ErrStaleMergeProposal) {
		t.Fatalf("other revision error = %v, want ErrStaleMergeProposal", err)
	}
	tampered := proposal
	tampered.ManagedPatch = []byte(`{"set":{}}`)
	if _, err := s.engine.ApplyMerge(s.revision, tampered, NewManagedState()); !errors.Is(err, ErrStaleMergeProposal) {
		t.Fatalf("tampered patch error = %v, want ErrStaleMergeProposal", err)
	}
	write(t, s.engine.path("settings.json"), `{"edited":true}`)
	if _, err := s.engine.ApplyMerge(s.revision, proposal, NewManagedState()); !errors.Is(err, ErrStaleMergeProposal) {
		t.Fatalf("changed base error = %v, want ErrStaleMergeProposal", err)
	}
	assertContent(t, s.engine.path("settings.json"), `{"edited":true}`)
}

// The publish step for a file that was absent when read must not overwrite one
// created in the meantime.
func TestMixedConfigCreationIsExclusive(t *testing.T) {
	t.Parallel()
	engine := newEngine(t)
	write(t, engine.path("settings.json"), "concurrent")
	root, err := engine.managedRoot()
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	err = writeMixedConfigAtomically(root, "settings.json", []byte("{}"), 0o600, false)
	if !errors.Is(err, ErrUnmanagedCollision) {
		t.Fatalf("error = %v, want ErrUnmanagedCollision", err)
	}
	assertContent(t, engine.path("settings.json"), "concurrent")
}

func TestUnmanagedScalarAncestorIsAConflict(t *testing.T) {
	t.Parallel()
	s := newMergeScenario(t)
	write(t, s.engine.path("settings.json"), `{"teamHarness":"user string"}`)
	assertActions(t, mustPlan(t, s.engine, s.revision, NewManagedState()), ActionConflict)
	assertContent(t, s.engine.path("settings.json"), `{"teamHarness":"user string"}`)
}

func TestMergeDeletesDroppedManagedKey(t *testing.T) {
	t.Parallel()
	engine := newEngine(t)
	artifact := mixedArtifact(`{"teamHarness":{"url":"x"}}`, "teamHarness.url")
	artifact.CredentialReferences = map[string]string{"teamHarness.url": "cred-1"}
	first := sealed(t, "rev-1", 1, artifact)
	merged, err := engine.ApplyMerge(first, proposalFor(t, engine, first), NewManagedState())
	if err != nil {
		t.Fatal(err)
	}
	if len(merged.State.ManagedValues["settings.json"]) != 1 || len(merged.State.CredentialReferences["settings.json"]) != 1 {
		t.Fatalf("state = %+v, want one managed value and reference", merged.State)
	}
	second := sealed(t, "rev-2", 2, mixedArtifact(`{}`, "teamHarness.url"))
	proposal := proposalFor(t, engine, second)
	if got := decodePatch(t, proposal); !reflect.DeepEqual(got.Delete, []string{"teamHarness.url"}) || len(got.Set) != 0 {
		t.Fatalf("patch = %+v, want only the deletion", got)
	}
	result, err := engine.ApplyMerge(second, proposal, merged.State)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.State.ManagedValues) != 0 || len(result.State.CredentialReferences) != 0 {
		t.Fatalf("state still holds the deleted key: %+v", result.State)
	}
}

func TestRecoverMergedStateIsBoundToRevisionAndPostImage(t *testing.T) {
	t.Parallel()
	s := newMergeScenario(t)
	proposal := proposalFor(t, s.engine, s.revision)
	expectedSHA, previewed, err := s.engine.PreviewMergeResult(s.revision, proposal, NewManagedState())
	if err != nil {
		t.Fatal(err)
	}
	// Before the write, the file does not match the expected post-image.
	if _, err := s.engine.RecoverMergedManagedState(s.revision, proposal, NewManagedState(), expectedSHA); !errors.Is(err, ErrStaleMergeProposal) {
		t.Fatalf("unwritten file error = %v, want ErrStaleMergeProposal", err)
	}
	if _, err := s.engine.ApplyMerge(s.revision, proposal, NewManagedState()); err != nil {
		t.Fatal(err)
	}
	other := sealed(t, "rev-2", 1, s.revision.Artifacts...)
	for name, attempt := range map[string]struct {
		revision BundleRevision
		sha      string
	}{"other revision": {other, expectedSHA}, "no digest": {s.revision, ""}} {
		if _, err := s.engine.RecoverMergedManagedState(attempt.revision, proposal, NewManagedState(), attempt.sha); !errors.Is(err, ErrStaleMergeProposal) {
			t.Fatalf("%s: error = %v, want ErrStaleMergeProposal", name, err)
		}
	}
	recovered, err := s.engine.RecoverMergedManagedState(s.revision, proposal, NewManagedState(), expectedSHA)
	if err != nil || !reflect.DeepEqual(recovered, previewed) {
		t.Fatalf("recovered = %+v, %v; want %+v", recovered, err, previewed)
	}
}
