package localipc

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

var pipeCount atomic.Int64

// pipeSerial returns a pipe name no other test or run uses.
func pipeSerial() string {
	return fmt.Sprintf(`%s%stest-%d-%d`, pipePrefix, pipeNamePrefix, os.Getpid(), pipeCount.Add(1))
}

func ownerAttributes(t *testing.T) *windows.SecurityAttributes {
	t.Helper()
	attributes, err := pipeSecurityAttributes()
	if err != nil {
		t.Fatal(err)
	}
	return attributes
}

func firstInstance(t *testing.T) windows.Handle {
	t.Helper()
	handle, err := createPipeInstance(pipeSerial(), ownerAttributes(t), true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = windows.CloseHandle(handle) })
	return handle
}

func TestPipeDACLAllowsOnlyTheCurrentUserAndSystem(t *testing.T) {
	t.Parallel()
	current, err := currentUserSID()
	if err != nil {
		t.Fatal(err)
	}
	sddl := pipeSDDL(current.String())
	if !strings.HasPrefix(sddl, "D:P") || !strings.Contains(sddl, "(A;;GA;;;"+current.String()+")") {
		t.Fatalf("SDDL %q is not protected or does not grant the current user", sddl)
	}

	descriptor, err := windows.GetSecurityInfo(firstInstance(t), windows.SE_KERNEL_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	control, _, err := descriptor.Control()
	if err != nil || control&windows.SE_DACL_PROTECTED == 0 {
		t.Fatalf("DACL control = %#x, %v; want a protected DACL", control, err)
	}
	dacl, defaulted, err := descriptor.DACL()
	if err != nil || defaulted || dacl == nil {
		t.Fatalf("no explicit DACL: defaulted=%v err=%v", defaulted, err)
	}
	var granted []string
	for index := range uint32(dacl.AceCount) {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, index, &ace); err != nil {
			t.Fatal(err)
		}
		granted = append(granted, (*windows.SID)(unsafe.Pointer(&ace.SidStart)).String())
	}
	want := []string{"S-1-5-18", current.String()}
	slices.Sort(granted)
	slices.Sort(want)
	if !slices.Equal(granted, want) {
		t.Fatalf("DACL grants %v, want exactly %v", granted, want)
	}
}

func TestPipeInstancesRejectRemoteClients(t *testing.T) {
	t.Parallel()
	var flags uint32
	if err := windows.GetNamedPipeInfo(firstInstance(t), &flags, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if flags&windows.PIPE_REJECT_REMOTE_CLIENTS == 0 {
		t.Fatalf("pipe flags %#x accept remote clients", flags)
	}
}

func TestASquattedPipeNameIsRefused(t *testing.T) {
	t.Parallel()
	name := pipeSerial()
	squatter, err := createPipeInstance(name, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(squatter)
	if listener, err := newPipeListener(name, ownerAttributes(t)); !errors.Is(err, ErrInUse) {
		t.Fatalf("listen on a squatted name = %v, %v; want ErrInUse", listener, err)
	}
}

func TestPeerMustResolveToTheCurrentUser(t *testing.T) {
	t.Parallel()
	if err := requireSameUser(uint32(os.Getpid())); err != nil {
		t.Errorf("current process rejected: %v", err)
	}
	if err := requireSameUser(0xfffffff0); !errors.Is(err, ErrPeerIdentity) {
		t.Errorf("unresolvable peer = %v, want ErrPeerIdentity", err)
	}
}
