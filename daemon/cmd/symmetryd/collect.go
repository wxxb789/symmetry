package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/collector"
	"github.com/wxxb789/symmetry/daemon/internal/collector/providers"
	"github.com/wxxb789/symmetry/daemon/internal/config"
	"github.com/wxxb789/symmetry/daemon/internal/egress"
	"github.com/wxxb789/symmetry/daemon/internal/state"
)

const defaultCollectorRescan = 30 * time.Second

type collectorOptions struct {
	Roots          []string
	Repositories   []collector.Repository
	Managed        []collector.ManagedWorktree
	DatabasePath   string
	RescanInterval time.Duration
	Once           bool
}

type collectorFileConfig struct {
	Roots            []string                `json:"roots"`
	Repositories     []collectorRepository   `json:"repositories"`
	ManagedWorktrees []collectorManagedEntry `json:"managed_worktrees"`
}

type collectorRepository struct {
	Slug         string `json:"slug"`
	OriginURL    string `json:"origin_url"`
	WorktreeRoot string `json:"worktree_root"`
}

type collectorManagedEntry struct {
	RunID           string                      `json:"run_id"`
	RepositorySlug  string                      `json:"repository_slug"`
	Path            string                      `json:"path"`
	HarnessKind     string                      `json:"harness_kind"`
	NativeSessionID string                      `json:"native_session_id"`
	Identity        *collector.PhysicalIdentity `json:"identity"`
}

func collectorRequested() bool {
	return os.Getenv("SYMMETRY_COLLECT_CONFIG") != "" || os.Getenv("SYMMETRY_COLLECT_ROOTS") != ""
}

func runCollect(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("collect", flag.ContinueOnError)
	statePath := flags.String("state", "", "state database path")
	collectorPath := flags.String("collector-state", "", "collector SQLite database path")
	configPath := flags.String("config", "", "collector JSON config path")
	roots := flags.String("roots", "", "session source roots (OS path list or comma separated)")
	interval := flags.Duration("interval", defaultCollectorRescan, "authoritative rescan interval")
	once := flags.Bool("once", false, "run one authoritative pass and exit")
	var repos []string
	flags.Func("repo", "enrolled repository as slug=origin_url[|worktree_root]", func(value string) error {
		repos = append(repos, value)
		return nil
	})
	if err := flags.Parse(args); err != nil {
		return err
	}

	loaded, err := config.Load()
	if err != nil {
		return err
	}
	if *statePath != "" {
		loaded.StatePath = *statePath
	}

	opts, err := collectorOptionsFromSources(ctx, *configPath, *roots, repos)
	if err != nil {
		return err
	}
	if *collectorPath != "" {
		opts.DatabasePath = *collectorPath
	}
	if opts.DatabasePath == "" {
		opts.DatabasePath = filepath.Join(filepath.Dir(loaded.StatePath), "collector.db")
	}
	if *interval > 0 {
		opts.RescanInterval = *interval
	}
	opts.Once = *once

	runtime, err := openRuntimeAt(ctx, loaded.StatePath)
	if err != nil {
		return err
	}
	defer runtime.close()

	return runCollectLoop(ctx, runtime, opts, stdout)
}

