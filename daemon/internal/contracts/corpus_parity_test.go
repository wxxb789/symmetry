package contracts_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/wxxb789/symmetry/daemon/internal/contracts"
)

const contractsDir = "../../../contracts"

func read(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(contractsDir, filepath.FromSlash(path)))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func shared(t *testing.T) *contracts.Validator {
	t.Helper()
	validator, err := contracts.Shared()
	if err != nil {
		t.Fatal(err)
	}
	return validator
}

// Every corpus fixture gets the verdict the generated manifest declares. With
// SYMMETRY_CORPUS_VERDICTS set, the verdicts are also written there by manifest
// key so the gate can compare this runtime with the others.
func TestCorpusVerdictsMatchTheManifest(t *testing.T) {
	t.Parallel()
	var manifest []struct {
		Key, Path, Kind, Verdict string
		Schema                   *string
	}
	if err := json.Unmarshal(read(t, "generated/corpus-manifest.json"), &manifest); err != nil {
		t.Fatal(err)
	}
	validator := shared(t)
	if len(manifest) < 500 || validator.Count() < 150 {
		t.Fatalf("corpus shrank: %d fixtures, %d schemas", len(manifest), validator.Count())
	}

	verdicts := make(map[string]string, len(manifest))
	for _, entry := range manifest {
		data := read(t, entry.Path)
		var verdict string
		switch entry.Kind {
		case "raw":
			verdict = "ok"
			if failure := contracts.ScanWireJSON(data); failure != nil {
				verdict = failure.Code
			}
		case "schema":
			verdict = "rejected"
			value, err := contracts.DecodeWireValue(data)
			if err == nil && validator.Validate(*entry.Schema, value) == nil {
				verdict = "accepted"
			}
		default:
			t.Fatalf("%s: unknown kind %q", entry.Key, entry.Kind)
		}
		verdicts[entry.Key] = verdict
		if verdict != entry.Verdict {
			t.Errorf("%s: verdict %s, want %s", entry.Key, verdict, entry.Verdict)
		}
	}

	if output := os.Getenv("SYMMETRY_CORPUS_VERDICTS"); output != "" {
		encoded, err := json.Marshal(verdicts)
		if err := errors.Join(err, os.WriteFile(output, encoded, 0o600)); err != nil {
			t.Fatal(err)
		}
	}
}
