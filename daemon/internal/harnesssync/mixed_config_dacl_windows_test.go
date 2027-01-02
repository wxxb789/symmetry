package harnesssync

import (
	"testing"

	"golang.org/x/sys/windows"
)

func daclOf(t *testing.T, path string) string {
	t.Helper()
	descriptor, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	return descriptor.String()
}

func canonicalSDDL(t *testing.T, sddl string) string {
	t.Helper()
	descriptor, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		t.Fatal(err)
	}
	return descriptor.String()
}

func TestMixedConfigDACL(t *testing.T) {
	t.Parallel()
	engine := newEngine(t)
	merge := func(id string, enabled string) {
		t.Helper()
		revision := sealed(t, id, 1, mixedArtifact(`{"teamHarness":{"enabled":`+enabled+`}}`, "teamHarness"))
		action := actionFor(t, mustPlan(t, engine, revision, NewManagedState()), "settings")
		if _, err := engine.ApplyMerge(revision, *action.Merge, NewManagedState()); err != nil {
			t.Fatalf("ApplyMerge: %v", err)
		}
	}
	path, sid := engine.path("settings.json"), currentUserSID(t)

	merge("rev-1", "true")
	// Round-trip the expectation through SDDL so a well-known SID prints under the same
	// alias as the file's DACL (a runner's built-in Administrator renders as "LA").
	ace := "(A;;FA;;;" + sid + ")"
	if got := daclOf(t, path); got != canonicalSDDL(t, "D:P"+ace) && got != canonicalSDDL(t, "D:PAI"+ace) {
		t.Fatalf("new file DACL = %s, want protected owner-only %s", got, ace)
	}

	// Distinct from the owner-only default: no execute, not full control.
	setProtectedDACL(t, path, "D:P(A;;0x17019f;;;"+sid+")")
	before := daclOf(t, path)
	merge("rev-2", "false")
	if after := daclOf(t, path); after != before {
		t.Fatalf("replacement changed the DACL: %s -> %s", before, after)
	}
}
