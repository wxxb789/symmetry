package contracts

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"path"
	"sort"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

//go:embed schemas/*.schema.json
var schemaFiles embed.FS

const schemaBaseURL = "https://symmetry.dev/contracts/generated/schemas/"

// Validator compiles every embedded Draft 2020-12 contract once at init.
type Validator struct {
	schemas map[string]*jsonschema.Schema
}

var (
	sharedOnce      sync.Once
	sharedValidator *Validator
	sharedErr       error
)

// Shared returns the process-wide compiled contract validator.
func Shared() (*Validator, error) {
	sharedOnce.Do(func() {
		sharedValidator, sharedErr = NewValidator()
	})
	return sharedValidator, sharedErr
}

// NewValidator compiles the embedded schemas with format assertions enabled.
func NewValidator() (*Validator, error) {
	compiler := jsonschema.NewCompiler()
	compiler.AssertFormat()

	names, err := fs.Glob(schemaFiles, "schemas/*.schema.json")
	if err != nil {
		return nil, err
	}
	sort.Strings(names)

	for _, name := range names {
		data, err := schemaFiles.ReadFile(name)
		if err != nil {
			return nil, err
		}
		document, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
		if err != nil {
			return nil, fmt.Errorf("decode %s: %w", name, err)
		}
		if err := compiler.AddResource(schemaBaseURL+path.Base(name), document); err != nil {
			return nil, err
		}
	}

	validator := &Validator{schemas: make(map[string]*jsonschema.Schema)}
	for _, name := range names {
		schema, err := compiler.Compile(schemaBaseURL + path.Base(name))
		if err != nil {
			return nil, fmt.Errorf("compile %s: %w", name, err)
		}
		validator.schemas[schemaName(name)] = schema
	}
	return validator, nil
}

func schemaName(file string) string {
	return strings.TrimSuffix(path.Base(file), ".schema.json")
}

// DecodeWireValue scans raw wire JSON, decodes it with json.Number, and
// normalizes safe integral JSON numbers (such as `2.0`) to int64.
func DecodeWireValue(raw []byte) (any, error) {
	return DecodeJSONValueWithLimit(raw, maxInputBytes)
}

// DecodeJSONValueWithLimit scans raw JSON using a custom byte cap, decodes it
// with json.Number, and normalizes safe integral numbers to int64.
func DecodeJSONValueWithLimit(raw []byte, limit int) (any, error) {
	if failure := ScanJSONWithLimit(raw, limit); failure != nil {
		return nil, failure
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	return normalizeIntegralNumbers(value), nil
}

func normalizeIntegralNumbers(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		for key, nested := range typed {
			typed[key] = normalizeIntegralNumbers(nested)
		}
		return typed
	case []any:
		for index, nested := range typed {
			typed[index] = normalizeIntegralNumbers(nested)
		}
		return typed
	case json.Number:
		if integer, err := typed.Int64(); err == nil {
			return integer
		}
		if number, err := typed.Float64(); err == nil {
			if math.Trunc(number) == number && number >= -9007199254740991 && number <= 9007199254740991 {
				return int64(number)
			}
			return number
		}
		return typed
	default:
		return value
	}
}

// Validate checks an already raw-scanned value against a named schema.
func (v *Validator) Validate(schemaName string, value any) error {
	schema, ok := v.schemas[schemaName]
	if !ok {
		return fmt.Errorf("unknown contract %q", schemaName)
	}
	if err := schema.Validate(value); err != nil {
		return fmt.Errorf("schema_invalid: %w", err)
	}
	return nil
}

// Count reports the number of compiled contracts.
func (v *Validator) Count() int {
	return len(v.schemas)
}

// EmbeddedSchema returns one embedded schema document.
func EmbeddedSchema(name string) ([]byte, error) {
	return schemaFiles.ReadFile("schemas/" + name + ".schema.json")
}

// EmbeddedSchemaNames lists every embedded schema name.
func EmbeddedSchemaNames() ([]string, error) {
	names, err := fs.Glob(schemaFiles, "schemas/*.schema.json")
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	var result []string
	for _, name := range names {
		result = append(result, schemaName(name))
	}
	return result, nil
}

// SchemaDialect returns the declared JSON Schema dialect.
func SchemaDialect(name string) (string, error) {
	raw, err := EmbeddedSchema(name)
	if err != nil {
		return "", err
	}
	var document struct {
		Schema string `json:"$schema"`
	}
	if err := json.Unmarshal(raw, &document); err != nil {
		return "", err
	}
	return document.Schema, nil
}
