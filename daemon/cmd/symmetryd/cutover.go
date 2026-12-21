package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/wxxb789/symmetry/daemon/internal/config"
	"github.com/wxxb789/symmetry/daemon/internal/cutover"
)

// runCutover handles read-only daemon cutover attestation and fail-closed fleet gate subcommands:
//   - `symmetryd cutover attest --drain-id UUID [--state PATH] [--control URL] [--out FILE]`
//   - `symmetryd cutover gate [--inventory FILE] [--control URL] [--control-cookie COOKIE] [--inventory-url URL] [--attestation FILE]... [--attestations-dir DIR] [--prior-verdict FILE] [--live-reverify] [--out FILE]`
//
// Neither command ever opens a write transaction on state.db. `cutover attest` is strictly offline;
// `cutover gate` reads `--inventory` offline or fetches live `/api/v2/cutover/inventory` via
// `--control-cookie` / `SYMMETRY_CUTOVER_COOKIE` (mandatory for final `--prior-verdict` authorization).
func runCutover(ctx context.Context, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return errors.New("cutover requires a subcommand: attest|gate")
	}
	switch args[0] {
	case "attest":
		return runCutoverAttest(ctx, args[1:], stdout)
	case "gate":
		return runCutoverGate(ctx, args[1:], stdout)
	default:
		return fmt.Errorf("unknown cutover subcommand %q (expected attest|gate)", args[0])
	}
}

func runCutoverAttest(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("cutover attest", flag.ContinueOnError)
	statePath := flags.String("state", "", "state database path")
	drainID := flags.String("drain-id", "", "active Control drain_id UUID")
	controlURL := flags.String("control", "", "optional expected Control base URL")
	outPath := flags.String("out", "", "optional file path to write JSON attestation")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("cutover attest does not accept positional arguments: %v", flags.Args())
	}
	if strings.TrimSpace(*drainID) == "" {
		return errors.New("cutover attest requires --drain-id <uuid>")
	}

	resolvedPath := strings.TrimSpace(*statePath)
	if resolvedPath == "" {
		loaded, err := config.Load()
		if err != nil {
			return err
		}
		resolvedPath = loaded.StatePath
	}
	protectedState := protectedStatePaths(resolvedPath)
	guard := snapshotOutputGuard(protectedState, nil)
	if _, err := resolveSafeOutputPath(*outPath, guard); err != nil {
		return err
	}

	att, err := cutover.Attest(ctx, cutover.AttestOptions{
		StatePath:          resolvedPath,
		DrainID:            strings.TrimSpace(*drainID),
		ExpectedControlURL: strings.TrimSpace(*controlURL),
	})
	if err != nil {
		return err
	}
	if err := emitCutoverJSON(att, *outPath, att.Passed, guard, stdout); err != nil {
		return err
	}
	if !att.Passed {
		return fmt.Errorf("cutover attestation failed (%d blocker(s)): %s", len(att.Blockers), summarizeBlockers(att.Blockers))
	}
	return nil
}

