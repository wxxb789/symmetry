// Package registry is the single registration table for coding-agent CLI
// adapters. Adding a harness means adding one adapter package and one entry in
// Default; no caller switch changes.
package registry

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	"github.com/wxxb789/symmetry/daemon/internal/harness"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/antigravity"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/claudecode"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/codex"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/copilot"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/dsh"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/omo"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/omp"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/opencode"
	"github.com/wxxb789/symmetry/daemon/internal/harness/adapters/pi"
)

// Registry is an immutable adapter table.
type Registry struct {
	adapters     []harness.Adapter
	byKind       map[harness.Kind]harness.Adapter
	byExecutable map[string]harness.Adapter
}

// New validates and indexes adapters.
func New(adapters ...harness.Adapter) (*Registry, error) {
	index := &Registry{
		adapters:     make([]harness.Adapter, 0, len(adapters)),
		byKind:       make(map[harness.Kind]harness.Adapter, len(adapters)),
		byExecutable: make(map[string]harness.Adapter, len(adapters)*2),
	}
	for _, adapter := range adapters {
		if adapter == nil {
			return nil, fmt.Errorf("registry: nil adapter")
		}
		spec := adapter.Describe()
		kind := spec.HarnessKind
		if _, exists := index.byKind[kind]; exists {
			return nil, fmt.Errorf("registry: duplicate kind %q", kind)
		}
		index.byKind[kind] = adapter
		index.adapters = append(index.adapters, adapter)
		for _, name := range append([]string{spec.Binary}, spec.AliasNames...) {
			key := normalize(name)
			if key == "" {
				continue
			}
			if existing, exists := index.byExecutable[key]; exists && existing.Describe().HarnessKind != kind {
				return nil, fmt.Errorf("registry: executable name %q collides between %q and %q", key, existing.Describe().HarnessKind, kind)
			}
			index.byExecutable[key] = adapter
		}
	}
	return index, nil
}

var (
	defaultOnce     sync.Once
	defaultRegistry *Registry
	defaultErr      error
)

// Default returns the one production registry. Every registered adapter is
// active; discovery and dispatch surfaces are adapter-owned.
func Default() *Registry {
	defaultOnce.Do(func() {
		defaultRegistry, defaultErr = New(
			claudecode.New(),
			codex.New(),
			omp.New(),
			pi.New(),
			omo.New(),
			opencode.New(),
			dsh.New(),
			antigravity.New(),
			copilot.New(),
		)
	})
	if defaultErr != nil {
		panic(defaultErr)
	}
	return defaultRegistry
}

// Adapter resolves one canonical kind.
func (registry *Registry) Adapter(kind harness.Kind) (harness.Adapter, bool) {
	adapter, ok := registry.byKind[kind]
	return adapter, ok
}

// ByExecutable resolves a binary name or path to its adapter.
func (registry *Registry) ByExecutable(name string) (harness.Adapter, bool) {
	adapter, ok := registry.byExecutable[normalize(name)]
	return adapter, ok
}

// Plan turns one caller command into the executable launch of the adapter that
// owns argv[0]. A binary no adapter owns is planned as an unverified command.
func (registry *Registry) Plan(request harness.LaunchRequest) (*harness.Launch, error) {
	var adapter harness.Adapter
	if len(request.Argv) > 0 {
		adapter, _ = registry.ByExecutable(request.Argv[0])
	}
	return harness.PlanLaunch(adapter, request)
}

// Discover probes the requested adapters (every registered adapter when the
// caller names none).
func (registry *Registry) Discover(ctx context.Context, options harness.Options) ([]harness.Report, error) {
	if len(options.Adapters) == 0 {
		options.Adapters = append([]harness.Adapter(nil), registry.adapters...)
	}
	return harness.Discover(ctx, options)
}

func normalize(name string) string {
	base := strings.ToLower(filepath.Base(strings.TrimSpace(name)))
	for _, extension := range []string{".exe", ".cmd", ".bat", ".sh"} {
		base = strings.TrimSuffix(base, extension)
	}
	return base
}
