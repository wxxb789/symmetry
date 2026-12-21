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

	"github.com/wxxb789/symmetry/daemon/internal/config"
	"github.com/wxxb789/symmetry/daemon/internal/cutover"
)

// runCutover handles the offline cutover attestation and fail-closed fleet gate subcommands:
//   - `symmetryd cutover attest --drain-id UUID [--state PATH] [--control URL] [--out FILE]`
//   - `symmetryd cutover gate --inventory FILE [--attestation FILE]... [--attestations-dir DIR] [--control URL] [--prior-verdict FILE] [--live-reverify] [--out FILE]`
//
// Both commands stay strictly offline and never open a write transaction on state.db.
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

	att, err := cutover.Attest(ctx, cutover.AttestOptions{
		StatePath:          resolvedPath,
		DrainID:            strings.TrimSpace(*drainID),
		ExpectedControlURL: strings.TrimSpace(*controlURL),
	})
	if err != nil {
		return err
	}
	if err := emitCutoverJSON(att, *outPath, stdout); err != nil {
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
	priorVerdictPath := flags.String("prior-verdict", "", "optional prior passing gate verdict JSON file to re-verify")
	liveReverify := flags.Bool("live-reverify", false, "re-run read-only attestation against each recorded state_path")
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
	if strings.TrimSpace(*inventoryPath) == "" {
		return errors.New("cutover gate requires --inventory <file>")
	}

	inv, err := cutover.LoadInventoryFile(strings.TrimSpace(*inventoryPath))
	if err != nil {
		return err
	}
	attestations, err := cutover.LoadAttestations(attestationFiles, strings.TrimSpace(*attestationsDir))
	if err != nil {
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
		ExpectedControlURL: strings.TrimSpace(*controlURL),
		PriorVerdict:       prior,
		LiveReverify:       *liveReverify,
	})
	if err := emitCutoverJSON(verdict, *outPath, stdout); err != nil {
		return err
	}
	if !verdict.Passed {
		return fmt.Errorf("cutover gate failed (%d blocker(s)): %s", len(verdict.Blockers), summarizeBlockers(verdict.Blockers))
	}
	return nil
}

func emitCutoverJSON(payload any, outPath string, stdout io.Writer) error {
	encoded, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return fmt.Errorf("encode cutover JSON: %w", err)
	}
	encoded = append(encoded, '\n')
	if trimmed := strings.TrimSpace(outPath); trimmed != "" {
		if err := os.MkdirAll(filepath.Dir(trimmed), 0o700); err != nil {
			return fmt.Errorf("create output directory for %s: %w", trimmed, err)
		}
		if err := os.WriteFile(trimmed, encoded, 0o600); err != nil {
			return fmt.Errorf("write %s: %w", trimmed, err)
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
