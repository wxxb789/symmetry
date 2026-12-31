//go:build !windows

package proc_test

import (
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/proc"
)

func TestNilStdioIsTheNullDeviceNotAClosedDescriptor(t *testing.T) {
	t.Parallel()
	// Each step fails on a closed descriptor; cat also proves fd 0 is at EOF.
	tree, err := proc.StartTree(proc.Spec{Path: "/bin/sh", Args: []string{"-c", "cat && echo out && echo err >&2"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := tree.Wait(); err != nil {
		t.Fatalf("using nil stdio: %v", err)
	}
}
