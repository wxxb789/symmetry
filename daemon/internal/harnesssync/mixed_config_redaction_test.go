package harnesssync

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

// propose builds a proposal from bytes alone.
func propose(t *testing.T, artifact Artifact, current string) MergeProposal {
	t.Helper()
	revision := sealed(t, "rev-1", 1, artifact)
	proposal, err := buildMergeProposal(revision, revision.Artifacts[0], []byte(current), time.Time{})
	if err != nil {
		t.Fatalf("buildMergeProposal: %v", err)
	}
	return proposal
}

// exported is everything about a proposal that can leave the daemon or be
// persisted.
func exported(t *testing.T, proposal MergeProposal) string {
	t.Helper()
	state := NewManagedState()
	state.setManagedValues(proposal.TargetPath, proposal.ManagedValues)
	state.setCredentialReferences(proposal.TargetPath, proposal.CredentialReferences)
	encodedState, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(proposal)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join([]string{proposal.UnifiedDiff, string(proposal.ManagedPatch), string(encodedState), string(encoded)}, "\n")
}

func secretProposal(t *testing.T) MergeProposal {
	t.Helper()
	artifact := mixedArtifact(`{"teamHarness":{"enabled":true,"apiKey":"sk-team-secret","token":"sk-ref-secret",
		"providers":{"sk-dynamic-name":"sk-dynamic-value"}}}`, "teamHarness")
	artifact.CredentialReferences = map[string]string{"teamHarness.token": "cred-1"}
	return propose(t, artifact, `{"sk-user-name":"sk-user-value","nested":{"inner":"sk-user-nested"},
		"teamHarness":{"apiKey":"sk-old-secret","sk-old-name":1}}`)
}

func TestProposalNeverExposesUnmanagedOrOpaqueContent(t *testing.T) {
	t.Parallel()
	proposal := secretProposal(t)
	out := exported(t, proposal)
	for _, forbidden := range []string{
		"sk-team-secret", "sk-ref-secret", "sk-dynamic", "sk-user", "sk-old", "nested", "inner", "providers", "apiKey",
	} {
		if strings.Contains(out, forbidden) {
			t.Errorf("exported proposal contains %q:\n%s", forbidden, out)
		}
	}
	for _, marker := range []string{unmanagedMask, sensitiveMask, opaqueKeyMask} {
		if !strings.Contains(proposal.UnifiedDiff, marker) {
			t.Errorf("diff lacks marker %s:\n%s", marker, proposal.UnifiedDiff)
		}
	}
	want := map[string]string{"teamHarness.token": "cred-1"}
	if !reflect.DeepEqual(proposal.CredentialReferences, want) {
		t.Errorf("references = %v, want %v", proposal.CredentialReferences, want)
	}
	if got := string(proposal.ManagedValues["teamHarness"]); got != `{"enabled":true,"token":{"team_credential_id":"cred-1"}}` {
		t.Errorf("durable value = %s", got)
	}
}

func TestProposalNeverRemovesUnmanagedKeys(t *testing.T) {
	t.Parallel()
	proposal := propose(t, mixedArtifact(teamFragment, "teamHarness.enabled", "teamHarness.timeout"), userSettings)
	for line := range strings.Lines(proposal.UnifiedDiff) {
		removed, ok := strings.CutPrefix(line, "-")
		// A removed marker may only be the same line gaining or losing a comma.
		if ok && strings.Contains(removed, unmanagedMask) && !strings.Contains(proposal.UnifiedDiff, "\n+"+strings.TrimRight(removed, ",\n")) {
			t.Errorf("diff removes unmanaged content: %q", line)
		}
	}
	patch := decodePatch(t, proposal)
	for key := range patch.Set {
		if key != "teamHarness.enabled" && key != "teamHarness.timeout" {
			t.Errorf("patch sets unmanaged key %q", key)
		}
	}
	if len(patch.Delete) != 0 {
		t.Errorf("patch deletes %v", patch.Delete)
	}
}

