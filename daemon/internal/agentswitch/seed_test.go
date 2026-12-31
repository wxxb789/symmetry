package agentswitch

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/quick"
)

func TestSeedIsDeterministicBoundedAndMarksTruncation(t *testing.T) {
	t.Parallel()
	// Section sizes are drawn around the cap so that both sides of it are hit,
	// including fills that leave only a few bytes free.
	property := func(attribution, contract, diff, turn uint16) bool {
		text := func(size uint16) string { return strings.Repeat("a", int(size)%(seedCap/2)) }
		inputs := ContextInputs{Attribution: text(attribution), Contract: text(contract), DiffSummary: text(diff), RoomTurns: []string{text(turn)}}
		seed := BuildSeed(inputs)
		whole := len(inputs.Attribution) + len(inputs.Contract) + len(inputs.DiffSummary) + len(inputs.RoomTurns[0])
		truncated := !strings.Contains(seed, "## Switch Goal")
		return seed == BuildSeed(inputs) && len(seed) <= seedCap &&
			truncated == strings.HasSuffix(seed, "[truncated]") && (whole <= seedCap || truncated)
	}
	if err := quick.Check(property, &quick.Config{MaxCount: 50}); err != nil {
		t.Fatal(err)
	}
	nearlyFull := BuildSeed(ContextInputs{Attribution: strings.Repeat("a", seedCap-40)})
	if !strings.HasSuffix(nearlyFull, "[truncated]") || len(nearlyFull) > seedCap {
		t.Fatalf("a nearly full seed dropped sections without a mark (%d bytes)", len(nearlyFull))
	}
}

func TestSeedIsWrittenWithItsManifest(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	inputs := ContextInputs{Attribution: "dev", Contract: "ship it", TargetKind: "codex"}
	bundle, err := WriteSeed(dir, "switch-1", inputs)
	if err != nil {
		t.Fatal(err)
	}
	written, err := os.ReadFile(bundle.Path)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(written)
	if string(written) != BuildSeed(inputs) || bundle.Bytes != len(written) || bundle.Digest != hex.EncodeToString(digest[:]) {
		t.Fatalf("seed bundle %+v does not describe the written seed", bundle)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "seed-manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		SwitchID string `json:"switch_id"`
		Digest   string `json:"seed_sha256"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil || manifest.SwitchID != "switch-1" || manifest.Digest != bundle.Digest {
		t.Fatalf("manifest = %s, %v", raw, err)
	}
}
