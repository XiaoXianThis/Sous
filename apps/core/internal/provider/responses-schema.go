package provider

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"math"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"
)

var errResponsesToolArguments = errors.New("Responses tool arguments do not match their declared schema")

// Some Responses gateways reject uniqueItems in function parameters. Preserve
// the constraint in prose and validate affected calls against the original
// schema locally. External refs are never fetched by the validator.
func responsesFunctionSchema(raw json.RawMessage) (json.RawMessage, *jsonschema.Resolved, error) {
	raw = emptySchema(raw)
	wire, changed, err := responsesSchemaNode(raw)
	if err != nil || !changed {
		return wire, nil, err
	}
	var original jsonschema.Schema
	if json.Unmarshal(raw, &original) != nil {
		return nil, nil, errors.New("cannot read original Responses function schema")
	}
	resolved, err := original.Resolve(nil)
	if err != nil {
		return nil, nil, errors.New("cannot resolve original Responses function schema locally")
	}
	return wire, resolved, nil
}

func responsesSchemaNode(raw json.RawMessage) (json.RawMessage, bool, error) {
	var node map[string]json.RawMessage
	if json.Unmarshal(raw, &node) != nil || node == nil {
		return raw, false, nil // boolean schemas and non-schema values
	}
	changed := false
	if value, ok := node["uniqueItems"]; ok && (bytes.Equal(value, []byte("true")) || bytes.Equal(value, []byte("false"))) {
		delete(node, "uniqueItems")
		changed = true
		if bytes.Equal(value, []byte("true")) {
			var description string
			_ = json.Unmarshal(node["description"], &description)
			const constraint = "Array items must be unique; do not include duplicates."
			node["description"], _ = json.Marshal(strings.TrimSpace(description + " " + constraint))
		}
	}
	// Only traverse schema positions. Property names, defaults, examples,
	// enum members and extension payloads are not schema keywords.
	for _, key := range []string{"properties", "patternProperties", "$defs", "definitions", "dependentSchemas", "dependencies"} {
		var children map[string]json.RawMessage
		if json.Unmarshal(node[key], &children) != nil {
			continue
		}
		local := false
		for name, child := range children {
			wire, childChanged, err := responsesSchemaNode(child)
			if err != nil {
				return nil, false, err
			}
			if childChanged {
				children[name], local = wire, true
			}
		}
		if local {
			node[key], _ = json.Marshal(children)
			changed = true
		}
	}
	for _, key := range []string{"additionalProperties", "unevaluatedProperties", "propertyNames", "items", "additionalItems", "unevaluatedItems", "contains", "allOf", "anyOf", "oneOf", "prefixItems", "not", "if", "then", "else", "contentSchema"} {
		value, ok := node[key]
		if !ok {
			continue
		}
		var children []json.RawMessage
		if json.Unmarshal(value, &children) != nil || children == nil {
			wire, childChanged, err := responsesSchemaNode(value)
			if err != nil {
				return nil, false, err
			}
			if childChanged {
				node[key], changed = wire, true
			}
			continue
		}
		local := false
		for i, child := range children {
			wire, childChanged, err := responsesSchemaNode(child)
			if err != nil {
				return nil, false, err
			}
			if childChanged {
				children[i], local = wire, true
			}
		}
		if local {
			node[key], _ = json.Marshal(children)
			changed = true
		}
	}
	if !changed {
		return raw, false, nil
	}
	wire, err := json.Marshal(node)
	return wire, true, err
}

func validateResponsesToolArguments(schema *jsonschema.Resolved, raw json.RawMessage) *ArgumentIssue {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	args, err := responsesArgumentValue(d, 0)
	if !utf8.Valid(raw) || err != nil || d.Decode(new(any)) != io.EOF {
		return &ArgumentIssue{"", "json", "Send one valid JSON argument object without duplicate keys."}
	}
	if schema.Validate(args) == nil {
		return nil
	}
	// Do not parse or expose validator errors: they may contain arbitrary
	// argument values and keys. Locate common failures from declared fields.
	remaining := 256
	if issue := responsesArgumentIssue(schema.Schema(), args, "", &remaining); issue != nil {
		return issue
	}
	return &ArgumentIssue{"", "schema", "Match the declared argument schema; omit optional fields rather than sending unsupported nulls."}
}

var responsesUniqueItems, _ = (&jsonschema.Schema{UniqueItems: true}).Resolve(nil)