func runCutoverGate(ctx context.Context, args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("cutover gate", flag.ContinueOnError)
	inventoryPath := flags.String("inventory", "", "path to Control /api/v2/cutover/inventory JSON file")
	attestationsDir := flags.String("attestations-dir", "", "directory containing daemon attestation JSON files")
	controlURL := flags.String("control", "", "optional expected Control base URL")
	inventoryControlURL := flags.String("inventory-url", "", "optional Control base URL to fetch /api/v2/cutover/inventory from (defaults to --control)")
	priorVerdictPath := flags.String("prior-verdict", "", "optional prior passing gate verdict JSON file to re-verify")
	liveReverify := flags.Bool("live-reverify", false, "re-run read-only attestation against each recorded state_path")
	liveControlCookie := flags.String("control-cookie", "", "optional operator session Cookie header (e.g. __Host-sym_sess=...) to fetch fresh /api/v2/cutover/inventory from --control")
	outPath := flags.String("out", "", "optional file path to write JSON gate verdict")
	var attestationFiles []string
	flags.Func("attestation", "path to one daemon attestation JSON file (repeatable)", func(value string) error {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			return errors.New("--attestation path cannot be empty")
		}
		attestationFiles = append(attestationFiles, trimmed)
		return nil
	})
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("cutover gate does not accept positional arguments: %v", flags.Args())
	}
	trimmedInvPath := strings.TrimSpace(*inventoryPath)
	trimmedControlURL := strings.TrimSpace(*controlURL)
	trimmedFetchURL := strings.TrimSpace(*inventoryControlURL)
	if trimmedFetchURL == "" {
		trimmedFetchURL = trimmedControlURL
	}
	explicitCookie := strings.TrimSpace(*liveControlCookie)
	if trimmedInvPath != "" && explicitCookie != "" {
		return errors.New("cutover gate accepts either --inventory <file> or --control-cookie, not both")
	}
	trimmedCookie := explicitCookie
	if trimmedCookie == "" && trimmedInvPath == "" {
		trimmedCookie = strings.TrimSpace(os.Getenv("SYMMETRY_CUTOVER_COOKIE"))
	}
	if trimmedInvPath == "" && trimmedCookie == "" {
		return errors.New("cutover gate requires --inventory <file> (or --control <url> with --control-cookie / SYMMETRY_CUTOVER_COOKIE)")
	}
	if trimmedInvPath == "" && trimmedFetchURL == "" {
		return errors.New("cutover gate requires --control <url> when fetching live inventory")
	}
	hasPrior := strings.TrimSpace(*priorVerdictPath) != ""
	if hasPrior {
		if trimmedControlURL == "" {
			return errors.New("cutover gate requires --control <url> when --prior-verdict is supplied")
		}
		if trimmedCookie == "" {
			return errors.New("cutover gate with --prior-verdict requires live Control inventory fetch via --control-cookie / SYMMETRY_CUTOVER_COOKIE")
		}
	}

	discoveredAttFiles, err := cutover.DiscoverAttestationFiles(attestationFiles, strings.TrimSpace(*attestationsDir))
	if err != nil {
		return err
	}
	protectedInputs := []string{}
	if trimmedInvPath != "" {
		protectedInputs = append(protectedInputs, trimmedInvPath)
	}
	if trimmed := strings.TrimSpace(*priorVerdictPath); trimmed != "" {
		protectedInputs = append(protectedInputs, trimmed)
	}
	protectedInputs = append(protectedInputs, discoveredAttFiles...)
	protectedDirs := []string{strings.TrimSpace(*attestationsDir)}
	guard := snapshotOutputGuard(protectedInputs, protectedDirs)
	if _, err := resolveSafeOutputPath(*outPath, guard); err != nil {
		return err
	}

	var inv *cutover.ControlInventory
	liveControlFetch := trimmedCookie != "" && trimmedFetchURL != ""
	if liveControlFetch {
		inv, err = fetchLiveControlInventory(ctx, trimmedFetchURL, trimmedCookie)
		if err != nil {
			return err
		}
	} else {
		var invInfo os.FileInfo
		inv, invInfo, err = cutover.LoadInventoryFileWithInfo(trimmedInvPath)
		if err != nil {
			return err
		}
		guard.addReadHandle(trimmedInvPath, invInfo)
	}
	// Load the EXACT file list captured by DiscoverAttestationFiles above (no second
	// directory scan that could ingest an unprotected symlink added mid-run).
	attestations, attInfos, err := cutover.LoadAttestationsWithInfo(discoveredAttFiles, "")
	if err != nil {
		return err
	}
	for i, info := range attInfos {
		guard.addReadHandle(discoveredAttFiles[i], info)
	}
	extraProtected := []string{}
	for _, att := range attestations {
		if strings.TrimSpace(att.StatePath) != "" {
			extraProtected = append(extraProtected, protectedStatePaths(att.StatePath)...)
		}
		if strings.TrimSpace(att.DBMetadata.ResidentLockPath) != "" {
			extraProtected = append(extraProtected, att.DBMetadata.ResidentLockPath)
		}
	}
	// Extend the existing guard in place so originally captured file/directory
	// identities (inventory, attestations, attestations-dir) are NEVER discarded.
	guard.addFiles(extraProtected)
	if _, err := resolveSafeOutputPath(*outPath, guard); err != nil {
		return err
	}
	var prior *cutover.GateVerdict
	if trimmed := strings.TrimSpace(*priorVerdictPath); trimmed != "" {
		var priorInfo os.FileInfo
		prior, priorInfo, err = cutover.LoadGateVerdictFileWithInfo(trimmed)
		if err != nil {
			return err
		}
		guard.addReadHandle(trimmed, priorInfo)
	}

	verdict := cutover.EvaluateGate(ctx, cutover.GateOptions{
		Inventory:          inv,
		Attestations:       attestations,
		ExpectedControlURL: trimmedControlURL,
		PriorVerdict:       prior,
		LiveReverify:       *liveReverify,
	})
	// When evaluating against live Control, re-fetch Control inventory AFTER all
	// daemon receipts and `--live-reverify` checks finish: if Control exited drain
	// or mutated inventory revision mid-gate, refuse to publish a passing verdict!
	if liveControlFetch && verdict.Passed {
		postInv, postErr := fetchLiveControlInventory(ctx, trimmedFetchURL, trimmedCookie)
		if postErr != nil {
			return fmt.Errorf("post-evaluation live Control recheck failed (refusing to authorize cutover): %w", postErr)
		}
		if postInv.Drain.State != "draining" ||
			postInv.DrainID != inv.DrainID ||
			postInv.DrainEpoch != inv.DrainEpoch ||
			postInv.Revision != inv.Revision ||
			!postInv.ControlDrained {
			return fmt.Errorf(
				"Control drain or inventory changed during cutover gate evaluation (drain_id %s->%s, epoch %d->%d, revision %s->%s, drained=%v): refusing to authorize cutover",
				inv.DrainID, postInv.DrainID, inv.DrainEpoch, postInv.DrainEpoch, inv.Revision, postInv.Revision, postInv.ControlDrained,
			)
		}
	}
	if err := emitCutoverJSON(verdict, *outPath, verdict.Passed, guard, stdout); err != nil {
		return err
	}
	if !verdict.Passed {
		return fmt.Errorf("cutover gate failed (%d blocker(s)): %s", len(verdict.Blockers), summarizeBlockers(verdict.Blockers))
	}
	return nil
}

