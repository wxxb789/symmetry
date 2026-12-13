package contracts

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func repositoryRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot resolve caller for repository root")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", ".."))
}

func readFixture(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fixture %s: %v", path, err)
	}
	return data
}

func TestSharedCorpus(t *testing.T) {
	root := repositoryRoot(t)
	validator, err := NewValidator()
	if err != nil {
		t.Fatalf("compile schemas: %v", err)
	}
	if validator.Count() < 14 {
		t.Fatalf("expected at least 14 schemas, got %d", validator.Count())
	}

	t.Run("raw wire corpus", func(t *testing.T) {
		base := filepath.Join(root, "contracts", "fixtures", "raw")
		for _, bucket := range []string{"valid", "invalid"} {
			entries, err := os.ReadDir(filepath.Join(base, bucket))
			if err != nil {
				t.Fatalf("read %s corpus: %v", bucket, err)
			}
			for _, entry := range entries {
				file := filepath.Join(base, bucket, entry.Name())
				data := readFixture(t, file)
				failure := ScanWireJSON(data)
				valid := bucket == "valid"
				if valid && failure != nil {
					t.Fatalf("%s: expected valid wire JSON, got %v", entry.Name(), failure)
				}
				if !valid {
					if failure == nil {
						t.Fatalf("%s: expected rejection, got acceptance", entry.Name())
					}
					if expected := expectedRawCode(entry.Name()); failure.Code != expected {
						t.Fatalf("%s: expected %s, got %s", entry.Name(), expected, failure.Code)
					}
				}
			}
		}
	})

	t.Run("schema corpus", func(t *testing.T) {
		base := filepath.Join(root, "contracts", "fixtures", "schema")
		names, err := os.ReadDir(base)
		if err != nil {
			t.Fatalf("read schema corpus: %v", err)
		}

		count := 0
		for _, name := range names {
			for _, bucket := range []string{"valid", "invalid"} {
				entries, err := os.ReadDir(filepath.Join(base, name.Name(), bucket))
				if err != nil {
					t.Fatalf("read %s/%s: %v", name.Name(), bucket, err)
				}
				for _, entry := range entries {
					count++
					file := filepath.Join(base, name.Name(), bucket, entry.Name())
					data := readFixture(t, file)
					accepted, failure := accepts(validator, name.Name(), data)
					valid := bucket == "valid"
					if accepted != valid {
						t.Fatalf("%s/%s/%s: expected valid=%v, got valid=%v (%v)", name.Name(), bucket, entry.Name(), valid, accepted, failure)
					}
				}
			}
		}
		if count < 20 {
			t.Fatalf("expected at least 20 schema fixtures, got %d", count)
		}
	})
}

func accepts(validator *Validator, schemaName string, data []byte) (bool, error) {
	if failure := ScanWireJSON(data); failure != nil {
		return false, failure
	}
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		return false, err
	}
	err := validator.Validate(schemaName, value)
	return err == nil, err
}

func expectedRawCode(name string) string {
	switch {
	case strings.HasPrefix(name, "duplicate-key"):
		return codeDuplicate
	case strings.HasPrefix(name, "invalid-utf8"):
		return codeInvalidUTF8
	case strings.HasPrefix(name, "lone-"), strings.HasPrefix(name, "malformed-surrogate"):
		return codeInvalidUTF8
	case strings.HasPrefix(name, "unsafe-"):
		return codeUnsafeInt
	case strings.HasPrefix(name, "trailing-garbage"):
		return codeTrailing
	case strings.HasPrefix(name, "oversized"):
		return codeTooLarge
	default:
		return codeInvalidJSON
	}
}

func TestSchemaDialects(t *testing.T) {
	names, err := EmbeddedSchemaNames()
	if err != nil {
		t.Fatalf("list schemas: %v", err)
	}
	for _, name := range names {
		dialect, err := SchemaDialect(name)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if dialect != "https://json-schema.org/draft/2020-12/schema" {
			t.Fatalf("%s: unsupported dialect %q", name, dialect)
		}
	}
}