func responsesArgumentIssue(s *jsonschema.Schema, value any, pointer string, remaining *int) *ArgumentIssue {
	if s == nil || *remaining <= 0 {
		return nil
	}
	*remaining -= 1
	kind := responsesArgumentType(value)
	if kind == "null" && (s.Type != "" || len(s.Types) != 0) && s.Type != "null" && !slices.Contains(s.Types, "null") {
		return &ArgumentIssue{pointer, "type", "Use the declared non-null type, or omit this field if optional."}
	}
	if s.Type != "" && s.Type != kind && !(s.Type == "number" && kind == "integer") {
		expectation := "Use the JSON type declared for this field."
		if s.Type == "integer" {
			expectation = "Use a whole JSON integer, without a fractional part."
			if pointer == "/deadline" {
				expectation = "Use a future Unix timestamp in whole milliseconds, without a fractional part."
			}
		}
		return &ArgumentIssue{pointer, "type", expectation}
	}
	if len(s.Enum) != 0 {
		// Use the validator's own JSON equality, including numeric equivalence.
		if enum, err := (&jsonschema.Schema{Enum: s.Enum}).Resolve(nil); err == nil && enum.Validate(value) != nil {
			return &ArgumentIssue{pointer, "enum", "Use one of the choices declared in the schema."}
		}
	}
	switch v := value.(type) {
	case string:
		n := utf8.RuneCountInString(v)
		if s.MinLength != nil && n < *s.MinLength {
			return &ArgumentIssue{pointer, "minLength", "Meet the declared minimum string length."}
		}
		if s.MaxLength != nil && n > *s.MaxLength {
			return &ArgumentIssue{pointer, "maxLength", "Stay within the declared maximum string length."}
		}
		if s.Pattern != "" {
			if ok, err := regexp.MatchString(s.Pattern, v); err == nil && !ok {
				return &ArgumentIssue{pointer, "pattern", "Match the format declared in the schema."}
			}
		}
	case map[string]any:
		declared := 0
		for _, name := range slices.Sorted(maps.Keys(s.Properties)) {
			child, present := v[name]
			if present {
				declared++
			}
			p, ok := argumentPointer(pointer, name)
			if !ok {
				continue
			}
			if present {
				if issue := responsesArgumentIssue(s.Properties[name], child, p, remaining); issue != nil {
					return issue
				}
			} else if slices.Contains(s.Required, name) {
				return &ArgumentIssue{p, "required", "Include this required field."}
			}
		}
		// The resolver represents false as {"not":{}}. Point to the closed
		// object itself, never to the undeclared name supplied by the model.
		if declared < len(v) && len(s.PatternProperties) == 0 && s.AdditionalProperties != nil &&
			s.AdditionalProperties.Not != nil && reflect.ValueOf(*s.AdditionalProperties.Not).IsZero() {
			return &ArgumentIssue{pointer, "additionalProperties", "Remove fields not declared for this object."}
		}
	case []any:
		if s.MinItems != nil && len(v) < *s.MinItems {
			return &ArgumentIssue{pointer, "minItems", "Include at least the declared minimum number of items."}
		}
		if s.MaxItems != nil && len(v) > *s.MaxItems {
			return &ArgumentIssue{pointer, "maxItems", "Stay within the declared maximum number of items."}
		}
		if s.UniqueItems && responsesUniqueItems.Validate(v) != nil {
			return &ArgumentIssue{pointer, "uniqueItems", "Array items must be unique; remove duplicates."}
		}
		if s.Items != nil && len(s.PrefixItems) == 0 {
			for i, child := range v {
				if p, ok := argumentPointer(pointer, strconv.Itoa(i)); ok && *remaining > 0 {
					if issue := responsesArgumentIssue(s.Items, child, p, remaining); issue != nil {
						return issue
					}
				} else {
					break
				}
			}
		}
	}
	return nil
}

func responsesArgumentType(value any) string {
	switch v := value.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case bool:
		return "boolean"
	case int64:
		return "integer"
	case float64:
		if v == math.Trunc(v) {
			return "integer"
		}
		return "number"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	}
	return ""
}

func argumentPointer(parent, field string) (string, bool) {
	if field == "" || len(parent)+1+len(field) > 128 {
		return "", false
	}
	for _, c := range field {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return "", false
		}
	}
	return parent + "/" + field, true
}

// Decode without letting repeated object keys hide an invalid array from
// validation. Keep integer arguments exact rather than coercing them to float.
func responsesArgumentValue(d *json.Decoder, depth int) (any, error) {
	if depth >= 64 {
		return nil, errResponsesToolArguments
	}
	token, err := d.Token()
	if err != nil {
		return nil, err
	}
	switch token := token.(type) {
	case json.Number:
		if n, err := token.Int64(); err == nil {
			return n, nil
		}
		if n, err := token.Float64(); err == nil {
			return n, nil
		}
		return nil, errResponsesToolArguments
	case json.Delim:
		if token == '{' {
			out := map[string]any{}
			for d.More() {
				key, err := d.Token()
				name, ok := key.(string)
				if err != nil || !ok {
					return nil, errResponsesToolArguments
				}
				if _, exists := out[name]; exists {
					return nil, errResponsesToolArguments
				}
				out[name], err = responsesArgumentValue(d, depth+1)
				if err != nil {
					return nil, err
				}
			}
			_, err := d.Token()
			return out, err
		}
		if token == '[' {
			out := []any{}
			for d.More() {
				item, err := responsesArgumentValue(d, depth+1)
				if err != nil {
					return nil, err
				}
				out = append(out, item)
			}
			_, err := d.Token()
			return out, err
		}
		return nil, errResponsesToolArguments
	default:
		return token, nil
	}
}
