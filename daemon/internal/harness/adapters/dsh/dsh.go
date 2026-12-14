// Package dsh adapts the DSH CLI (`dsh`).
package dsh

import (
	"github.com/wxxb789/symmetry/daemon/internal/harness"
)

// New returns the DSH adapter.
func New() harness.Adapter { return Adapter{Spec: spec()} }

// Adapter is the DSH integration.
type Adapter struct{ harness.Spec }

func spec() harness.Spec {
	return harness.Spec{
		HarnessKind: harness.Dsh,
		Binary:      "dsh",
		Transport:   &harness.StdioConfig{StdinPipe: true},
		Declared: harness.Capabilities{
			StreamEvents:        true,
			Cancel:              true,
			SteerMode:           harness.SteerUnsupported,
			Resume:              false,
			ReadonlyEnforcement: harness.ReadonlyToolFlag,
			UsageReporting:      harness.UsageUnknown,
		},
		CccName: "dsh",
	}
}
