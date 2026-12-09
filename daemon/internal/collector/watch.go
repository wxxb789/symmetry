package collector

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"github.com/fsnotify/fsnotify"
)

const maxWatchedDirectories = 4096

// HintWatcher turns per-directory fsnotify events into low-latency wakeups.
// The periodic authoritative rescan remains the source of truth: a missed
// event, an atomic rename, or a filesystem without native notifications only
// delays collection, never loses it.
type HintWatcher struct {
	watcher *fsnotify.Watcher
	hints   chan struct{}
	mu      sync.Mutex
	closed  bool
}

// NewHintWatcher starts a non-recursive fsnotify watcher over every directory
// currently beneath each root. Directories created later are added on the
// create event.
func NewHintWatcher(roots []string) (*HintWatcher, error) {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("collector: fsnotify unavailable: %w", err)
	}
	h := &HintWatcher{watcher: watcher, hints: make(chan struct{}, 1)}
	for _, root := range roots {
		if err := h.addTree(root); err != nil {
			_ = watcher.Close()
			return nil, err
		}
	}
	return h, nil
}

// Hints returns a coalescing wakeup channel.
func (h *HintWatcher) Hints() <-chan struct{} { return h.hints }

// Start pumps events until ctx is done or Close is called.
func (h *HintWatcher) Start(ctx context.Context) {
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case event, ok := <-h.watcher.Events:
				if !ok {
					return
				}
				if event.Op&fsnotify.Create != 0 {
					if info, err := os.Stat(event.Name); err == nil && info.IsDir() {
						_ = h.addTree(event.Name)
					}
				}
				if event.Op&(fsnotify.Create|fsnotify.Write|fsnotify.Rename|fsnotify.Remove) != 0 {
					h.signal()
				}
			case _, ok := <-h.watcher.Errors:
				if !ok {
					return
				}
			}
		}
	}()
}

// Close stops the watcher.
func (h *HintWatcher) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil
	}
	h.closed = true
	return h.watcher.Close()
}

func (h *HintWatcher) signal() {
	select {
	case h.hints <- struct{}{}:
	default:
	}
}

func (h *HintWatcher) addTree(root string) error {
	count := 0
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !entry.IsDir() {
			return nil
		}
		count++
		if count > maxWatchedDirectories {
			return filepath.SkipAll
		}
		if err := h.watcher.Add(path); err != nil {
			return nil
		}
		return nil
	})
}
