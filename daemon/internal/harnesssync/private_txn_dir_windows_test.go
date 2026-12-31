package harnesssync

import (
	"errors"
	"os"
	"testing"

	"golang.org/x/sys/windows"
)

func currentUserSID(t *testing.T) string {
	t.Helper()
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	return user.User.Sid.String()
}

// setProtectedDACL replaces path's DACL with the protected one in sddl.
func setProtectedDACL(t *testing.T, path, sddl string) {
	t.Helper()
	descriptor, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := descriptor.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		t.Fatal(err)
	}
}

// A conditional ACE is an allow grant under a different ACE type.
func TestTransactionDirectoryWithConditionalGrantIsRejected(t *testing.T) {
	t.Parallel()
	engine := newEngine(t)
	directory := engine.path(txnNamespaceDir)
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	setProtectedDACL(t, directory, "D:P(A;OICI;FA;;;"+currentUserSID(t)+")(XA;OICI;FA;;;WD;(1 == 1))")
	_, err := engine.Plan(sealed(t, "rev-1", 1, skillArtifact("body")), NewManagedState())
	if !errors.Is(err, ErrUnsafePath) {
		t.Fatalf("Plan error = %v, want ErrUnsafePath", err)
	}
}
