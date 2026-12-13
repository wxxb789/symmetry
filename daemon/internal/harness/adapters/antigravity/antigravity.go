// Package antigravity adapts the Antigravity CLI (`agy`).
package antigravity

import (
	"context"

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

// Start launches the Antigravity headless stream.
func (Adapter) Start(ctx context.Context, req harness.StartRequest, sink harness.EventSink) (harness.Session, error) {
	return harness.StartDeclared(ctx, Adapter{}, req, sink)
}

// Stdio reports the Antigravity headless stream.
func (Adapter) Stdio() (harness.StdioConfig, error) {
	return harness.StdioConfig{Executable: "agy", StdinPipe: true}, nil
}
