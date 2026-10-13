package agent

import "sort"

// Obj builds a strict OpenAI JSON-schema object node: additionalProperties is
// always false and EVERY property is required (strict mode mandates both).
// Optional fields are expressed as nullable types instead.
func Obj(props map[string]any) map[string]any {
	required := make([]string, 0, len(props))
	for k := range props {
		required = append(required, k)
	}
	sort.Strings(required) // deterministic output
	return map[string]any{
		"type":                 "object",
		"properties":           props,
		"required":             required,
		"additionalProperties": false,
	}
}

// Arr is an array of items.
func Arr(items map[string]any) map[string]any {
	return map[string]any{"type": "array", "items": items}
}

// NullObj makes an object schema nullable.
func NullObj(o map[string]any) map[string]any {
	return map[string]any{"anyOf": []any{o, map[string]any{"type": "null"}}}
}

// EnumStr is a string restricted to vals.
func EnumStr(vals ...string) map[string]any {
	return map[string]any{"type": "string", "enum": vals}
}

// Leaf types.
var (
	Str     = map[string]any{"type": "string"}
	Int     = map[string]any{"type": "integer"}
	Bool    = map[string]any{"type": "boolean"}
	NullStr = map[string]any{"type": []string{"string", "null"}}
)