func runCollectLoop(ctx context.Context, runtime *daemonRuntime, opts collectorOptions, out io.Writer) error {
	engine, store, hints, err := buildCollector(ctx, runtime, opts)
	if err != nil {
		return err
	}
	defer func() {
		if hints != nil {
			_ = hints.Close()
		}
		_ = store.Close()
	}()

	interval := opts.RescanInterval
	if interval <= 0 {
		interval = defaultCollectorRescan
	}
	if opts.Once {
		if err := runtime.refreshScrubRegistry(); err != nil {
			fmt.Fprintf(out, "collector: scrub registry refresh failed: %v\n", err)
			return err
		}
		syncErr := engine.Sync(ctx)
		if ctx.Err() != nil {
			return nil
		}
		_, _ = store.Checkpoint(ctx)
		reportCollectorError(out, syncErr)
		return syncErr
	}

	// P2-1: Decouple authoritative discovery/staging from slow HTTP egress.
	// Discovery runs on the authoritative rescan ticker + fsnotify hints and
	// stages batches into SQLite; a dedicated upload worker drains pending
	// outbox stages independently so stalled uploads never starve discovery.
	uploadWake := make(chan struct{}, 1)
	signalUpload := func() {
		select {
		case uploadWake <- struct{}{}:
		default:
		}
	}

	var uploadWG sync.WaitGroup
	uploadWG.Add(1)
	go func() {
		defer uploadWG.Done()
		uploadTicker := time.NewTicker(interval)
		defer uploadTicker.Stop()
		backoff := time.Second
		for {
			uploadErr := engine.UploadPending(ctx)
			if ctx.Err() != nil {
				return
			}
			_, _ = store.Checkpoint(ctx)
			if errors.Is(uploadErr, collector.ErrDiskFull) {
				fmt.Fprintf(out, "collector: %v; backing off %s\n", uploadErr, backoff)
				if !sleepOrDone(ctx, backoff) {
					return
				}
				if backoff < time.Minute {
					backoff *= 2
				}
				continue
			}
			backoff = time.Second
			reportCollectorError(out, uploadErr)
			select {
			case <-ctx.Done():
				return
			case <-uploadWake:
			case <-uploadTicker.C:
			}
		}
	}()
	defer uploadWG.Wait()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	backoff := time.Second
	for {
		discoverErr := engine.DiscoverAndStage(ctx)
		if ctx.Err() != nil {
			return nil
		}
		signalUpload()
		_, _ = store.Checkpoint(ctx)

		if errors.Is(discoverErr, collector.ErrDiskFull) {
			fmt.Fprintf(out, "collector: %v; backing off %s\n", discoverErr, backoff)
			if !sleepOrDone(ctx, backoff) {
				return nil
			}
			if backoff < time.Minute {
				backoff *= 2
			}
			continue
		}
		backoff = time.Second
		reportCollectorError(out, discoverErr)

		var hint <-chan struct{}
		if hints != nil {
			hint = hints.Hints()
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		case <-hint:
		}
	}
}

func reportCollectorError(out io.Writer, err error) {
	if err == nil {
		return
	}
	switch {
	case errors.Is(err, collector.ErrUploadUnauthorized):
		fmt.Fprintf(out, "collector: auth failure (blocked pending re-auth/recovery): %v\n", err)
	case collector.IsTerminalReject(err):
		fmt.Fprintf(out, "collector: permanent batch rejection (blocked pending recovery): %v\n", err)
	case !collector.IsTransientUploadError(err):
		fmt.Fprintf(out, "collector: non-transient error: %v\n", err)
	default:
		fmt.Fprintf(out, "collector: %v\n", err)
	}
}

