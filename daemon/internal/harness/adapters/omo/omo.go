// Package omo adapts the OMO CLI (`omo`).
package omo

import (
	"github.com/wxxb789/symmetry/daemon/internal/collector"
	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/pi"
)

// New returns the OMO adapter.
func New() harness.Adapter { return Adapter{Spec: spec()} }

// Adapter is the OMO integration.
type Adapter struct{ harness.Spec }

func spec() harness.Spec {
	return harness.Spec{
		HarnessKind: harness.Omo,
		Binary:      "omo",
		Transport:   &harness.StdioConfig{Args: []string{"--mode", "rpc"}, StdinPipe: true},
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

// Collector returns the OMO transcript collector provider. The pi-family
// transcript format is shared; only the harness kind and discovery home differ.
func Collector() collector.Provider { return pi.Collector("omo") }