func fetchLiveControlInventory(ctx context.Context, controlBaseURL, cookieHeader string) (*cutover.ControlInventory, error) {
	endpoint := strings.TrimRight(strings.TrimSpace(controlBaseURL), "/") + "/api/v2/cutover/inventory"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("build live inventory request: %w", err)
	}
	req.Header.Set("accept", "application/json")
	req.Header.Set("x-symmetry-protocol-version", "2.1.0")
	req.Header.Set("cookie", cookieHeader)
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch live Control inventory %s: %w", endpoint, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, (32<<20)+1))
	if err != nil {
		return nil, fmt.Errorf("read live Control inventory %s: %w", endpoint, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("live Control inventory %s returned HTTP %d: %s", endpoint, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return cutover.ParseInventoryJSON(raw, endpoint)
}

func protectedStatePaths(statePath string) []string {
	abs, err := filepath.Abs(statePath)
	if err != nil {
		return []string{statePath, statePath + "-wal", statePath + "-shm"}
	}
	paths := []string{abs, abs + "-wal", abs + "-shm", abs + "-journal", filepath.Join(filepath.Dir(abs), "resident", "state.db.lock")}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil && resolved != "" && resolved != abs {
		paths = append(paths, resolved, resolved+"-wal", resolved+"-shm", resolved+"-journal", filepath.Join(filepath.Dir(resolved), "resident", "state.db.lock"))
	}
	return paths
}

func canonicalPathKey(p string) string {
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return ""
	}
	// Resolve symlinks component-by-component BEFORE collapsing `..` so paths like
	// `/safe/hop/../verdict.json` (where `/safe/hop` -> `/evidence/attestations/sub`)
	// resolve identically to the OS kernel instead of lexically collapsing `hop/..`.
	raw := trimmed
	if !filepath.IsAbs(raw) {
		if wd, err := os.Getwd(); err == nil {
			raw = wd + string(os.PathSeparator) + raw
		}
	}
	if resolved, err := filepath.EvalSymlinks(raw); err == nil && resolved != "" {
		return filepath.Clean(resolved)
	}
	vol := filepath.VolumeName(raw)
	rest := strings.TrimPrefix(raw, vol)
	parts := strings.FieldsFunc(rest, func(r rune) bool {
		return r <= 0x7f && os.IsPathSeparator(uint8(r))
	})
	cur := vol + string(os.PathSeparator)
	if resolved, err := filepath.EvalSymlinks(cur); err == nil && resolved != "" {
		cur = resolved
	}
	for _, part := range parts {
		if part == "." || part == "" {
			continue
		}
		if part == ".." {
			cur = filepath.Dir(cur)
			if resolved, err := filepath.EvalSymlinks(cur); err == nil && resolved != "" {
				cur = resolved
			}
			continue
		}
		next := filepath.Join(cur, part)
		if resolved, err := filepath.EvalSymlinks(next); err == nil && resolved != "" {
			cur = resolved
		} else {
			cur = next
		}
	}
	return filepath.Clean(cur)
}

// protectedFileSnapshot pins a protected file's canonical path plus its captured
// filesystem identity (inode/file-ID) and parent directory identity at read time,
// so even a subsequent directory rename/exchange cannot redirect `--out` onto a
// protected DB, sidecar, lock, or receipt.
type protectedFileSnapshot struct {
	raw        string
	canon      string
	base       string
	fileInfo   os.FileInfo
	parentInfo os.FileInfo
}

type protectedDirSnapshot struct {
	raw   string
	canon string
	info  os.FileInfo
}

type outputGuard struct {
	files []protectedFileSnapshot
	dirs  []protectedDirSnapshot
}

// handleStat captures an eager filesystem identity (`os.FileInfo` with volume/inode
// populated immediately) without ever blocking on a Unix FIFO/named pipe:
//   - On Unix, `os.Stat` populates dev/ino directly without opening the stream.
//   - On Windows, `os.Stat` defers file-ID lookup until `os.SameFile`, so we open
//     regular files and directories via `os.Open` + `f.Stat()` only after checking
//     non-blocking `os.Stat` confirms it is a regular file or directory.
func handleStat(path string) os.FileInfo {
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			return nil
		}
		return info
	}
	pre, err := os.Stat(path)
	if err != nil {
		return nil
	}
	if !pre.Mode().IsRegular() && !pre.IsDir() {
		return pre
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil
	}
	return info
}

