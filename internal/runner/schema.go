package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"regexp"
	"strings"
)

func (w *wire) schema(_ context.Context, data []byte) ([]byte, error) {
	if len(data) == 0 || len(data) >= maxFrame {
		return nil, errors.New("turn requires a bounded output schema")
	}
	root, err := decodeJSON(data)
	if err != nil {
		return nil, err
	}
	normalized, err := normalizeSchema(root, root, nil)
	if err != nil {
		return nil, err
	}
	return json.Marshal(normalized)
}

func decodeJSON(data []byte) (any, error) {
	if !json.Valid(data) {
		return nil, errors.New("expected exactly one JSON value")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var value any
	err := dec.Decode(&value)
	return value, err
}

func normalizeSchema(value, root any, refs []string) (map[string]any, error) {
	source, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("expected schema object")
	}
	normalized := make(map[string]any, len(source))
	for key, v := range source {
		switch key {
		case "$id", "$defs", "definitions":
		case "$ref", "title", "description", "type", "enum", "anyOf", "properties", "required", "additionalProperties", "items", "minimum", "maximum", "pattern":
			normalized[key] = v
		default:
			return nil, fmt.Errorf("unsupported schema keyword %q", key)
		}
	}
	if raw, exists := normalized["$ref"]; exists {
		ref, ok := raw.(string)
		if !ok || !strings.HasPrefix(ref, "#/") {
			return nil, errors.New("schema reference must be a local JSON Pointer")
		}
		for key := range normalized {
			if key != "$ref" && key != "description" {
				return nil, errors.New("schema reference has unsupported siblings")
			}
		}
		for _, previous := range refs {
			if previous == ref {
				return nil, errors.New("cyclic schema reference")
			}
		}
		target := root
		for _, piece := range strings.Split(ref[2:], "/") {
			object, ok := target.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("unknown schema reference %q", ref)
			}
			target = object[strings.NewReplacer("~1", "/", "~0", "~").Replace(piece)]
		}
		return normalizeSchema(target, root, append(refs, ref))
	}
	if value, exists := normalized["type"]; exists {
		names, ok := value.([]any)
		if !ok {
			names = []any{value}
		}
		if len(names) == 0 {
			return nil, errors.New("invalid schema type")
		}
		for _, name := range names {
			switch name {
			case "object", "array", "string", "boolean", "null", "number", "integer":
			default:
				return nil, errors.New("invalid schema type")
			}
		}
	}
	if value, exists := normalized["properties"]; exists {
		properties, ok := value.(map[string]any)
		if !ok {
			return nil, errors.New("invalid schema properties")
		}
		projected := make(map[string]any, len(properties))
		for name, property := range properties {
			child, err := normalizeSchema(property, root, refs)
			if err != nil {
				return nil, err
			}
			projected[name] = child
		}
		normalized["properties"] = projected
	}
	if value, exists := normalized["required"]; exists {
		required, ok := value.([]any)
		if !ok {
			return nil, errors.New("invalid required properties")
		}
		for _, key := range required {
			if _, ok := key.(string); !ok {
				return nil, errors.New("invalid required property name")
			}
		}
	}
	if value, exists := normalized["additionalProperties"]; exists {
		if _, ok := value.(bool); !ok {
			return nil, errors.New("invalid additionalProperties")
		}
	}
	if value, exists := normalized["items"]; exists {
		child, err := normalizeSchema(value, root, refs)
		if err != nil {
			return nil, err
		}
		normalized["items"] = child
	}
	if raw, exists := normalized["anyOf"]; exists {
		branches, ok := raw.([]any)
		if !ok || len(branches) == 0 {
			return nil, errors.New("invalid anyOf")
		}
		projected := make([]any, len(branches))
		for i, branch := range branches {
			child, err := normalizeSchema(branch, root, refs)
			if err != nil {
				return nil, err
			}
			projected[i] = child
		}
		normalized["anyOf"] = projected
	}
	if raw, exists := normalized["pattern"]; exists {
		pattern, ok := raw.(string)
		if !ok {
			return nil, errors.New("schema pattern must be a string")
		}
		if _, err := regexp.Compile(pattern); err != nil {
			return nil, fmt.Errorf("unsupported schema pattern: %w", err)
		}
	}
	var limits [2]*big.Rat
	for i, key := range []string{"minimum", "maximum"} {
		if raw, exists := normalized[key]; exists {
			number, ok := raw.(json.Number)
			if !ok {
				return nil, fmt.Errorf("schema %s must be numeric", key)
			}
			bound, ok := new(big.Rat).SetString(string(number))
			if !ok {
				return nil, fmt.Errorf("invalid schema %s", key)
			}
			limits[i] = bound
		}
	}
	if limits[0] != nil && limits[1] != nil && limits[0].Cmp(limits[1]) > 0 {
		return nil, errors.New("schema minimum exceeds maximum")
	}
	if raw, exists := normalized["enum"]; exists {
		choices, ok := raw.([]any)
		if !ok || len(choices) == 0 {
			return nil, errors.New("invalid enum")
		}
	}
	return normalized, nil
}

