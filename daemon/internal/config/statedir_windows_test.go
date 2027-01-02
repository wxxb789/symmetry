//go:build windows

package config_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"unsafe"

	"github.com/wxxb789/symmetry/daemon/internal/config"
	"golang.org/x/sys/windows"
)

func currentUser(t *testing.T) string {
	t.Helper()
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	return user.User.Sid.String()
}

// fileAllAccess is the access mask SDDL writes as "FA".
const fileAllAccess = 0x1f01ff

// ownerOnlyFullControl reports whether dacl's single ACE allows the current
// user full control, inherited by children.
func ownerOnlyFullControl(t *testing.T, dacl *windows.ACL) bool {
	t.Helper()
	var ace *windows.ACCESS_ALLOWED_ACE
	if err := windows.GetAce(dacl, 0, &ace); err != nil {
		t.Fatal(err)
	}
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	const inherit = windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE
	sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
	return ace.Header.AceType == windows.ACCESS_ALLOWED_ACE_TYPE && ace.Header.AceFlags&inherit == inherit &&
		ace.Mask == fileAllAccess && sid.Equals(user.User.Sid)
}

// grant replaces dir's DACL with full control for the current user plus ace.
func grant(t *testing.T, dir, ace string) {
	t.Helper()
	descriptor, err := windows.SecurityDescriptorFromString("D:P(A;OICI;FA;;;" + currentUser(t) + ")" + ace)
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := descriptor.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		t.Fatal(err)
	}
}

func TestEnsurePrivateStateDirCreatesProtectedOwnerOnlyDirectories(t *testing.T) {
	t.Parallel()
	parent := filepath.Join(t.TempDir(), "symmetry")
	if err := config.EnsurePrivateStateDir(filepath.Join(parent, "v2", "state.db")); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{parent, filepath.Join(parent, "v2")} {
		descriptor, err := windows.GetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			t.Fatal(err)
		}
		control, _, err := descriptor.Control()
		if err != nil {
			t.Fatal(err)
		}
		dacl, _, err := descriptor.DACL()
		if err != nil {
			t.Fatal(err)
		}
		// Compare the ACE's SID, not SDDL text: the runner's built-in Administrator
		// prints as the alias "LA" rather than its numeric SID.
		if control&windows.SE_DACL_PROTECTED == 0 || dacl.AceCount != 1 || !ownerOnlyFullControl(t, dacl) {
			t.Fatalf("%s DACL = %s, want one protected owner-only entry", dir, descriptor.String())
		}
	}
}

func TestEnsurePrivateStateDirJudgesWriteGrantsToOthers(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		ace     string
		refused string
	}{
		"Everyone write":                    {ace: "(A;OICI;FW;;;WD)", refused: "S-1-1-0"},
		"Authenticated Users modify":        {ace: "(A;OICI;0x1301bf;;;AU)", refused: "S-1-5-11"},
		"Users may add files":               {ace: "(A;;0x2;;;BU)", refused: "S-1-5-32-545"},
		"inherit-only write reaching files": {ace: "(A;OICIIO;GW;;;WD)", refused: "S-1-1-0"},
		"Everyone may change the DACL":      {ace: "(A;;WD;;;WD)", refused: "S-1-1-0"},
		"Everyone may delete children":      {ace: "(A;;0x40;;;WD)", refused: "S-1-1-0"},
		"Everyone read":                     {ace: "(A;OICI;FRFX;;;WD)"},
		"SYSTEM and Administrators full":    {ace: "(A;OICI;FA;;;SY)(A;OICI;FA;;;BA)"},
		"creator owner of new entries":      {ace: "(A;OICIIO;GA;;;CO)"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(t.TempDir(), "v2")
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			grant(t, dir, test.ace)
			err := config.EnsurePrivateStateDir(filepath.Join(dir, "state.db"))
			if test.refused == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), dir) || !strings.Contains(err.Error(), "SID "+test.refused) ||
				!strings.Contains(err.Error(), "icacls") {
				t.Fatalf("err = %v, want a refusal naming %s and %s", err, dir, test.refused)
			}
		})
	}
}

func TestEnsurePrivateStateDirRefusesAJunction(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	target := filepath.Join(root, "real")
	if err := config.EnsurePrivateStateDir(filepath.Join(target, "state.db")); err != nil {
		t.Fatal(err)
	}
	// Unlike a symlink, a junction needs no privilege to create.
	junction := filepath.Join(root, "v2")
	if output, err := exec.Command("cmd", "/c", "mklink", "/J", junction, target).CombinedOutput(); err != nil {
		t.Fatalf("create junction: %v: %s", err, output)
	}
	err := config.EnsurePrivateStateDir(filepath.Join(junction, "state.db"))
	if err == nil || !strings.Contains(err.Error(), junction+" is a reparse point") {
		t.Fatalf("err = %v, want the reparse point refusal", err)
	}
}

// An entry planted while the directory was writable outlives the repair of the
// directory's DACL, so each entry the daemon opens is judged on its own.
func TestEnsurePrivateStateDirRefusesPlantedEntries(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		plant   func(t *testing.T, dir string)
		refusal string
	}{
		"resident junction": {
			plant: func(t *testing.T, dir string) {
				target := t.TempDir()
				if output, err := exec.Command("cmd", "/c", "mklink", "/J", filepath.Join(dir, "resident"), target).CombinedOutput(); err != nil {
					t.Fatalf("create junction: %v: %s", err, output)
				}
			},
			refusal: "resident is a reparse point",
		},
		"hard-linked database": {
			plant: func(t *testing.T, dir string) {
				own := filepath.Join(t.TempDir(), "notes.txt")
				if err := os.WriteFile(own, []byte("mine"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Link(own, filepath.Join(dir, "state.db")); err != nil {
					t.Fatal(err)
				}
			},
			refusal: "state.db has 2 hard links",
		},
		"database others may write": {
			plant: func(t *testing.T, dir string) {
				path := filepath.Join(dir, "state.db-wal")
				if err := os.WriteFile(path, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				grant(t, path, "(A;;FW;;;WD)")
			},
			refusal: "state.db-wal grants write access",
		},
		"unrelated file is ignored": {
			plant: func(t *testing.T, dir string) {
				path := filepath.Join(dir, "notes.txt")
				if err := os.WriteFile(path, nil, 0o600); err != nil {
					t.Fatal(err)
				}
				grant(t, path, "(A;;FW;;;WD)")
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			statePath := filepath.Join(t.TempDir(), "v2", "state.db")
			if err := config.EnsurePrivateStateDir(statePath); err != nil {
				t.Fatal(err)
			}
			test.plant(t, filepath.Dir(statePath))
			err := config.EnsurePrivateStateDir(statePath)
			if test.refusal == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.refusal) || !strings.Contains(err.Error(), "remove it") {
				t.Fatalf("err = %v, want %q with a removal hint", err, test.refusal)
			}
		})
	}
}
