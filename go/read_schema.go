package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"math/big"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"
)

type readSchema struct {
	types      []string
	properties map[string]*readSchema
	required   []string
	enum       []any
	items      *readSchema
	maxLength  *big.Int
	additional *readSchema
	closed     bool
}

func parseReadSchema(raw json.RawMessage) (*readSchema, error) {
	value, err := decodeReadJSON(raw)
	if err != nil {
		return nil, err
	}
	return compileReadSchema(value, "$")
}

func decodeReadJSON(raw json.RawMessage) (any, error) {
	if !json.Valid(raw) {
		return nil, fmt.Errorf("expected a JSON value")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	var value any
	err := d.Decode(&value)
	return value, err
}

func compileReadSchema(value any, at string) (*readSchema, error) {
	obj, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%s must be a schema object", at)
	}
	s := &readSchema{}
	for _, k := range slices.Sorted(maps.Keys(obj)) {
		v := obj[k]
		here := readProperty(at, k)
		switch k {
		case "type":
			if one, ok := v.(string); ok {
				v = []any{one}
			}
			var ok bool
			if s.types, ok = readStrings(v); !ok || len(s.types) == 0 {
				return nil, fmt.Errorf("%s must contain JSON types", here)
			}
			for _, typ := range s.types {
				switch typ {
				case "object", "array", "string", "boolean", "null", "number", "integer":
				default:
					return nil, fmt.Errorf("%s has unknown type %q", here, typ)
				}
			}
		case "properties":
			properties, ok := v.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("%s must be an object", here)
			}
			s.properties = make(map[string]*readSchema, len(properties))
			for _, name := range slices.Sorted(maps.Keys(properties)) {
				child, err := compileReadSchema(properties[name], readProperty(here, name))
				if err != nil {
					return nil, err
				}
				s.properties[name] = child
			}
		case "required":
			var ok bool
			if s.required, ok = readStrings(v); !ok {
				return nil, fmt.Errorf("%s must be an array of strings", here)
			}
		case "enum":
			var ok bool
			if s.enum, ok = v.([]any); !ok || len(s.enum) == 0 {
				return nil, fmt.Errorf("%s must be a nonempty array", here)
			}
			for i, choice := range s.enum {
				s.enum[i] = canonicalReadValue(choice)
			}
		case "items":
			var err error
			if s.items, err = compileReadSchema(v, here); err != nil {
				return nil, err
			}
		case "maxLength":
			n, ok := v.(json.Number)
			if ok {
				// No string can exceed this limit if it is larger than an int.
				coefficient, exponent := readNumber(n)
				if !strings.HasPrefix(coefficient, "-") && exponent.Sign() >= 0 {
					s.maxLength = new(big.Int)
					if len(coefficient) <= 20 && exponent.Cmp(big.NewInt(20)) <= 0 {
						s.maxLength.SetString(coefficient+strings.Repeat("0", int(exponent.Int64())), 10)
					} else {
						s.maxLength.Lsh(big.NewInt(1), 64)
					}
				}
			}
			if s.maxLength == nil {
				return nil, fmt.Errorf("%s must be a nonnegative integer", here)
			}
		case "additionalProperties":
			if allowed, ok := v.(bool); ok {
				s.closed = !allowed
			} else {
				var err error
				if s.additional, err = compileReadSchema(v, here); err != nil {
					return nil, err
				}
			}
		case "$schema", "title", "description", "$comment", "examples", "default":
			// Schema metadata does not affect validation.
		default:
			return nil, fmt.Errorf("%s is unsupported", here)
		}
	}
	return s, nil
}

func readStrings(v any) ([]string, bool) {
	items, ok := v.([]any)
	if !ok {
		return nil, false
	}
	strings := make([]string, len(items))
	for i, item := range items {
		if strings[i], ok = item.(string); !ok {
			return nil, false
		}
	}
	return strings, true
}