func buildCollector(ctx context.Context, runtime *daemonRuntime, opts collectorOptions) (*collector.Engine, *collector.SQLiteCursorStore, *collector.HintWatcher, error) {
	if len(opts.Roots) == 0 {
		return nil, nil, nil, errors.New("collect: at least one --roots or config root is required")
	}
	if len(opts.Repositories) == 0 {
		return nil, nil, nil, errors.New("collect: at least one --repo or config repository is required")
	}
	if err := runtime.refreshScrubRegistry(); err != nil {
		return nil, nil, nil, fmt.Errorf("collect: refresh scrub registry: %w", err)
	}

	managed := append([]collector.ManagedWorktree(nil), opts.Managed...)
	authority, err := collector.NewEnrolledAuthority(opts.Repositories, managed)
	if err != nil {
		return nil, nil, nil, err
	}
	if runtime.store != nil {
		reposCopy := append([]collector.Repository(nil), opts.Repositories...)
		storeRef := runtime.store
		authority.SetManagedLookup(func(lookupCtx context.Context, harnessKind, nativeSessionID, ownerSessionID string) ([]collector.ManagedWorktree, error) {
			return lookupManagedWorktreesFromStore(lookupCtx, storeRef, reposCopy, harnessKind, nativeSessionID, ownerSessionID)
		})
	}

	store, err := collector.OpenSQLiteCursorStore(opts.DatabasePath)
	if err != nil {
		return nil, nil, nil, err
	}

	uploader, err := collector.NewHTTPUploader(collector.HTTPUploaderOptions{
		BaseURL:       runtime.enrollment.ControlURL,
		InstanceToken: runtime.token,
	})
	if err != nil {
		_ = store.Close()
		return nil, nil, nil, err
	}

	interval := opts.RescanInterval
	if interval <= 0 {
		interval = defaultCollectorRescan
	}

	hints, hintErr := collector.NewHintWatcher(opts.Roots)

	var receipts collector.SwitchReceiptStore
	if runtime.store != nil {
		receipts = stateSwitchReceiptStore{store: runtime.store}
	}

	engine, err := collector.NewEngine(collector.EngineOptions{
		InstanceID:     runtime.enrollment.InstanceID,
		Providers:      providers.All(),
		Roots:          opts.Roots,
		Authority:      authority,
		SwitchReceipts: receipts,
		Scrubber:       boundaryScrubber{runtime.boundary},
		RefreshSecrets: runtime.refreshScrubRegistry,
		Uploader:       uploader,
		Cursors:        store,
		RescanInterval: interval,
		Hints:          hintChannel(hints),
		OnError: func(err error) {
			fmt.Fprintf(os.Stderr, "collector: %v\n", err)
		},
	})
	if err != nil {
		if hints != nil {
			_ = hints.Close()
		}
		_ = store.Close()
		return nil, nil, nil, err
	}
	if hints != nil {
		hints.Start(ctx)
	}
	if hintErr != nil {
		fmt.Fprintf(os.Stderr, "collector: fsnotify unavailable, using authoritative rescan only: %v\n", hintErr)
	}
	return engine, store, hints, nil
}

func hintChannel(hints *collector.HintWatcher) <-chan struct{} {
	if hints == nil {
		return nil
	}
	return hints.Hints()
}

type stateSwitchReceiptStore struct {
	store *state.Store
}

func (s stateSwitchReceiptStore) LookupSwitchReceipt(ctx context.Context, switchID string) (collector.SwitchReceipt, bool, error) {
	if s.store == nil {
		return collector.SwitchReceipt{}, false, nil
	}
	rec, ok, err := s.store.LookupSwitchReceipt(ctx, switchID)
	if err != nil || !ok || rec == nil {
		return collector.SwitchReceipt{}, false, err
	}
	return collector.SwitchReceipt{
		SwitchID:              rec.SwitchID,
		SeededTargetSessionID: rec.SeededTargetSessionID,
		MarkerSHA256:          rec.MarkerSHA256,
		SourceSessionID:       rec.SourceSessionID,
		SourceHarnessKind:     rec.SourceHarnessKind,
		SourceIncarnationSeq:  rec.SourceIncarnationSeq,
		TargetIncarnationSeq:  rec.TargetIncarnationSeq,
		TargetUpToTurnSeq:     rec.TargetUpToTurnSeq,
		EntryDigests:          append([]string(nil), rec.EntryDigests...),
	}, true, nil
}

func lookupManagedWorktreesFromStore(
	ctx context.Context,
	store *state.Store,
	repos []collector.Repository,
	harnessKind string,
	nativeSessionID string,
	ownerSessionID string,
) ([]collector.ManagedWorktree, error) {
	launches, err := store.LookupManagedLaunches(ctx, harnessKind, nativeSessionID, ownerSessionID)
	if err != nil {
		return nil, err
	}
	out := make([]collector.ManagedWorktree, 0, len(launches))
	for _, launch := range launches {
		slug := strings.TrimSpace(launch.RepositorySlug)
		if slug != "" && !hasRepositorySlug(repos, slug) {
			continue
		}
		id := collector.PhysicalIdentity{
			ToplevelID:  launch.ToplevelFSID,
			GitDirID:    launch.GitDirFSID,
			CommonDirID: launch.CommonDirFSID,
		}
		if !id.Complete() {
			continue
		}
		// Return the durable launch binding WITHOUT running a live Git probe
		// here so EnrolledAuthority performs a single live verification and
		// classifies transient Git/worktree probe failures as
		// OutboxAuthProofMissing instead of revoked.
		out = append(out, collector.ManagedWorktree{
			RunID:           launch.RunID,
			RepositorySlug:  slug,
			Path:            launch.WorktreePath,
			HarnessKind:     launch.HarnessKind,
			NativeSessionID: launch.NativeSessionID,
			Identity:        id,
		})
	}
	return out, nil
}

