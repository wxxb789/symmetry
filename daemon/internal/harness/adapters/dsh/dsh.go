// Package dsh adapts the DSH CLI (`dsh`).
package dsh

import (
	"context"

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

// Start launches DSH's headless JSONL stream.
func (Adapter) Start(ctx context.Context, req harness.StartRequest, sink harness.EventSink) (harness.Session, error) {
	return harness.StartDeclared(ctx, Adapter{}, req, sink)
}

// Stdio reports DSH's headless JSONL stream.
func (Adapter) Stdio() (harness.StdioConfig, error) {
	return harness.StdioConfig{Executable: "dsh", StdinPipe: true}, nil
}
