package agentswitch

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ContextInputs is the deterministic fallback seed material.
type ContextInputs struct {
	Attribution string
	Contract    string
	Plan        []string
	DiffSummary string
	RoomTurns   []string
	TargetKind  string
}

// SeedBundle is a constructed fallback context written into switch-private staging.
type SeedBundle struct {
	Path   string
	Digest string
	Bytes  int
}

const seedCap = 12_800

// BuildSeed renders deterministic fallback context under a hard UTF-8 byte ceiling.
func BuildSeed(inputs ContextInputs) string {
	sections := []string{
		"## Attribution\n" + inputs.Attribution,
		"## Task Contract & Plan\n" + strings.TrimSpace(inputs.Contract) + "\n" + strings.Join(inputs.Plan, "\n"),
		"## Worktree Diff Summary\n" + strings.TrimSpace(inputs.DiffSummary),
		"## Room Tail\n" + strings.Join(inputs.RoomTurns, "\n\n"),
		fmt.Sprintf("## Switch Goal\nContinue as the target writer (%s) in the same worktree. Preserve dirty files.", inputs.TargetKind),
	}

	var builder strings.Builder
	for _, section := range sections {
		if builder.Len()+len(section)+2 > seedCap {
			remaining := seedCap - builder.Len()
			if remaining > 64 {
				builder.WriteString("\n\n[truncated]")
			}
			break
		}
		if builder.Len() > 0 {
			builder.WriteString("\n\n")
		}
		builder.WriteString(section)
	}
	return builder.String()
}

// WriteSeed writes the fallback seed and a switch-bound seed manifest into staging.
func WriteSeed(dir, switchID string, inputs ContextInputs) (SeedBundle, error) {
	text := BuildSeed(inputs)
	digest := sha256.Sum256([]byte(text))
	hexDigest := hex.EncodeToString(digest[:])

	path := filepath.Join(dir, "SYMMETRY_SEED.md")
	if err := atomicWrite(path, []byte(text)); err != nil {
		return SeedBundle{}, err
	}

	manifest := fmt.Sprintf("{\"switch_id\":%q,\"seed_sha256\":%q,\"kind\":\"constructed_context\"}\n", switchID, hexDigest)
	if err := atomicWrite(filepath.Join(dir, "seed-manifest.json"), []byte(manifest)); err != nil {
		return SeedBundle{}, err
	}

	return SeedBundle{Path: path, Digest: hexDigest, Bytes: len(text)}, nil
}

func atomicWrite(path string, data []byte) error {
	temp, err := os.CreateTemp(filepath.Dir(path), ".seed-*")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)

	if _, err := temp.Write(data); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(tempPath, path)
}