func TestOnlyPositivelyAdmittedScalarsArePlaintext(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		path     string
		value    string // JSON
		admitted bool
	}{
		{"teamHarness.url", `"https://api.openai.com"`, true},
		{"endpoint", `"https://api.anthropic.com/"`, true},
		{"teamHarness.url", `"http://api.openai.com"`, false},
		{"teamHarness.url", `"https://tenant-token.example.com"`, false},
		{"teamHarness.url", `"https://api.openai.com/v1/sk-secret"`, false},
		{"teamHarness.url", `"https://api.openai.com?key=secret"`, false},
		{"teamHarness.url", `"https://api.openai.com#secret"`, false},
		{"teamHarness.url", `"https://user:pass@api.openai.com"`, false},
		{"model", `"claude-sonnet-4"`, true},
		{"model", `"opaquelowercasesecret"`, false},
		{"model", `123456`, false},
		{"teamHarness.enabled", `true`, true},
		{"teamHarness.enabled", `"true"`, false},
		{"timeout", `3600000`, true},
		{"timeout", `3600001`, false},
		{"timeout", `-1`, false},
		{"timeout", `1.5`, false},
		{"timeout", `"30"`, false},
		{"retries", `20`, true},
		{"retries", `21`, false},
		{"mode", `"strict"`, true},
		{"mode", `"secret"`, false},
		{"theme", `"dark"`, true},
		{"transport", `"stdio"`, true},
		{"scope", `"team"`, true},
		{"level", `"debug"`, true},
		{"format", `"yaml"`, true},
		{"channel", `"beta"`, true},
		{"region", `"eu-west-1"`, true},
		{"region", `"secret-region-9"`, false},
		{"version", `"v1.2.3"`, true},
		{"version", `"1.2.3-sk-secret"`, false},
		{"version", `"12345.1"`, false},
		// Only the declared paths are schema, not any leaf with a known name.
		{"unknown.enabled", `true`, false},
		{"teamHarness.deep.enabled", `true`, false},
		{"teamHarness.description", `"text"`, false},
	} {
		decoder := json.NewDecoder(strings.NewReader(test.value))
		decoder.UseNumber()
		var value any
		if err := decoder.Decode(&value); err != nil {
			t.Fatal(err)
		}
		path := strings.Split(test.path, ".")
		shown := projectSafeValue(value, path, nil, nil, true)
		durable, stored := projectDurableValue(value, path, nil, nil)
		if test.admitted {
			if shown != value || !stored || durable != value {
				t.Errorf("%s=%s: shown %v, durable %v(%t); want admitted", test.path, test.value, shown, durable, stored)
			}
		} else if shown != sensitiveMask || stored {
			t.Errorf("%s=%s: shown %v, durable %v(%t); want redacted", test.path, test.value, shown, durable, stored)
		}
	}
}

func TestContainersAtScalarPathsAreRedactedWhole(t *testing.T) {
	t.Parallel()
	// Both sides hide their secrets in a container, under managed keys that are
	// the scalar itself and an ancestor of it.
	const desired = `{"teamHarness":{"mode":{"enabled":"sk-new"},"url":["sk-new-list"]}}`
	const current = `{"teamHarness":{"mode":["sk-old-list"],"url":{"version":"sk-old"}}}`
	for name, keys := range map[string][]string{
		"scalar keys":  {"teamHarness.mode", "teamHarness.url"},
		"ancestor key": {"teamHarness"},
	} {
		proposal := propose(t, mixedArtifact(desired, keys...), current)
		if out := exported(t, proposal); strings.Contains(out, "sk-") {
			t.Errorf("%s: secret exported:\n%s", name, out)
		}
		if len(proposal.ManagedValues) != 0 {
			t.Errorf("%s: durable values = %s", name, proposal.ManagedValues)
		}
	}
}

func TestNoManagedPathMayDescendThroughAScalar(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		key, reference string
		ok             bool
	}{
		"nested managed key":            {key: "teamHarness.timeout.secret"},
		"nested under root scalar":      {key: "mode.nested"},
		"nested credential reference":   {key: "teamHarness", reference: "teamHarness.url.token"},
		"reference on the scalar field": {key: "teamHarness", reference: "teamHarness.url", ok: true},
	} {
		artifact := mixedArtifact(`{}`, test.key)
		if test.reference != "" {
			artifact.CredentialReferences = map[string]string{test.reference: "cred-1"}
		}
		err := seal(artifact)
		if test.ok && err != nil || !test.ok && !errors.Is(err, ErrShapeConflict) {
			t.Errorf("%s: SealBundle error = %v", name, err)
		}
	}
	artifact := mixedArtifact(`{"teamHarness":{"url":"https://sk-secret.example.com"}}`, "teamHarness")
	artifact.CredentialReferences = map[string]string{"teamHarness.url": "cred-1"}
	patch := decodePatch(t, propose(t, artifact, ""))
	want := map[string]any{"url": map[string]any{credentialFieldName: "cred-1"}}
	if !reflect.DeepEqual(patch.Set["teamHarness"], want) {
		t.Errorf("patch = %v, want the reference substituted", patch.Set)
	}
}