func snapshotOutputGuard(protected []string, protectedDirs []string) outputGuard {
	g := outputGuard{
		files: make([]protectedFileSnapshot, 0, len(protected)),
		dirs:  make([]protectedDirSnapshot, 0, len(protectedDirs)),
	}
	for _, d := range protectedDirs {
		if strings.TrimSpace(d) == "" {
			continue
		}
		canon := canonicalPathKey(d)
		info := handleStat(canon)
		g.dirs = append(g.dirs, protectedDirSnapshot{raw: d, canon: canon, info: info})
	}
	g.addFiles(protected)
	return g
}

func (g *outputGuard) addReadHandle(raw string, info os.FileInfo) {
	if info == nil {
		return
	}
	canon := canonicalPathKey(raw)
	g.files = append(g.files, protectedFileSnapshot{
		raw:        raw,
		canon:      canon,
		base:       filepath.Base(canon),
		fileInfo:   info,
		parentInfo: handleStat(filepath.Dir(canon)),
	})
}

func (g *outputGuard) addFiles(protected []string) {
	for _, p := range protected {
		if strings.TrimSpace(p) == "" {
			continue
		}
		canon := canonicalPathKey(p)
		fInfo := handleStat(canon)
		pInfo := handleStat(filepath.Dir(canon))
		g.files = append(g.files, protectedFileSnapshot{
			raw:        p,
			canon:      canon,
			base:       filepath.Base(canon),
			fileInfo:   fInfo,
			parentInfo: pInfo,
		})
	}
}

