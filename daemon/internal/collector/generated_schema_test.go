package collector

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// generatedSchema compiles every shipped Draft 2020-12 contract with format assertions
// and returns the named one, so tests validate outbound batches against exactly the
// documents the daemon embeds instead of a private copy.
func generatedSchema(t *testing.T, name string) *jsonschema.Schema {
	t.Helper()
	directory := filepath.Join("..", "..", "..", "contracts", "generated", "schemas")
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatalf("read generated schemas: %v", err)
	}
	compiler := jsonschema.NewCompiler()
	compiler.AssertFormat()
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".schema.json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(directory, entry.Name()))
		if err != nil {
			t.Fatalf("read schema %s: %v", entry.Name(), err)
		}
		document, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("decode schema %s: %v", entry.Name(), err)
		}
		if err := compiler.AddResource(schemaID(entry.Name()), document); err != nil {
			t.Fatalf("add schema %s: %v", entry.Name(), err)
		}
	}
	schema, err := compiler.Compile(schemaID(name + ".schema.json"))
	if err != nil {
		t.Fatalf("compile schema %s: %v", name, err)
	}
	return schema
}

func schemaID(file string) string {
	return "https://symmetry.dev/contracts/generated/schemas/" + file
}