func TestScanRejectsWireDefects(t *testing.T) {
	cases := []struct {
		name string
		data string
		code string
	}{
		{"duplicate", `{"a":1,"a":2}`, codeDuplicate},
		{"nested duplicate", `{"outer":{"b":1,"b":2}}`, codeDuplicate},
		{"unsafe", `{"n":9007199254740992}`, codeUnsafeInt},
		{"unsafe negative", `{"n":-9007199254740992}`, codeUnsafeInt},
		{"trailing", `{"a":1}garbage`, codeTrailing},
		{"unterminated", `{"a":"x}`, codeInvalidJSON},
		{"control", "{\"a\":\"\x01\"}", codeInvalidJSON},
		{"surrogate", `{"a":"\ud800"}`, codeInvalidUTF8},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			failure := ScanWireJSON([]byte(tc.data))
			if failure == nil {
				t.Fatal("expected rejection")
			}
			if failure.Code != tc.code {
				t.Fatalf("expected %s, got %s", tc.code, failure.Code)
			}
		})
	}

	if failure := ScanWireJSON([]byte{'{', '"', 'a', '"', ':', '"', 0xff, '"', '}'}); failure == nil || failure.Code != codeInvalidUTF8 {
		t.Fatalf("expected invalid UTF-8 rejection, got %v", failure)
	}
	if failure := ScanWireJSON([]byte(`{"max":9007199254740991,"min":-9007199254740991}`)); failure != nil {
		t.Fatalf("safe bounds rejected: %v", failure)
	}
}

func TestDecodeAppliesScanBeforeSchema(t *testing.T) {
	validator, err := NewValidator()
	if err != nil {
		t.Fatalf("compile schemas: %v", err)
	}

	valid := readFixture(t, filepath.Join(repositoryRoot(t), "contracts", "fixtures", "schema", "room-event", "valid", "basic.json"))
	if _, err := Decode(validator, "room-event", valid); err != nil {
		t.Fatalf("valid contract rejected: %v", err)
	}

	duplicate := []byte(`{"schema_version":"symmetry.v2.room_event","seq":1,"seq":2}`)
	if _, err := Decode(validator, "room-event", duplicate); err == nil {
		t.Fatal("duplicate members accepted")
	}
}

// TestCorpusVerdictsDump writes the daemon's per-fixture verdicts so
// contracts/scripts/check.ts can prove the Bun, Go, and Elixir runtimes classify
// the identical corpus identically instead of trusting three separate bucket checks.
func TestCorpusVerdictsDump(t *testing.T) {
	output := os.Getenv("SYMMETRY_CORPUS_VERDICTS")
	if output == "" {
		t.Skip("SYMMETRY_CORPUS_VERDICTS is not set")
	}

	root := repositoryRoot(t)
	validator, err := NewValidator()
	if err != nil {
		t.Fatalf("compile schemas: %v", err)
	}
	verdicts := make(map[string]string)

	rawBase := filepath.Join(root, "contracts", "fixtures", "raw")
	for _, bucket := range []string{"valid", "invalid"} {
		entries, err := os.ReadDir(filepath.Join(rawBase, bucket))
		if err != nil {
			t.Fatalf("read %s corpus: %v", bucket, err)
		}
		for _, entry := range entries {
			if !strings.HasSuffix(entry.Name(), ".json") {
				continue
			}
			failure := ScanWireJSON(readFixture(t, filepath.Join(rawBase, bucket, entry.Name())))
			verdict := "ok"
			if failure != nil {
				verdict = failure.Code
			}
			verdicts["raw/"+bucket+"/"+entry.Name()] = verdict
		}
	}

	schemaBase := filepath.Join(root, "contracts", "fixtures", "schema")
	names, err := os.ReadDir(schemaBase)
	if err != nil {
		t.Fatalf("read schema corpus: %v", err)
	}
	for _, name := range names {
		for _, bucket := range []string{"valid", "invalid"} {
			entries, err := os.ReadDir(filepath.Join(schemaBase, name.Name(), bucket))
			if err != nil {
				t.Fatalf("read %s/%s: %v", name.Name(), bucket, err)
			}
			for _, entry := range entries {
				if !strings.HasSuffix(entry.Name(), ".json") {
					continue
				}
				accepted, _ := accepts(validator, name.Name(), readFixture(t, filepath.Join(schemaBase, name.Name(), bucket, entry.Name())))
				verdict := "rejected"
				if accepted {
					verdict = "accepted"
				}
				verdicts["schema/"+name.Name()+"/"+bucket+"/"+entry.Name()] = verdict
			}
		}
	}

	if len(verdicts) < 100 {
		t.Fatalf("expected at least 100 corpus verdicts, got %d", len(verdicts))
	}
	encoded, err := json.Marshal(verdicts)
	if err != nil {
		t.Fatalf("encode verdicts: %v", err)
	}
	if err := os.WriteFile(output, encoded, 0o600); err != nil {
		t.Fatalf("write verdicts: %v", err)
	}
}