func hasRepositorySlug(repos []collector.Repository, slug string) bool {
	for _, r := range repos {
		if strings.TrimSpace(r.Slug) == slug {
			return true
		}
	}
	return false
}

type boundaryScrubber struct {
	boundary *egress.Boundary
}

func (s boundaryScrubber) ScrubText(text string) (string, error) {
	if s.boundary == nil {
		return "", fmt.Errorf("%w: egress boundary unavailable", collector.ErrScrubTransient)
	}
	scrubbed, _, err := s.boundary.Text([]byte(text))
	if err != nil {
		return "", fmt.Errorf("%w: %v", collector.ErrScrubTransient, err)
	}
	return string(scrubbed), nil
}

func (s boundaryScrubber) ScrubPayload(payload json.RawMessage) (json.RawMessage, error) {
	if len(payload) == 0 {
		return payload, nil
	}
	if s.boundary == nil {
		return nil, fmt.Errorf("%w: egress boundary unavailable", collector.ErrScrubTransient)
	}
	scrubbed, _, err := s.boundary.StructuredPayload(payload)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", collector.ErrScrubTransient, err)
	}
	return scrubbed, nil
}

func collectorOptionsFromSources(ctx context.Context, configPath, rootsFlag string, repoFlags []string) (collectorOptions, error) {
	opts := collectorOptions{RescanInterval: defaultCollectorRescan}

	if configPath == "" {
		configPath = os.Getenv("SYMMETRY_COLLECT_CONFIG")
	}
	if configPath != "" {
		fileOpts, err := loadCollectorConfig(ctx, configPath)
		if err != nil {
			return collectorOptions{}, err
		}
		opts = mergeCollectorOptions(opts, fileOpts)
	}

	envRoots := os.Getenv("SYMMETRY_COLLECT_ROOTS")
	if rootsFlag == "" {
		rootsFlag = envRoots
	}
	if rootsFlag != "" {
		opts.Roots = append(opts.Roots, splitList(rootsFlag)...)
	}

	for _, raw := range splitList(os.Getenv("SYMMETRY_COLLECT_REPOS")) {
		repository, err := parseRepositorySpec(raw)
		if err != nil {
			return collectorOptions{}, err
		}
		opts.Repositories = append(opts.Repositories, repository)
	}

	for _, raw := range repoFlags {
		repository, err := parseRepositorySpec(raw)
		if err != nil {
			return collectorOptions{}, err
		}
		opts.Repositories = append(opts.Repositories, repository)
	}

	if path := os.Getenv("SYMMETRY_COLLECT_DB"); path != "" {
		opts.DatabasePath = path
	}

	opts.Roots = dedupe(opts.Roots)
	return opts, nil
}

func loadCollectorConfig(ctx context.Context, path string) (collectorOptions, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return collectorOptions{}, fmt.Errorf("collect: read config %s: %w", path, err)
	}
	var file collectorFileConfig
	if err := json.Unmarshal(raw, &file); err != nil {
		return collectorOptions{}, fmt.Errorf("collect: parse config %s: %w", path, err)
	}

	opts := collectorOptions{Roots: file.Roots}
	for _, repository := range file.Repositories {
		opts.Repositories = append(opts.Repositories, collector.Repository{
			Slug:         repository.Slug,
			OriginURL:    repository.OriginURL,
			WorktreeRoot: repository.WorktreeRoot,
		})
	}
	for _, managed := range file.ManagedWorktrees {
		entry := collector.ManagedWorktree{
			RunID:           managed.RunID,
			RepositorySlug:  managed.RepositorySlug,
			Path:            managed.Path,
			HarnessKind:     managed.HarnessKind,
			NativeSessionID: managed.NativeSessionID,
		}
		if managed.Identity != nil {
			entry.Identity = *managed.Identity
		}
		captured, err := collector.NewLaunchedManagedWorktree(ctx, entry)
		if err != nil {
			return collectorOptions{}, err
		}
		opts.Managed = append(opts.Managed, captured)
	}
	return opts, nil
}

