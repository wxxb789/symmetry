// Package antigravity adapts the Antigravity CLI (`agy`).
package antigravity

import (
	"github.com/wxxb789/symmetry/daemon/internal/harness"
)

// New returns the Antigravity adapter.
func New() harness.Adapter { return Adapter{Spec: spec()} }

// Adapter is the Antigravity integration.
type Adapter struct{ harness.Spec }

func spec() harness.Spec {
	return harness.Spec{
		HarnessKind: harness.Antigravity,
		Binary:      "agy",
		Transport:   &harness.StdioConfig{StdinPipe: true},
		Declared: harness.Capabilities{
			StreamEvents:        true,
			Cancel:              true,
			SteerMode:           harness.SteerNextTurn,
			Resume:              true,
			ReadonlyEnforcement: harness.ReadonlyToolFlag,
			UsageReporting:      harness.UsageUnknown,
		},
	}
}
