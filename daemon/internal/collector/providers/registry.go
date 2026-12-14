// Package providers composes the transcript collector sources owned by each
// harness adapter. This is the only per-CLI registration table: decoders,
// discovery classifiers, and native snapshots live in internal/harness/<kind>.
package providers

import (
	"github.com/wxxb789/symmetry/daemon/internal/collector"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/claudecode"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/codex"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/copilot"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/dsh"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/omo"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/omp"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/opencode"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/pi"
)

// All returns every transcript collector provider in registration order.
func All() []collector.Provider {
	return []collector.Provider{
		claudecode.Collector(),
		codex.Collector(),
		copilot.Collector(),
		pi.Collector("pi"),
		omp.Collector(),
		omo.Collector(),
		dsh.Collector(),
		opencode.Collector(),
	}
}
