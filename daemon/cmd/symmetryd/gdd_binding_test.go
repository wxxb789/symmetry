package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/harnesssync"
)

func TestStageCommandsReceiveFrozenCopiesOfTheirInputs(t *testing.T) {
	t.Parallel()
	f := newGddFixture(t)
	revision := cacheSealedBundle(t, f.rt.store, harnesssync.Artifact{
		ID: "rule-a", Kind: harnesssync.ArtifactRule, Scope: "team", TargetPath: ".agents/rules/team.md",
		Files: []harnesssync.ArtifactFile{{Path: "team.md", Mode: 0o644, Content: []byte("team rule\n")}},
	})
	f.bundleID = revision.ID
	policyPath := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(policyPath, []byte(gddPolicy), 0o600); err != nil {
		t.Fatal(err)
	}
	sr, _ := f.request("gates", map[string]any{"subject_commit_oid": f.repo.Head(t)})
	deps := f.deps()
	deps.checkPolicyBytes, deps.checkPolicyPath, deps.activeBundleRevID = nil, policyPath, ""
	ran := false
	deps.gateExec = func(_ context.Context, _ gddReadOnlyExec, _ string, binding gddStageBinding) (map[string]any, error) {
		ran = true
		frozen, err := os.ReadFile(binding.CheckPolicyPath)
		if err != nil || string(frozen) != gddPolicy || binding.CheckPolicyPath == policyPath {
			t.Errorf("policy copy %q = %q, %v", binding.CheckPolicyPath, frozen, err)
		}
		if info, err := os.Stat(binding.CheckPolicyPath); err != nil || info.Mode().Perm()&0o222 != 0 {
			t.Errorf("policy copy is writable: %v %v", info.Mode(), err)
		}
		if binding.BundleRevisionID != revision.ID || binding.BundleProjectionPath == "" {
			t.Errorf("bundle binding = %+v", binding)
		}
		for _, want := range []string{
			"SYMMETRY_FROZEN_CHECK_POLICY_PATH=" + binding.CheckPolicyPath,
			"SYMMETRY_FROZEN_BUNDLE_REVISION_ID=" + revision.ID,
			"SYMMETRY_FROZEN_BUNDLE_PROJECTION_PATH=" + binding.BundleProjectionPath,
		} {
			if !slices.Contains(binding.Env(), want) {
				t.Errorf("env lacks %s", want)
			}
		}
		return map[string]any{"passed": true, "outcome": "passed"}, nil
	}
	if err := executeGddStageRequest(testContext(t), f.rt, deps, sr); err != nil || !ran {
		t.Fatalf("stage: ran=%v %v", ran, err)
	}
}

func TestInputsMutatedDuringExecutionFailTheStage(t *testing.T) {
	t.Parallel()
	cases := map[string]func(policy, bundleFile string) error{
		"untouched":      func(string, string) error { return nil },
		"policy content": func(policy, _ string) error { return os.WriteFile(policy, []byte("x"), 0o600) },
		"policy removed": func(policy, _ string) error { return os.Remove(policy) },
		"bundle content": func(_, file string) error { return os.WriteFile(file, []byte("x"), 0o600) },
		"bundle mode":    func(_, file string) error { return os.Chmod(file, 0o400) },
		"bundle removed": func(_, file string) error { return os.Remove(file) },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			policy, bundle := filepath.Join(t.TempDir(), "policy"), t.TempDir()
			file := filepath.Join(bundle, "rule.md")
			for _, path := range []string{policy, file} {
				if err := os.WriteFile(path, []byte("frozen"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			digest, err := hashDirectoryContents(bundle)
			if err != nil {
				t.Fatal(err)
			}
			binding := gddStageBinding{
				CheckPolicyPath: policy, CheckPolicySHA256: sha256Hex([]byte("frozen")),
				BundleProjectionPath: bundle, BundleProjectionSHA256: digest,
			}
			if err := mutate(policy, file); err != nil {
				t.Fatal(err)
			}
			err = verifyPostExecutionInputs("gates", binding)
			if name == "untouched" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil {
				t.Fatal("mutation not detected")
			}
			if code := sanitizeStageFailureSummary("gates", err); code != "gates_integrity_failed" {
				t.Fatalf("failure_code = %s for %v", code, err)
			}
		})
	}
}
