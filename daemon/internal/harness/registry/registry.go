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
		kind := adapter.Kind()
		if _, exists := index.byKind[kind]; exists {
			return nil, fmt.Errorf("registry: duplicate kind %q", kind)
		}
		index.byKind[kind] = adapter
		index.adapters = append(index.adapters, adapter)
		for _, name := range append([]string{adapter.Executable()}, adapter.Aliases()...) {
			key := normalize(name)
			if key == "" {
				continue
			}
			if existing, exists := index.byExecutable[key]; exists && existing.Kind() != kind {
				return nil, fmt.Errorf("registry: executable name %q collides between %q and %q", key, existing.Kind(), kind)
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

// Adapter resolves one canonical kind, including hidden fail-closed adapters.
func (registry *Registry) Adapter(kind harness.Kind) (harness.Adapter, bool) {
	adapter, ok := registry.byKind[kind]
	return adapter, ok
}

// ByExecutable resolves a binary name or path to its adapter.
func (registry *Registry) ByExecutable(name string) (harness.Adapter, bool) {
	adapter, ok := registry.byExecutable[normalize(name)]
	return adapter, ok
}

// Adapters returns every registered adapter in registration order.
func (registry *Registry) Adapters() []harness.Adapter {
	return append([]harness.Adapter(nil), registry.adapters...)
}

// Discoverable returns adapters that heartbeat discovery advertises.
func (registry *Registry) Discoverable() []harness.Adapter {
	out := make([]harness.Adapter, 0, len(registry.adapters))
	for _, adapter := range registry.adapters {
		if adapter.Discoverable() {
			out = append(out, adapter)
		}
	}
	return out
}

// Kinds returns discoverable kinds in registration order.
func (registry *Registry) Kinds() []harness.Kind {
	adapters := registry.Discoverable()
	kinds := make([]harness.Kind, 0, len(adapters))
	for _, adapter := range adapters {
		kinds = append(kinds, adapter.Kind())
	}
	return kinds
}

// Discover probes the requested adapters (all discoverable adapters when the
// caller names no candidates).
func (registry *Registry) Discover(ctx context.Context, options harness.Options) ([]harness.Report, error) {
	if len(options.Adapters) == 0 {
		options.Adapters = registry.Discoverable()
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