func sameBaseName(a, b string) bool {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func sameCanonicalPath(a, b string) bool {
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func resolveSafeOutputPath(outPath string, guard outputGuard) (string, error) {
	trimmed := strings.TrimSpace(outPath)
	if trimmed == "" {
		return "", nil
	}
	if linfo, lerr := os.Lstat(trimmed); lerr == nil && linfo.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("--out %q refuses to write through symlink", trimmed)
	}
	outKey := canonicalPathKey(trimmed)
	outInfo, outStatErr := os.Stat(outKey)
	for _, d := range guard.dirs {
		if sameCanonicalPath(outKey, d.canon) || isPathWithinDir(outKey, d.canon) {
			return "", fmt.Errorf("--out %q refuses to write inside protected attestations directory %q", trimmed, d.raw)
		}
	}
	for _, f := range guard.files {
		if sameCanonicalPath(f.canon, outKey) {
			return "", fmt.Errorf("--out %q refuses to overwrite protected evidence/input path %q", trimmed, f.raw)
		}
		if outStatErr == nil {
			if f.fileInfo != nil && os.SameFile(outInfo, f.fileInfo) {
				return "", fmt.Errorf("--out %q refuses to overwrite protected evidence/input path %q", trimmed, f.raw)
			}
			if pInfo, pErr := os.Stat(f.raw); pErr == nil && os.SameFile(outInfo, pInfo) {
				return "", fmt.Errorf("--out %q refuses to overwrite protected evidence/input path %q", trimmed, f.raw)
			}
		}
	}
	return outKey, nil
}

func isPathWithinDir(candidate, dir string) bool {
	c, d := candidate, dir
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		c = strings.ToLower(c)
		d = strings.ToLower(d)
	}
	rel, err := filepath.Rel(d, c)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)))
}

