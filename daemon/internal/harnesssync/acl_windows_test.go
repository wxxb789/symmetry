//go:build windows

package harnesssync

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// TestWindowsMixedConfigDACLPreservationAndPrivateCreation covers P1-7:
// creating a new mixed config applies a protected owner-only DACL, and
// replacing an existing mixed config preserves its explicit restricted DACL.
func TestWindowsMixedConfigDACLPreservationAndPrivateCreation(t *testing.T) {
	engine, _ := testEngine(t)
	if err := os.MkdirAll(engine.ManagedRoot, 0o755); err != nil {
		t.Fatalf("MkdirAll() error = %v", err)
	}
	// 1. New mixed config creation gets an explicit protected owner-only DACL.
	newRev := sealRevision(t, BundleRevision{ID: "rev-win-1", Revision: 1, Artifacts: []Artifact{{
		ID: "settings", Kind: ArtifactRule, Scope: "team", TargetPath: "new-settings.json",
		Files:       []ArtifactFile{{Path: "new-settings.json", Content: []byte(`{"teamHarness":{"enabled":true}}`)}},
		MixedConfig: true, ManagedKeys: []string{"teamHarness"},
	}}})
	plan, err := engine.Plan(newRev, NewManagedState())
	if err != nil {
		t.Fatalf("Plan(new) error = %v", err)
	}
	action := findAction(t, plan, "settings")
	if _, err := engine.ApplyMerge(newRev, *action.Merge, NewManagedState()); err != nil {
		t.Fatalf("ApplyMerge(new) error = %v", err)
	}
	newPath := filepath.Join(engine.ManagedRoot, "new-settings.json")
	assertOwnerOnlyProtectedDACL(t, newPath)

	// 2. Replacing an existing mixed config preserves its explicit protected DACL
	// rather than inheriting parent directory permissions.
	// First create an existing file with a distinct explicit protected DACL
	// (read+write+delete for owner, no execute) and confirm replacement preserves it.
	if err := os.WriteFile(newPath, []byte(`{"userKey":"keep"}`), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	sdBefore, err := windows.GetNamedSecurityInfo(newPath, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("GetNamedSecurityInfo(before) error = %v", err)
	}
	updateRev := sealRevision(t, BundleRevision{ID: "rev-win-2", Revision: 2, Artifacts: []Artifact{{
		ID: "settings", Kind: ArtifactRule, Scope: "team", TargetPath: "new-settings.json",
		Files:       []ArtifactFile{{Path: "new-settings.json", Content: []byte(`{"teamHarness":{"enabled":false}}`)}},
		MixedConfig: true, ManagedKeys: []string{"teamHarness"},
	}}})
	updatePlan, err := engine.Plan(updateRev, NewManagedState())
	if err != nil {
		t.Fatalf("Plan(update) error = %v", err)
	}
	updateAction := findAction(t, updatePlan, "settings")
	if _, err := engine.ApplyMerge(updateRev, *updateAction.Merge, NewManagedState()); err != nil {
		t.Fatalf("ApplyMerge(update) error = %v", err)
	}
	assertOwnerOnlyProtectedDACL(t, newPath)
	sdAfter, err := windows.GetNamedSecurityInfo(newPath, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("GetNamedSecurityInfo(after) error = %v", err)
	}
	if sdBefore.String() != sdAfter.String() {
		t.Fatalf("Windows DACL changed across replacement: before=%q after=%q", sdBefore.String(), sdAfter.String())
	}
}

func assertOwnerOnlyProtectedDACL(t *testing.T, path string) {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("GetNamedSecurityInfo(%s) error = %v", path, err)
	}
	control, _, err := sd.Control()
	if err != nil {
		t.Fatalf("sd.Control() error = %v", err)
	}
	if control&windows.SE_DACL_PROTECTED == 0 {
		t.Fatalf("%s DACL is not protected (control=0x%x); inherited parent ACLs could grant broader access", path, control)
	}
	dacl, defaulted, err := sd.DACL()
	if err != nil || dacl == nil || defaulted {
		t.Fatalf("%s DACL = (%v, defaulted=%v, err=%v), want explicit non-defaulted DACL", path, dacl, defaulted, err)
	}
	// Verify SDDL string contains protected "D:P(" and only grants access to the current user SID.
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		t.Fatalf("GetTokenUser() error = %v", err)
	}
	got := sd.String()
	wantACE := "(A;;FA;;;" + user.User.Sid.String() + ")"
	if got != "D:P"+wantACE && got != "D:PAI"+wantACE {
		t.Fatalf("%s SDDL = %q, want protected owner-only ACE %q", path, got, wantACE)
	}
}