func mergeCollectorOptions(base, extra collectorOptions) collectorOptions {
	base.Roots = append(base.Roots, extra.Roots...)
	base.Repositories = append(base.Repositories, extra.Repositories...)
	base.Managed = append(base.Managed, extra.Managed...)
	if base.DatabasePath == "" {
		base.DatabasePath = extra.DatabasePath
	}
	return base
}

func parseRepositorySpec(raw string) (collector.Repository, error) {
	raw = strings.TrimSpace(raw)
	slug, rest, ok := strings.Cut(raw, "=")
	if !ok || strings.TrimSpace(slug) == "" || strings.TrimSpace(rest) == "" {
		return collector.Repository{}, fmt.Errorf("collect: repository %q must be slug=origin_url[|worktree_root]", raw)
	}
	origin, root, _ := strings.Cut(rest, "|")
	return collector.Repository{
		Slug:         strings.TrimSpace(slug),
		OriginURL:    strings.TrimSpace(origin),
		WorktreeRoot: strings.TrimSpace(root),
	}, nil
}

func splitList(value string) []string {
	if value == "" {
		return nil
	}
	parts := filepath.SplitList(value)
	if len(parts) <= 1 {
		parts = strings.Split(value, ",")
	}
	kept := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" {
			kept = append(kept, part)
		}
	}
	return kept
}

func dedupe(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	kept := make([]string, 0, len(values))
	for _, value := range values {
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		kept = append(kept, value)
	}
	return kept
}

func sleepOrDone(ctx context.Context, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

type collectorRecoverFlags struct {
	ConfigPath    string
	CollectorPath string
	Roots         string
	Repos         []string
}

func (f collectorRecoverFlags) requested() bool {
	return f.ConfigPath != "" || f.CollectorPath != "" || f.Roots != "" || len(f.Repos) > 0 || collectorRequested()
}

func recoverCollectorOutbox(ctx context.Context, statePath string, cfg collectorRecoverFlags, out io.Writer) error {
	if !cfg.requested() {
		return nil
	}
	opts, err := collectorOptionsFromSources(ctx, cfg.ConfigPath, cfg.Roots, cfg.Repos)
	if err != nil {
		return err
	}
	if cfg.CollectorPath != "" {
		opts.DatabasePath = cfg.CollectorPath
	}
	if opts.DatabasePath == "" {
		opts.DatabasePath = filepath.Join(filepath.Dir(statePath), "collector.db")
	}
	runtime, err := openRuntimeAt(ctx, statePath)
	if err != nil {
		return err
	}
	defer runtime.close()

	engine, store, hints, err := buildCollector(ctx, runtime, opts)
	if err != nil {
		return err
	}
	if hints != nil {
		_ = hints.Close()
	}
	defer store.Close()

	flushErr := engine.Flush(ctx)
	remaining, listErr := store.ListOutbox(ctx)
	checkpointed, cpErr := store.Checkpoint(ctx)
	if cpErr == nil && !checkpointed {
		fmt.Fprintln(out, "collector: WAL checkpoint deferred by active readers")
	}
	if listErr == nil {
		blocked := 0
		for _, stage := range remaining {
			if stage.Blocked != nil {
				blocked++
			}
		}
		switch {
		case len(remaining) == 0 && flushErr == nil:
			fmt.Fprintln(out, "collector: pending upload batches flushed (0 remaining)")
		case blocked > 0:
			fmt.Fprintf(out, "collector: %d pending outbox stage(s) remain (%d blocked)\n", len(remaining), blocked)
		default:
			fmt.Fprintf(out, "collector: %d pending outbox stage(s) retained/unresolved (live checkout proof missing or delivery incomplete)\n", len(remaining))
		}
	}
	return errors.Join(flushErr, listErr, cpErr)
}