func (w *wire) validate(schema []byte, final string) error {
	contract, err := decodeJSON(schema)
	if err != nil {
		return err
	}
	value, err := decodeJSON([]byte(final))
	if err != nil || !matchesSchema(value, contract.(map[string]any)) {
		return errors.New("final answer is missing or does not match the output schema")
	}
	return nil
}

func matchesSchema(value any, schema map[string]any) bool {
	if raw, exists := schema["type"]; exists {
		names, ok := raw.([]any)
		if !ok {
			names = []any{raw}
		}
		matched := false
		for _, name := range names {
			matched = matched || matchesType(value, name.(string))
		}
		if !matched {
			return false
		}
	}
	if choices, ok := schema["enum"].([]any); ok {
		found := false
		for _, choice := range choices {
			found = found || equalJSON(choice, value)
		}
		if !found {
			return false
		}
	}
	if branches, ok := schema["anyOf"].([]any); ok {
		found := false
		for _, branch := range branches {
			found = found || matchesSchema(value, branch.(map[string]any))
		}
		if !found {
			return false
		}
	}
	switch v := value.(type) {
	case string:
		if pattern, ok := schema["pattern"].(string); ok {
			matched, err := regexp.MatchString(pattern, v)
			if err != nil || !matched {
				return false
			}
		}
	case json.Number:
		for i, key := range []string{"minimum", "maximum"} {
			if raw, ok := schema[key].(json.Number); ok {
				actual, actualOK := new(big.Rat).SetString(string(v))
				bound, boundOK := new(big.Rat).SetString(string(raw))
				if !actualOK || !boundOK {
					return false
				}
				cmp := actual.Cmp(bound)
				if (i == 0 && cmp < 0) || (i == 1 && cmp > 0) {
					return false
				}
			}
		}

	case []any:
		if item, ok := schema["items"].(map[string]any); ok {
			for _, element := range v {
				if !matchesSchema(element, item) {
					return false
				}
			}
		}
	case map[string]any:
		if required, ok := schema["required"].([]any); ok {
			for _, name := range required {
				if _, exists := v[name.(string)]; !exists {
					return false
				}
			}
		}
		properties, _ := schema["properties"].(map[string]any)
		for key, element := range v {
			if child, ok := properties[key].(map[string]any); ok {
				if !matchesSchema(element, child) {
					return false
				}
			} else if schema["additionalProperties"] == false {
				return false
			}
		}
	}
	return true
}

func matchesType(value any, name string) bool {
	switch v := value.(type) {
	case nil:
		return name == "null"
	case string:
		return name == "string"
	case bool:
		return name == "boolean"
	case []any:
		return name == "array"
	case map[string]any:
		return name == "object"
	case json.Number:
		if name == "number" {
			return true
		}
		if name == "integer" {
			number, ok := new(big.Rat).SetString(string(v))
			return ok && number.IsInt()
		}
	}
	return false
}

func equalJSON(left, right any) bool {
	switch l := left.(type) {
	case json.Number:
		r, ok := right.(json.Number)
		if !ok {
			return false
		}
		a, aOK := new(big.Rat).SetString(string(l))
		b, bOK := new(big.Rat).SetString(string(r))
		return aOK && bOK && a.Cmp(b) == 0
	case []any:
		r, ok := right.([]any)
		if !ok || len(l) != len(r) {
			return false
		}
		for i, v := range l {
			if !equalJSON(v, r[i]) {
				return false
			}
		}
		return true
	case map[string]any:
		r, ok := right.(map[string]any)
		if !ok || len(l) != len(r) {
			return false
		}
		for key, v := range l {
			other, exists := r[key]
			if !exists || !equalJSON(v, other) {
				return false
			}
		}
		return true
	default:
		return reflect.DeepEqual(left, right)
	}
}