func emitCutoverJSON(payload any, outPath string, writeOutFile bool, guard outputGuard, stdout io.Writer) error {
	encoded, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return fmt.Errorf("encode cutover JSON: %w", err)
	}
	encoded = append(encoded, '\n')
	if trimmed := strings.TrimSpace(outPath); trimmed != "" && writeOutFile {
		// Re-validate and create/open the exact destination directory right at
		// write time, verifying the opened directory via os.OpenRoot so the
		// guard and final rename are bound to the same directory handle!
		resolvedOut, err := resolveSafeOutputPath(trimmed, guard)
		if err != nil {
			return err
		}
		dir := filepath.Dir(resolvedOut)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create output directory for %s: %w", resolvedOut, err)
		}
		// Open the destination directory handle FIRST via os.OpenRoot, and perform
		// final output verification against the ACTUAL opened directory handle
		// (walking opened parent handles up to root on POSIX/Windows) so no
		// path-vs-handle redirect can slip between check and rename.
		resolvedAfter, err := resolveSafeOutputPath(resolvedOut, guard)
		if err != nil {
			return err
		}
		dir = filepath.Dir(resolvedAfter)
		base := filepath.Base(resolvedAfter)
		root, err := os.OpenRoot(dir)
		if err != nil {
			return fmt.Errorf("open output directory %s: %w", dir, err)
		}
		defer root.Close()
		existingTarget, err := verifyOpenedRootSafe(root, base, resolvedAfter, guard)
		if err != nil {
			return err
		}
		if existingTarget == nil {
			// Fresh `--out` file: atomically create with `O_CREATE|O_EXCL|O_WRONLY`
			// inside the verified `os.Root`. Works on every filesystem (including
			// exFAT/FAT32 without hard-link support) and guarantees a file moved
			// into the slot concurrently can NEVER be clobbered.
			outFile, err := root.OpenFile(base, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err != nil {
				return fmt.Errorf("create output %s without clobber: %w", resolvedAfter, err)
			}
			if err := outFile.Chmod(0o600); err != nil {
				_ = outFile.Close()
				_ = root.Remove(base)
				return fmt.Errorf("chmod output for %s: %w", resolvedAfter, err)
			}
			if _, err := outFile.Write(encoded); err != nil {
				_ = outFile.Close()
				_ = root.Remove(base)
				return fmt.Errorf("write output for %s: %w", resolvedAfter, err)
			}
			if err := outFile.Close(); err != nil {
				_ = root.Remove(base)
				return fmt.Errorf("close output for %s: %w", resolvedAfter, err)
			}
		} else {
			// Refreshing an existing, verified non-protected regular file: write
			// to a sibling temp file, re-verify the destination still has the exact
			// same verified identity (never a newly moved-in input), then atomically
			// replace via `root.Rename`.
			tmpBase := fmt.Sprintf(".cutover-out-%d-%d.tmp", os.Getpid(), time.Now().UnixNano())
			tmp, err := root.OpenFile(tmpBase, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err != nil {
				return fmt.Errorf("create temp output in %s: %w", dir, err)
			}
			if err := tmp.Chmod(0o600); err != nil {
				_ = tmp.Close()
				_ = root.Remove(tmpBase)
				return fmt.Errorf("chmod temp output for %s: %w", resolvedAfter, err)
			}
			if _, err := tmp.Write(encoded); err != nil {
				_ = tmp.Close()
				_ = root.Remove(tmpBase)
				return fmt.Errorf("write temp output for %s: %w", resolvedAfter, err)
			}
			if err := tmp.Close(); err != nil {
				_ = root.Remove(tmpBase)
				return fmt.Errorf("close temp output for %s: %w", resolvedAfter, err)
			}
			recheckedTarget, err := verifyOpenedRootSafe(root, base, resolvedAfter, guard)
			if err != nil {
				_ = root.Remove(tmpBase)
				return err
			}
			if recheckedTarget == nil || !os.SameFile(existingTarget, recheckedTarget) {
				_ = root.Remove(tmpBase)
				return fmt.Errorf("--out %q destination identity changed before publish", resolvedAfter)
			}
			if err := root.Rename(tmpBase, base); err != nil {
				_ = root.Remove(tmpBase)
				return fmt.Errorf("rename output %s: %w", resolvedAfter, err)
			}
		}
	}
	_, err = stdout.Write(encoded)
	return err
}

