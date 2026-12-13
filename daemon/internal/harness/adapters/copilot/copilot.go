// Package copilot reserves the GitHub Copilot CLI adapter. Goal 0031 implements
// it; until then every operation fails closed and discovery never advertises it.
package copilot

import (
	"context"
	"fmt"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
)

// New returns the fail-closed Copilot placeholder.
func New() harness.Adapter { return Adapter{Spec: spec()} }

// Adapter is the unimplemented Copilot integration.
type Adapter struct{ harness.Spec }

func spec() harness.Spec {
	return harness.Spec{
		HarnessKind: harness.Copilot,
		Binary:      "copilot",
		Declared: harness.Capabilities{
			SteerMode:           harness.SteerUnsupported,
			ReadonlyEnforcement: harness.ReadonlyNone,
			UsageReporting:      harness.UsageUnknown,
		},
		Hidden: true,
	}
}

// Start fails closed until Goal 0031 implements the ACP/JSONL transport.
func (Adapter) Start(context.Context, harness.StartRequest, harness.EventSink) (harness.Session, error) {
	return nil, fmt.Errorf("%w: %s dispatch is unimplemented until Goal 0031", harness.ErrTransportUnavailable, harness.Copilot)
}

// Invocation fails closed until Goal 0031.
func (Adapter) Invocation(harness.InvocationRequest) (harness.Invocation, error) {
	return harness.Invocation{}, fmt.Errorf("%w: %s dispatch is unimplemented until Goal 0031", harness.ErrSeedUnverified, harness.Copilot)
}

// DispatchReady keeps Copilot fail-closed until Goal 0031.
func (Adapter) DispatchReady() error {
	return fmt.Errorf("harness %q dispatch is unimplemented until Goal 0031", harness.Copilot)
}

// Stdio stays unavailable until Goal 0031.
func (Adapter) Stdio() (harness.StdioConfig, error) {
	return harness.StdioConfig{}, fmt.Errorf("%w: %s dispatch is unimplemented until Goal 0031", harness.ErrTransportUnavailable, harness.Copilot)
}
