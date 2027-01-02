package events

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strconv"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

const (
	envelopeSchemaKey = "envelope.v1"
	schemaBaseURL     = "https://galaxify.local/schemas/"
)

//go:embed schemas/*.json
var embeddedSchemas embed.FS

// SchemaValidator validates serialized Galaxify event envelopes and versioned
// payloads against the canonical Draft 2020-12 JSON Schemas.
type SchemaValidator interface {
	ValidateEnvelope(eventType string, raw []byte) error
	ValidatePayload(eventType string, rawPayload []byte) error
}

type jsonSchemaValidator struct {
	envelope *jsonschema.Schema
	payloads map[string]*jsonschema.Schema
}

var (
	defaultValidatorOnce sync.Once
	defaultValidator     SchemaValidator
	defaultValidatorErr  error
)

// DefaultSchemaValidator returns the process-wide SchemaValidator compiled from
// the embedded schemas under pkg/events/schemas/.
func DefaultSchemaValidator() SchemaValidator {
	defaultValidatorOnce.Do(func() {
		defaultValidator, defaultValidatorErr = newSchemaValidator(embeddedSchemas)
	})
	if defaultValidatorErr != nil {
		panic(fmt.Sprintf("events: compile embedded JSON schemas: %v", defaultValidatorErr))
	}
	return defaultValidator
}

func newSchemaValidator(fsys fs.FS) (*jsonSchemaValidator, error) {
	entries, err := fs.ReadDir(fsys, "schemas")
	if err != nil {
		return nil, fmt.Errorf("read schemas dir: %w", err)
	}

	compiler := jsonschema.NewCompiler()
	compiler.DefaultDraft(jsonschema.Draft2020)
	compiler.AssertFormat()

	payloads := make(map[string]*jsonschema.Schema, len(entries))
	var envelopeSchema *jsonschema.Schema

	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		key := strings.TrimSuffix(entry.Name(), ".json")
		raw, err := fs.ReadFile(fsys, path.Join("schemas", entry.Name()))
		if err != nil {
			return nil, fmt.Errorf("read schema %s: %w", entry.Name(), err)
		}
		doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
		if err != nil {
			return nil, fmt.Errorf("parse schema %s: %w", entry.Name(), err)
		}
		url := schemaBaseURL + entry.Name()
		if err := compiler.AddResource(url, doc); err != nil {
			return nil, fmt.Errorf("add schema resource %s: %w", entry.Name(), err)
		}
		compiled, err := compiler.Compile(url)
		if err != nil {
			return nil, fmt.Errorf("compile schema %s: %w", entry.Name(), err)
		}
		if key == envelopeSchemaKey {
			envelopeSchema = compiled
			continue
		}
		payloads[key] = compiled
	}

	if envelopeSchema == nil {
		return nil, fmt.Errorf("missing required schema %s.json", envelopeSchemaKey)
	}

	return &jsonSchemaValidator{
		envelope: envelopeSchema,
		payloads: payloads,
	}, nil
}

// ValidateEnvelope validates raw envelope bytes against envelope.v1.json,
// enforces env.event_type == eventType, and validates the embedded payload
// against <event_type>.v<payload.version>.json.
func (v *jsonSchemaValidator) ValidateEnvelope(eventType string, raw []byte) error {
	doc, err := decodeStrictJSON(raw)
	if err != nil {
		return fmt.Errorf("invalid envelope JSON: %w", err)
	}
	if err := v.envelope.Validate(doc); err != nil {
		return fmt.Errorf("envelope v1 schema: %w", err)
	}

	envMap, ok := doc.(map[string]any)
	if !ok {
		return errors.New("envelope must be a JSON object")
	}

	envEventType, _ := envMap["event_type"].(string)
	if envEventType != eventType {
		return fmt.Errorf("envelope event_type %q does not match routing key %q", envEventType, eventType)
	}

	return v.validateDecodedPayload(eventType, envMap["payload"])
}

// ValidatePayload validates raw payload bytes for eventType against
// <event_type>.v<payload.version>.json.
func (v *jsonSchemaValidator) ValidatePayload(eventType string, rawPayload []byte) error {
	doc, err := decodeStrictJSON(rawPayload)
	if err != nil {
		return fmt.Errorf("invalid payload JSON: %w", err)
	}
	return v.validateDecodedPayload(eventType, doc)
}

func (v *jsonSchemaValidator) validateDecodedPayload(eventType string, payload any) error {
	payloadMap, ok := payload.(map[string]any)
	if !ok {
		return fmt.Errorf("payload for %q must be a JSON object", eventType)
	}

	rawVersion, exists := payloadMap["version"]
	if !exists {
		return fmt.Errorf("payload for %q missing required version field", eventType)
	}

	version, err := parseStrictInt64(rawVersion)
	if err != nil {
		return fmt.Errorf("payload for %q has invalid version %v: %w", eventType, rawVersion, err)
	}

	key := fmt.Sprintf("%s.v%d", eventType, version)
	schema, ok := v.payloads[key]
	if !ok {
		return fmt.Errorf("unsupported schema %s", key)
	}

	if err := schema.Validate(payload); err != nil {
		return fmt.Errorf("payload schema %s: %w", key, err)
	}
	return nil
}

func decodeStrictJSON(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()

	var doc any
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, errors.New("unexpected trailing data after JSON value")
	}
	return doc, nil
}

func parseStrictInt64(v any) (int64, error) {
	num, ok := v.(json.Number)
	if !ok {
		return 0, errors.New("must be an integer")
	}
	i, err := strconv.ParseInt(num.String(), 10, 64)
	if err != nil {
		return 0, errors.New("must be a base-10 integer")
	}
	return i, nil
}
