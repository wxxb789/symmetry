package providers

import "github.com/wxxb789/symmetry/daemon/internal/collector"

func All() []collector.Provider {
	return []collector.Provider{
		Claude{},
		Codex{},
		PiFamily{KindName: "pi"},
		PiFamily{KindName: "omp"},
		PiFamily{KindName: "omo"},
		DSH{},
		OpenCode{},
	}
}
