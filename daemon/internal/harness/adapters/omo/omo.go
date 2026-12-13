// Package omo adapts the OMO CLI (`omo`).
package omo

import (
	"context"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
)

// New returns the OMO adapter.
func New() harness.Adapter { return Adapter{Spec: spec()} }

// Adapter is the OMO integration.
type Adapter struct{ harness.Spec }

func spec() harness.Spec {
	return harness.Spec{
		HarnessKind: harness.Omo,
		Binary:      "omo",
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

// Start launches OMO's JSONL RPC transport.
func (Adapter) Start(ctx context.Context, req harness.StartRequest, sink harness.EventSink) (harness.Session, error) {
	return harness.StartDeclared(ctx, Adapter{}, req, sink)
}

// Stdio reports OMO's documented JSONL RPC transport.
func (Adapter) Stdio() (harness.StdioConfig, error) {
	return harness.StdioConfig{Executable: "omo", Args: []string{"--mode", "rpc"}, StdinPipe: true}, nil
}
