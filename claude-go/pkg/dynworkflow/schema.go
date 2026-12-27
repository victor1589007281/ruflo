package dynworkflow

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

// canonicalizeSchemaRoundTrip marshals/unmarshals a schema supplied by JS so
// all nested values are plain JSON types (map[string]any / []any / float64...).
func canonicalizeSchema(v any) (map[string]any, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("schema must be a JSON Schema object")
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("schema is not JSON-serializable: %w", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("schema is not valid JSON: %w", err)
	}
	return out, nil
}

// ValidateRootSchema validates the root requirements enforced by Claude:
// {type:'object', properties:{...}} and required ⊆ properties.
func ValidateRootSchema(schema map[string]any) error {
	if schema == nil {
		return fmt.Errorf("schema must be an object")
	}
	typ, ok := schema["type"].(string)
	if !ok || typ != "object" {
		return fmt.Errorf("schema root must have type: \"object\"")
	}
	propsRaw, ok := schema["properties"]
	if !ok {
		return fmt.Errorf("schema root must have properties: {...}")
	}
	props, ok := propsRaw.(map[string]any)
	if !ok {
		return fmt.Errorf("schema root properties must be an object")
	}
	if reqRaw, ok := schema["required"]; ok && reqRaw != nil {
		reqList, ok := reqRaw.([]any)
		if !ok {
			return fmt.Errorf("schema root required must be an array of property names")
		}
		seen := map[string]bool{}
		for _, r := range reqList {
			name, ok := r.(string)
			if !ok || name == "" {
				return fmt.Errorf("schema root required must contain only non-empty strings")
			}
			if seen[name] {
				return fmt.Errorf("schema root required contains duplicate %q", name)
			}
			seen[name] = true
			if _, exists := props[name]; !exists {
				return fmt.Errorf("schema is unsatisfiable: required property %q is not declared in properties", name)
			}
		}
	}
	// Reject structurally invalid property schemas early.
	for name, ps := range props {
		switch ps.(type) {
		case map[string]any, bool:
		default:
			return fmt.Errorf("schema property %q must be a schema object or boolean", name)
		}
	}
	if ap, ok := schema["additionalProperties"]; ok {
		switch ap.(type) {
		case bool, map[string]any:
		default:
			return fmt.Errorf("schema additionalProperties must be a boolean or schema object")
		}
	}
	return nil
}

// schemaInstruction builds the prompt suffix that forces JSON-only output.
func schemaInstruction(schema map[string]any) string {
	raw, _ := json.MarshalIndent(schema, "", "  ")
	return "\n\n---\nIMPORTANT: Return your final answer as a single JSON value conforming to this JSON Schema. " +
		"Return ONLY the JSON — no prose, no explanations, no markdown code fences.\nJSON Schema:\n" + string(raw)
}

// ParseStructuredResult extracts the JSON value from a subagent's final text
// and validates it against the schema.
func ParseStructuredResult(text string, schema map[string]any) (any, error) {
	v, err := extractJSONValue(text)
	if err != nil {
		return nil, err
	}
	if err := validateAgainstSchema(schema, v, "$"); err != nil {
		return nil, err
	}
	return v, nil
}

