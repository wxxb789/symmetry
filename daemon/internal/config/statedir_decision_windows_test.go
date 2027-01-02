//go:build windows

package config

import (
	"fmt"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// A foreign owner cannot be set on disk without restore privilege, so the
// decision is exercised on descriptors.
func TestStateDirSecurityDecisionRefusesForeignOwnersAndOpenDACLs(t *testing.T) {
	t.Parallel()
	const me, other = "S-1-5-21-1-2-3-1001", "S-1-5-21-1-2-3-1002"
	user, err := windows.StringToSid(me)
	if err != nil {
		t.Fatal(err)
	}
	for name, test := range map[string]struct {
		sddl    string
		refusal string
	}{
		"own":            {sddl: "O:" + me + "D:P(A;;FA;;;" + me + ")"},
		"Administrators": {sddl: "O:BAD:P(A;;FA;;;" + me + ")"},
		"another user":   {sddl: "O:" + other + "D:P(A;;FA;;;" + me + ")", refusal: "owned by SID " + other},
		"SYSTEM":         {sddl: "O:SYD:P(A;;FA;;;" + me + ")", refusal: "owned by SID S-1-5-18"},
		"no owner":       {sddl: "D:P(A;;FA;;;" + me + ")", refusal: "no readable owner"},
		"no DACL":        {sddl: "O:" + me, refusal: "has no DACL"},
		"NULL DACL":      {sddl: "O:" + me + "D:NO_ACCESS_CONTROL", refusal: "has no DACL"},
		"conditional allow": {
			sddl:    "O:" + me + "D:P(XA;;FA;;;WD;(1 == 1))",
			refusal: "grants write access",
		},
		"unsupported entry type": {
			sddl:    "O:" + me + "D:P(OA;;CC;bf967aba-0de6-11d0-a285-00aa003049e2;;WD)",
			refusal: "unsupported DACL entry type 0x05",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			descriptor, err := windows.SecurityDescriptorFromString(test.sddl)
			if err != nil {
				t.Fatal(err)
			}
			err = checkSecurity(`C:\x`, false, descriptor, user)
			if test.refusal == "" && err != nil || test.refusal != "" && (err == nil || !strings.Contains(err.Error(), test.refusal)) {
				t.Fatalf("err = %v, want %q", err, test.refusal)
			}
		})
	}
}

// Each right that lets a principal change the directory, its entries or who may
// change them is refused on its own, so dropping one from writeAccess fails here.
func TestStateDirSecurityDecisionRefusesEachWriteRight(t *testing.T) {
	t.Parallel()
	const me = "S-1-5-21-1-2-3-1001"
	user, err := windows.StringToSid(me)
	if err != nil {
		t.Fatal(err)
	}
	for name, mask := range map[string]uint32{
		"FILE_WRITE_DATA":                     windows.FILE_WRITE_DATA,
		"FILE_APPEND_DATA (add subdirectory)": windows.FILE_APPEND_DATA,
		"FILE_WRITE_EA":                       windows.FILE_WRITE_EA,
		"FILE_WRITE_ATTRIBUTES":               windows.FILE_WRITE_ATTRIBUTES,
		"FILE_DELETE_CHILD":                   fileDeleteChild,
		"DELETE":                              windows.DELETE,
		"WRITE_DAC":                           windows.WRITE_DAC,
		"WRITE_OWNER":                         windows.WRITE_OWNER,
		"GENERIC_WRITE":                       windows.GENERIC_WRITE,
		"GENERIC_ALL":                         windows.GENERIC_ALL,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			descriptor, err := windows.SecurityDescriptorFromString(fmt.Sprintf("O:%sD:P(A;;FA;;;%s)(A;;0x%x;;;WD)", me, me, mask))
			if err != nil {
				t.Fatal(err)
			}
			if err := checkSecurity(`C:\x`, false, descriptor, user); err == nil || !strings.Contains(err.Error(), "SID S-1-1-0") {
				t.Fatalf("mask 0x%x: err = %v, want a refusal naming Everyone", mask, err)
			}
		})
	}
}
