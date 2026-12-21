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
	if _, err := resolveSafeOutputPath(*outPath, protectedState); err != nil {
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
	if err := emitCutoverJSON(att, *outPath, att.Passed, protectedState, nil, stdout); err != nil {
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
	if _, err := resolveSafeOutputPath(*outPath, protectedInputs, protectedDirs...); err != nil {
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
		inv, err = cutover.LoadInventoryFile(trimmedInvPath)
		if err != nil {
			return err
		}
	}
	attestations, err := cutover.LoadAttestations(attestationFiles, strings.TrimSpace(*attestationsDir))
	if err != nil {
		return err
	}
	for _, att := range attestations {
		if strings.TrimSpace(att.StatePath) != "" {
			protectedInputs = append(protectedInputs, protectedStatePaths(att.StatePath)...)
		}
		if strings.TrimSpace(att.DBMetadata.ResidentLockPath) != "" {
			protectedInputs = append(protectedInputs, att.DBMetadata.ResidentLockPath)
		}
	}
	if _, err := resolveSafeOutputPath(*outPath, protectedInputs, protectedDirs...); err != nil {
		return err
	}
	var prior *cutover.GateVerdict
	if trimmed := strings.TrimSpace(*priorVerdictPath); trimmed != "" {
		prior, err = cutover.LoadGateVerdictFile(trimmed)
		if err != nil {
			return err
		}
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
	if err := emitCutoverJSON(verdict, *outPath, verdict.Passed, protectedInputs, protectedDirs, stdout); err != nil {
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

func resolveSafeOutputPath(outPath string, protected []string, protectedDirs ...string) (string, error) {
	trimmed := strings.TrimSpace(outPath)
	if trimmed == "" {
		return "", nil
	}
	if linfo, lerr := os.Lstat(trimmed); lerr == nil && linfo.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("--out %q refuses to write through symlink", trimmed)
	}
	outKey := canonicalPathKey(trimmed)
	outInfo, outStatErr := os.Stat(outKey)
	for _, dir := range protectedDirs {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		dirKey := canonicalPathKey(dir)
		if outKey == dirKey || isPathWithinDir(outKey, dirKey) {
			return "", fmt.Errorf("--out %q refuses to write inside protected attestations directory %q", trimmed, dir)
		}
	}
	for _, p := range protected {
		if strings.TrimSpace(p) == "" {
			continue
		}
		if canonicalPathKey(p) == outKey {
			return "", fmt.Errorf("--out %q refuses to overwrite protected evidence/input path %q", trimmed, p)
		}
		if outStatErr == nil {
			if pInfo, pErr := os.Stat(p); pErr == nil && os.SameFile(outInfo, pInfo) {
				return "", fmt.Errorf("--out %q refuses to overwrite protected evidence/input path %q", trimmed, p)
			}
		}
	}
	return outKey, nil
}

func isPathWithinDir(candidate, dir string) bool {
	rel, err := filepath.Rel(dir, candidate)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)))
}

func emitCutoverJSON(payload any, outPath string, writeOutFile bool, protected []string, protectedDirs []string, stdout io.Writer) error {
	encoded, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return fmt.Errorf("encode cutover JSON: %w", err)
	}
	encoded = append(encoded, '\n')
	if trimmed := strings.TrimSpace(outPath); trimmed != "" && writeOutFile {
		// Re-validate and create/open the exact destination directory right at
		// write time, verifying the opened directory via os.OpenRoot so the
		// guard and final rename are bound to the same directory handle!
		resolvedOut, err := resolveSafeOutputPath(trimmed, protected, protectedDirs...)
		if err != nil {
			return err
		}
		dir := filepath.Dir(resolvedOut)
		base := filepath.Base(resolvedOut)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create output directory for %s: %w", resolvedOut, err)
		}
		// Re-check after MkdirAll so any directory symlink swapped into place
		// before or during MkdirAll is caught immediately before opening root.
		resolvedAfter, err := resolveSafeOutputPath(resolvedOut, protected, protectedDirs...)
		if err != nil {
			return err
		}
		dir = filepath.Dir(resolvedAfter)
		base = filepath.Base(resolvedAfter)
		root, err := os.OpenRoot(dir)
		if err != nil {
			return fmt.Errorf("open output directory %s: %w", dir, err)
		}
		defer root.Close()
		if err := verifyOpenedRootSafe(root, base, resolvedAfter, protected, protectedDirs); err != nil {
			return err
		}
		if linfo, lerr := root.Lstat(base); lerr == nil && linfo.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("--out %q refuses to write through symlink", resolvedAfter)
		}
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
		if err := root.Rename(tmpBase, base); err != nil {
			_ = root.Remove(tmpBase)
			return fmt.Errorf("rename output %s: %w", resolvedAfter, err)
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
func verifyOpenedRootSafe(root *os.Root, base, displayOut string, protected []string, protectedDirs []string) error {
	dirInfo, err := root.Stat(".")
	if err != nil {
		return fmt.Errorf("stat opened output directory for %s: %w", displayOut, err)
	}
	// Check opened directory identity (dev/ino via os.SameFile) against every
	// protected directory so a directory swap between path check and OpenRoot
	// can never target `--attestations-dir`.
	for _, pDir := range protectedDirs {
		if strings.TrimSpace(pDir) == "" {
			continue
		}
		if pDirInfo, pErr := os.Stat(pDir); pErr == nil && os.SameFile(dirInfo, pDirInfo) {
			return fmt.Errorf("--out %q opened protected directory %q", displayOut, pDir)
		}
	}
	// Check opened target entry identity (if it exists) and opened parent dir +
	// base against every protected file (state.db, WAL, SHM, lock, inputs).
	targetInfo, targetErr := root.Lstat(base)
	for _, p := range protected {
		if strings.TrimSpace(p) == "" {
			continue
		}
		if targetErr == nil {
			if pInfo, pErr := os.Stat(p); pErr == nil && os.SameFile(targetInfo, pInfo) {
				return fmt.Errorf("--out %q refuses to overwrite protected evidence/input path %q", displayOut, p)
			}
		}
		pCanon := canonicalPathKey(p)
		if pParentInfo, pErr := os.Stat(filepath.Dir(pCanon)); pErr == nil && os.SameFile(dirInfo, pParentInfo) && filepath.Base(pCanon) == base {
			return fmt.Errorf("--out %q refuses to overwrite protected evidence/input path %q", displayOut, p)
		}
	}
	return nil
}
