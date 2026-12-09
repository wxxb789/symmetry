//go:build windows

package harnesssync

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// TestWindowsMixedConfigDACLPreservationAndPrivateCreation covers P1-7 & P3-1:
// creating a new mixed config applies a protected owner-only DACL, and
// replacing an existing mixed config preserves a genuinely distinct explicit
// restricted DACL (not the default full-control owner-only DACL).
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

	// 2. Install a genuinely distinct restricted protected DACL on the existing
	// file: owner has read+write+delete+read_control+write_dac (explicitly NO
	// FILE_EXECUTE / GENERIC_ALL) so an implementation that resets to default
	// owner-only GENERIC_ALL would fail this test.
	if err := os.WriteFile(newPath, []byte(`{"userKey":"keep"}`), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	installDistinctRestrictedDACL(t, newPath)
	sdOwnerDefault, err := ownerOnlySecurityDescriptor()
	if err != nil {
		t.Fatalf("ownerOnlySecurityDescriptor() error = %v", err)
	}
	sdBefore, err := windows.GetNamedSecurityInfo(newPath, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("GetNamedSecurityInfo(before) error = %v", err)
	}
	if sdBefore.String() == sdOwnerDefault.String() {
		t.Fatalf("test setup bug: restricted DACL %q is not distinct from default owner-only DACL", sdBefore.String())
	}
	controlBefore, _, err := sdBefore.Control()
	if err != nil {
		t.Fatalf("sdBefore.Control() error = %v", err)
	}
	if controlBefore&windows.SE_DACL_PROTECTED == 0 {
		t.Fatalf("restricted DACL before replacement is not protected (control=0x%x)", controlBefore)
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
	sdAfter, err := windows.GetNamedSecurityInfo(newPath, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("GetNamedSecurityInfo(after) error = %v", err)
	}
	controlAfter, _, err := sdAfter.Control()
	if err != nil {
		t.Fatalf("sdAfter.Control() error = %v", err)
	}
	if sdBefore.String() != sdAfter.String() {
		t.Fatalf("Windows DACL changed across replacement: before=%q after=%q", sdBefore.String(), sdAfter.String())
	}
	if (controlBefore & windows.SE_DACL_PROTECTED) != (controlAfter & windows.SE_DACL_PROTECTED) {
		t.Fatalf("Windows DACL protection control bit changed: before=0x%x after=0x%x", controlBefore, controlAfter)
	}
}

// installDistinctRestrictedDACL applies a protected DACL granting the current
// user only read+write+delete+control (no execute / no GENERIC_ALL).
func installDistinctRestrictedDACL(t *testing.T, path string) {
	t.Helper()
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		t.Fatalf("GetTokenUser() error = %v", err)
	}
	restrictedMask := windows.ACCESS_MASK(
		windows.FILE_GENERIC_READ |
			windows.FILE_GENERIC_WRITE |
			windows.DELETE |
			windows.READ_CONTROL |
			windows.WRITE_DAC,
	)
	entries := []windows.EXPLICIT_ACCESS{{
		AccessPermissions: restrictedMask,
		AccessMode:        windows.SET_ACCESS,
		Inheritance:       windows.NO_INHERITANCE,
		Trustee: windows.TRUSTEE{
			TrusteeForm:  windows.TRUSTEE_IS_SID,
			TrusteeType:  windows.TRUSTEE_IS_USER,
			TrusteeValue: windows.TrusteeValueFromSID(user.User.Sid),
		},
	}}
	dacl, err := windows.ACLFromEntries(entries, nil)
	if err != nil {
		t.Fatalf("ACLFromEntries() error = %v", err)
	}
	err = windows.SetNamedSecurityInfo(
		path,
		windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil,
		nil,
		dacl,
		nil,
	)
	if err != nil {
		t.Fatalf("SetNamedSecurityInfo() error = %v", err)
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
