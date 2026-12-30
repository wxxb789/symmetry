package main

import (
	"context"

	"github.com/wxxb789/symmetry/daemon/internal/execution"
)

// execution binds the Supervised Run lifecycle to this runtime's store, Control
// client, instance credential, outbox and mandatory scrubbing boundary.
func (r *daemonRuntime) execution() *execution.Engine {
	engine := &execution.Engine{
		Store:    r.store,
		Control:  r.client,
		Receipts: r.outbox(),
		Token:    r.token,
		Scrub:    r.scrubStructured,
	}
	if r.enrollment != nil {
		engine.InstanceID = r.instanceID()
		engine.EnrollmentScope = r.enrollment.Scope()
	}
	engine.PurgeRunEnv = func(runID, launchID string) error {
		return purgeStaleLaunchRunEnv(engine.EnrollmentScope, runID, launchID)
	}
	return engine
}

// settleSwitchStop is the outbox's hook for an accepted switch stop.
func (r *daemonRuntime) settleSwitchStop(ctx context.Context, switchID string, body []byte) error {
	return r.execution().SettleSwitchStop(ctx, switchID, body)
}