func summarizeBlockers(blockers []cutover.Blocker) string {
	if len(blockers) == 0 {
		return "unknown failure"
	}
	parts := make([]string, 0, len(blockers))
	for _, b := range blockers {
		if b.InstanceID != "" {
			parts = append(parts, fmt.Sprintf("%s[%s]: %s", b.Code, b.InstanceID, b.Detail))
		} else {
			parts = append(parts, fmt.Sprintf("%s: %s", b.Code, b.Detail))
		}
	}
	return strings.Join(parts, "; ")
}
func verifyOpenedRootSafe(root *os.Root, base, displayOut string, guard outputGuard) (os.FileInfo, error) {
	dirInfo, err := root.Stat(".")
	if err != nil {
		return nil, fmt.Errorf("stat opened output directory for %s: %w", displayOut, err)
	}
	// Fail closed: require `filepath.EvalSymlinks(root.Name())` to succeed and
	// match `root.Stat(".")` by `os.SameFile` so an unverified, vanished, or
	// redirected directory handle can never publish output.
	ancestors := []os.FileInfo{dirInfo}
	realOpenedDir, evalErr := filepath.EvalSymlinks(root.Name())
	if evalErr != nil || realOpenedDir == "" {
		return nil, fmt.Errorf("--out %q cannot verify opened output directory ancestry: %w", displayOut, evalErr)
	}
	realInfo := handleStat(realOpenedDir)
	if realInfo == nil || !os.SameFile(dirInfo, realInfo) {
		return nil, fmt.Errorf("--out %q opened directory identity diverged from resolved path %q", displayOut, realOpenedDir)
	}
	cur := filepath.Clean(realOpenedDir)
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		pInfo := handleStat(parent)
		if pInfo == nil {
			return nil, fmt.Errorf("--out %q cannot verify ancestor directory %q", displayOut, parent)
		}
		ancestors = append(ancestors, pInfo)
		cur = parent
	}
	// Check opened directory + every ancestor identity (dev/ino via os.SameFile)
	// against both captured AND live protected directory identities so a directory
	// exchange or nested-subdirectory rename can never target `--attestations-dir`.
	for _, d := range guard.dirs {
		liveDirInfo := handleStat(d.raw)
		for _, anc := range ancestors {
			if d.info != nil && os.SameFile(anc, d.info) {
				return nil, fmt.Errorf("--out %q opened protected directory %q", displayOut, d.raw)
			}
			if liveDirInfo != nil && os.SameFile(anc, liveDirInfo) {
				return nil, fmt.Errorf("--out %q opened protected directory %q", displayOut, d.raw)
			}
		}
		// Also refuse if `dirInfo` matches ANY existing subdirectory inside the protected dir.
		// Fail closed if the protected tree cannot be walked cleanly.
		if d.canon != "" {
			walkRoot := d.canon
			if liveReal, rerr := filepath.EvalSymlinks(d.raw); rerr == nil && liveReal != "" {
				walkRoot = liveReal
			}
			var matchedSubdir bool
			walkErr := filepath.WalkDir(walkRoot, func(sub string, entry os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if !entry.IsDir() {
					return nil
				}
				subInfo := handleStat(sub)
				if subInfo == nil {
					return fmt.Errorf("cannot stat protected directory %q", sub)
				}
				if os.SameFile(dirInfo, subInfo) {
					matchedSubdir = true
					return filepath.SkipAll
				}
				return nil
			})
			if matchedSubdir {
				return nil, fmt.Errorf("--out %q opened subdirectory inside protected directory %q", displayOut, d.raw)
			}
			if walkErr != nil {
				return nil, fmt.Errorf("--out %q cannot verify protected directory tree %q: %w", displayOut, d.raw, walkErr)
			}
		}
	}
	// Check opened target entry identity (if it exists) and opened parent dir +
	// base (case-insensitive on Windows/macOS so absent sidecars like STATE.DB-WAL
	// cannot be created via case alias) against BOTH captured AND live identities
	// of every protected file (state.db, WAL, SHM, journal, lock, inputs).
	targetInfo, targetErr := root.Lstat(base)
	if targetErr != nil && !os.IsNotExist(targetErr) {
		return nil, fmt.Errorf("stat destination %s: %w", displayOut, targetErr)
	}
	if targetErr == nil && targetInfo.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("--out %q refuses to write through symlink", displayOut)
	}
	if targetErr == nil && !targetInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("--out %q refuses to overwrite non-regular file", displayOut)
	}
	for _, f := range guard.files {
		if targetErr == nil {
			if f.fileInfo != nil && os.SameFile(targetInfo, f.fileInfo) {
				return nil, fmt.Errorf("--out %q refuses to overwrite protected evidence/input path %q", displayOut, f.raw)
			}
			if pInfo := handleStat(f.raw); pInfo != nil && os.SameFile(targetInfo, pInfo) {
				return nil, fmt.Errorf("--out %q refuses to overwrite protected evidence/input path %q", displayOut, f.raw)
			}
		}
		if sameBaseName(f.base, base) {
			if f.parentInfo != nil && os.SameFile(dirInfo, f.parentInfo) {
				return nil, fmt.Errorf("--out %q refuses to overwrite protected evidence/input path %q", displayOut, f.raw)
			}
			if pParentInfo := handleStat(filepath.Dir(f.canon)); pParentInfo != nil && os.SameFile(dirInfo, pParentInfo) {
				return nil, fmt.Errorf("--out %q refuses to overwrite protected evidence/input path %q", displayOut, f.raw)
			}
		}
	}
	if targetErr != nil {
		return nil, nil
	}
	return targetInfo, nil
}