// readNumber compares JSON decimals exactly without expanding large exponents.
func readNumber(n json.Number) (string, *big.Int) {
	mantissa, exp, hasExp := strings.Cut(strings.ToLower(n.String()), "e")
	exponent := new(big.Int)
	if hasExp {
		exponent.SetString(exp, 10)
	}
	negative := strings.HasPrefix(mantissa, "-")
	whole, fraction, _ := strings.Cut(strings.TrimPrefix(mantissa, "-"), ".")
	digits := strings.TrimLeft(whole+fraction, "0")
	if digits == "" {
		return "0", exponent.SetInt64(0)
	}
	coefficient := strings.TrimRight(digits, "0")
	exponent.Add(exponent, big.NewInt(int64(len(digits)-len(coefficient)-len(fraction))))
	if negative {
		coefficient = "-" + coefficient
	}
	return coefficient, exponent
}

func canonicalReadValue(v any) any {
	switch x := v.(type) {
	case json.Number:
		coefficient, exponent := readNumber(x)
		return json.Number(coefficient + "e" + exponent.String())
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = canonicalReadValue(item)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for name, value := range x {
			out[name] = canonicalReadValue(value)
		}
		return out
	default:
		return v
	}
}

func readProperty(at, key string) string {
	if key != "" && strings.IndexFunc(key, func(c rune) bool {
		return !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_')
	}) == -1 {
		return at + "." + key
	}
	return fmt.Sprintf("%s[%q]", at, key)
}

func (s *readSchema) validate(v any, at string, problems *[]string) {
	if len(*problems) >= 16 {
		return
	}
	add := func(place, detail string) {
		if len(*problems) < 16 {
			*problems = append(*problems, place+": "+detail)
		}
	}
	kind := "null"
	integer := false
	switch x := v.(type) {
	case bool:
		kind = "boolean"
	case string:
		kind = "string"
	case json.Number:
		kind = "number"
		_, exponent := readNumber(x)
		integer = exponent.Sign() >= 0
	case []any:
		kind = "array"
	case map[string]any:
		kind = "object"
	}
	if len(s.types) > 0 && !slices.Contains(s.types, kind) && !(integer && slices.Contains(s.types, "integer")) {
		add(at, "expected "+strings.Join(s.types, " or ")+", got "+kind)
		return
	}
	if len(s.enum) > 0 && !slices.ContainsFunc(s.enum, func(choice any) bool { return reflect.DeepEqual(v, choice) }) {
		add(at, "value is outside the enum")
	}
	switch x := v.(type) {
	case string:
		if s.maxLength != nil && s.maxLength.Cmp(big.NewInt(int64(utf8.RuneCountInString(x)))) < 0 {
			add(at, "exceeds maxLength "+s.maxLength.String())
		}
	case []any:
		if s.items != nil {
			for i, item := range x {
				if len(*problems) >= 16 {
					break
				}
				s.items.validate(item, fmt.Sprintf("%s[%d]", at, i), problems)
			}
		}
	case map[string]any:
		for _, name := range s.required {
			if _, ok := x[name]; !ok {
				add(readProperty(at, name), "required property is missing")
			}
		}
		for _, name := range slices.Sorted(maps.Keys(x)) {
			if len(*problems) >= 16 {
				break
			}
			p := readProperty(at, name)
			if child, ok := s.properties[name]; ok {
				child.validate(x[name], p, problems)
			} else if s.closed {
				add(p, "additional property is forbidden")
			} else if s.additional != nil {
				s.additional.validate(x[name], p, problems)
			}
		}
	}
}

func submitReadAnswer(schema *readSchema, arguments string) (json.RawMessage, string, error) {
	var args map[string]json.RawMessage
	if err := json.Unmarshal([]byte(arguments), &args); err != nil || args == nil {
		return nil, digest(arguments), fmt.Errorf("invalid tool arguments: expected an object with answer")
	}
	raw, ok := args["answer"]
	if !ok {
		return nil, "missing-answer", fmt.Errorf("answer is required")
	}
	value, err := decodeReadJSON(raw)
	if err != nil {
		return nil, digest(string(raw)), err
	}
	if schema == nil {
		return raw, "", nil
	}
	value = canonicalReadValue(value)
	var problems []string
	schema.validate(value, "$", &problems)
	if len(problems) > 0 {
		b, _ := json.Marshal(value)
		return nil, digest(string(b)), fmt.Errorf("answer failed schema validation:\n%s", strings.Join(problems, "\n"))
	}
	return raw, "", nil
}