func extractJSONValue(text string) (any, error) {
	s := strings.TrimSpace(text)
	if s == "" {
		return nil, fmt.Errorf("empty response; expected JSON")
	}
	candidates := []string{s}
	// Fenced code blocks: ```json ... ``` or ``` ... ```
	fenceRe := regexp.MustCompile("(?s)```(?:json|JSON)?\\s*\\n?(.*?)```")
	for _, m := range fenceRe.FindAllStringSubmatch(s, -1) {
		if c := strings.TrimSpace(m[1]); c != "" {
			candidates = append(candidates, c)
		}
	}
	// Balanced object/array substrings starting at the first { or [.
	for _, open := range []int{strings.Index(s, "{"), strings.Index(s, "[")} {
		if open >= 0 {
			if sub := balancedJSONAt(s, open); sub != "" {
				candidates = append(candidates, sub)
			}
		}
	}
	// Try fenced candidates after direct parse; also try first { and first [ in
	// whichever order they appear.
	ordered := uniqueStrings(candidates)
	sort.SliceStable(ordered, func(i, j int) bool { return false })
	var lastErr error
	for _, c := range ordered {
		var v any
		if err := json.Unmarshal([]byte(c), &v); err == nil {
			return v, nil
		} else {
			lastErr = err
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no JSON value found")
	}
	return nil, fmt.Errorf("response is not valid JSON: %v", lastErr)
}

func uniqueStrings(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// balancedJSONAt returns the balanced {...} or [...] substring starting at
// index open, respecting JSON string escapes; "" if unbalanced.
func balancedJSONAt(s string, open int) string {
	if open < 0 || open >= len(s) || (s[open] != '{' && s[open] != '[') {
		return ""
	}
	depth := 0
	inString := false
	escaped := false
	for i := open; i < len(s); i++ {
		ch := s[i]
		if inString {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inString = false
			}
			continue
		}
		switch ch {
		case '"':
			inString = true
		case '{', '[':
			depth++
		case '}', ']':
			depth--
			if depth == 0 {
				return s[open : i+1]
			}
		}
	}
	return ""
}

func validateAgainstSchema(schema any, v any, path string) error {
	switch sc := schema.(type) {
	case bool:
		if !sc {
			return fmt.Errorf("%s: schema is false (no value allowed)", path)
		}
		return nil
	case map[string]any:
		return validateObjectSchema(sc, v, path)
	default:
		return fmt.Errorf("%s: invalid schema node %T", path, schema)
	}
}

func validateObjectSchema(sc map[string]any, v any, path string) error {
	if enumRaw, ok := sc["enum"]; ok {
		list, ok := enumRaw.([]any)
		if !ok {
			return fmt.Errorf("%s: schema enum must be an array", path)
		}
		match := false
		for _, item := range list {
			if jsonValuesEqual(item, v) {
				match = true
				break
			}
		}
		if !match {
			return fmt.Errorf("%s: value is not one of the allowed enum values", path)
		}
	}
	if c, ok := sc["const"]; ok {
		if !jsonValuesEqual(c, v) {
			return fmt.Errorf("%s: value does not match const", path)
		}
	}
	if anyOfRaw, ok := sc["anyOf"]; ok {
		list, ok := anyOfRaw.([]any)
		if !ok || len(list) == 0 {
			return fmt.Errorf("%s: schema anyOf must be a non-empty array", path)
		}
		errs := []string{}
		for i, sub := range list {
			if err := validateAgainstSchema(sub, v, path); err != nil {
				errs = append(errs, fmt.Sprintf("anyOf[%d]: %v", i, err))
			}
		}
		if len(errs) == len(list) {
			return fmt.Errorf("%s: value does not match any anyOf schema (%s)", path, strings.Join(errs, "; "))
		}
	}
	if allOfRaw, ok := sc["allOf"]; ok {
		list, ok := allOfRaw.([]any)
		if !ok {
			return fmt.Errorf("%s: schema allOf must be an array", path)
		}
		for i, sub := range list {
			if err := validateAgainstSchema(sub, v, path); err != nil {
				return fmt.Errorf("%s: allOf[%d]: %w", path, i, err)
			}
		}
	}
	if oneOfRaw, ok := sc["oneOf"]; ok {
		list, ok := oneOfRaw.([]any)
		if !ok || len(list) == 0 {
			return fmt.Errorf("%s: schema oneOf must be a non-empty array", path)
		}
		matches := 0
		for _, sub := range list {
			if validateAgainstSchema(sub, v, path) == nil {
				matches++
			}
		}
		if matches != 1 {
			return fmt.Errorf("%s: value matches %d oneOf schemas (expected exactly 1)", path, matches)
		}
	}
	if notRaw, ok := sc["not"]; ok {
		if validateAgainstSchema(notRaw, v, path) == nil {
			return fmt.Errorf("%s: value must not match the `not` schema", path)
		}
	}

	if typRaw, ok := sc["type"]; ok {
		types := []string{}
		switch t := typRaw.(type) {
		case string:
			types = append(types, t)
		case []any:
			for _, x := range t {
				s, ok := x.(string)
				if !ok {
					return fmt.Errorf("%s: schema type array must contain strings", path)
				}
				types = append(types, s)
			}
		default:
			return fmt.Errorf("%s: schema type must be a string or array of strings", path)
		}
		matched := false
		for _, t := range types {
			if valueMatchesType(t, v) {
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("%s: expected type %s, got %s", path, strings.Join(types, "|"), jsonTypeName(v))
		}
	}

	switch val := v.(type) {
	case map[string]any:
		if propsRaw, ok := sc["properties"]; ok {
			props, ok := propsRaw.(map[string]any)
			if !ok {
				return fmt.Errorf("%s: schema properties must be an object", path)
			}
			// Deterministic order for error reporting.
			names := make([]string, 0, len(props))
			for k := range props {
				names = append(names, k)
			}
			sort.Strings(names)
			for _, k := range names {
				if pv, exists := val[k]; exists {
					if err := validateAgainstSchema(props[k], pv, path+"."+k); err != nil {
						return err
					}
				}
			}
			if ap, ok := sc["additionalProperties"]; ok {
				for k, pv := range val {
					if _, declared := props[k]; declared {
						continue
					}
					switch a := ap.(type) {
					case bool:
						if !a {
							return fmt.Errorf("%s: additional property %q is not allowed", path, k)
						}
					default:
						if err := validateAgainstSchema(a, pv, path+"."+k); err != nil {
							return err
						}
					}
				}
			}
		}
		if reqRaw, ok := sc["required"]; ok {
			req, ok := reqRaw.([]any)
			if !ok {
				return fmt.Errorf("%s: schema required must be an array", path)
			}
			for _, r := range req {
				name, ok := r.(string)
				if !ok {
					return fmt.Errorf("%s: schema required must contain strings", path)
				}
				if _, exists := val[name]; !exists {
					return fmt.Errorf("%s: missing required property %q", path, name)
				}
			}
		}
		if minRaw, ok := sc["minProperties"]; ok {
			if n, ok := toNumber(minRaw); ok && float64(len(val)) < n {
				return fmt.Errorf("%s: object has %d properties (min %v)", path, len(val), n)
			}
		}
		if maxRaw, ok := sc["maxProperties"]; ok {
			if n, ok := toNumber(maxRaw); ok && float64(len(val)) > n {
				return fmt.Errorf("%s: object has %d properties (max %v)", path, len(val), n)
			}
		}
	case []any:
		if itemsRaw, ok := sc["items"]; ok {
			for i, item := range val {
				if err := validateAgainstSchema(itemsRaw, item, fmt.Sprintf("%s[%d]", path, i)); err != nil {
					return err
				}
			}
		}
		if minRaw, ok := sc["minItems"]; ok {
			if n, ok := toNumber(minRaw); ok && float64(len(val)) < n {
				return fmt.Errorf("%s: array has %d items (min %v)", path, len(val), n)
			}
		}
		if maxRaw, ok := sc["maxItems"]; ok {
			if n, ok := toNumber(maxRaw); ok && float64(len(val)) > n {
				return fmt.Errorf("%s: array has %d items (max %v)", path, len(val), n)
			}
		}
		if uq, ok := sc["uniqueItems"].(bool); ok && uq {
			for i := 0; i < len(val); i++ {
				for j := i + 1; j < len(val); j++ {
					if jsonValuesEqual(val[i], val[j]) {
						return fmt.Errorf("%s: array items must be unique", path)
					}
				}
			}
		}
	case string:
		if minRaw, ok := sc["minLength"]; ok {
			if n, ok := toNumber(minRaw); ok && float64(utf8.RuneCountInString(val)) < n {
				return fmt.Errorf("%s: string is too short (min %v)", path, n)
			}
		}
		if maxRaw, ok := sc["maxLength"]; ok {
			if n, ok := toNumber(maxRaw); ok && float64(utf8.RuneCountInString(val)) > n {
				return fmt.Errorf("%s: string is too long (max %v)", path, n)
			}
		}
		if pat, ok := sc["pattern"].(string); ok {
			re, err := regexp.Compile(pat)
			if err != nil {
				return fmt.Errorf("%s: invalid schema pattern: %v", path, err)
			}
			if !re.MatchString(val) {
				return fmt.Errorf("%s: string does not match pattern %q", path, pat)
			}
		}
	case float64:
		if minRaw, ok := sc["minimum"]; ok {
			if n, ok := toNumber(minRaw); ok && val < n {
				return fmt.Errorf("%s: number %v is below minimum %v", path, val, n)
			}
		}
		if maxRaw, ok := sc["maximum"]; ok {
			if n, ok := toNumber(maxRaw); ok && val > n {
				return fmt.Errorf("%s: number %v is above maximum %v", path, val, n)
			}
		}
		if minRaw, ok := sc["exclusiveMinimum"]; ok {
			if n, ok := toNumber(minRaw); ok && val <= n {
				return fmt.Errorf("%s: number %v must be > %v", path, val, n)
			}
		}
		if maxRaw, ok := sc["exclusiveMaximum"]; ok {
			if n, ok := toNumber(maxRaw); ok && val >= n {
				return fmt.Errorf("%s: number %v must be < %v", path, val, n)
			}
		}
	}
	return nil
}

func valueMatchesType(typ string, v any) bool {
	switch typ {
	case "object":
		_, ok := v.(map[string]any)
		return ok
	case "array":
		_, ok := v.([]any)
		return ok
	case "string":
		_, ok := v.(string)
		return ok
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "number":
		_, ok := toNumber(v)
		return ok
	case "integer":
		n, ok := toNumber(v)
		return ok && !math.IsNaN(n) && !math.IsInf(n, 0) && math.Trunc(n) == n
	case "null":
		return v == nil
	default:
		return false
	}
}

func jsonTypeName(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case float64, int, int64, int32:
		return "number"
	case []any:
		return "array"
	case map[string]any:
		return "object"
	default:
		return fmt.Sprintf("%T", v)
	}
}

func toNumber(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case int32:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

func jsonValuesEqual(a, b any) bool {
	an, aok := toNumber(a)
	bn, bok := toNumber(b)
	if aok && bok {
		return an == bn
	}
	ra, errA := json.Marshal(a)
	rb, errB := json.Marshal(b)
	if errA != nil || errB != nil {
		return false
	}
	return string(ra) == string(rb)
}
