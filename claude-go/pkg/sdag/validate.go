package sdag

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"math"
	"reflect"
	"regexp"
	"strings"
	"unicode/utf8"
)

//go:embed spec_schema.json
var sdagSpecSchemaJSON []byte

// ValidateSpec validates raw JSON against spec_schema.json plus topology and
// strict model requirements (user-explicit models only, no defaults model).
func ValidateSpec(raw []byte, opts ValidateOptions) (*SessionDagSpec, []FieldError) {
	var rootSchema map[string]any
	if err := json.Unmarshal(sdagSpecSchemaJSON, &rootSchema); err != nil {
		return nil, []FieldError{{Path: "", Code: "invalid_spec", Message: "embedded schema invalid: " + err.Error()}}
	}

	var rawVal any
	if err := json.Unmarshal(raw, &rawVal); err != nil {
		return nil, []FieldError{{Path: "", Code: "invalid_spec", Message: "invalid JSON: " + err.Error()}}
	}
	rawMap, ok := rawVal.(map[string]any)
	if !ok {
		return nil, []FieldError{{Path: "", Code: "invalid_spec", Message: "spec root must be a JSON object"}}
	}

	spec := &SessionDagSpec{}
	unmarshalErr := json.Unmarshal(raw, spec)
	if spec == nil {
		spec = &SessionDagSpec{}
	}

	// Deep copy rawMap via JSON roundtrip for overlay before schema checks.
	var overlaid map[string]any
	{
		b, _ := json.Marshal(rawMap)
		_ = json.Unmarshal(b, &overlaid)
	}

	applyModelOverlay := func() {
		if len(opts.PreResolvedModels) == 0 {
			return
		}
		if cm, ok := opts.PreResolvedModels["coordinator"]; ok && strings.TrimSpace(cm) != "" {
			spec.Coordinator.Model = cm
			if coordM, ok := overlaid["coordinator"].(map[string]any); ok {
				coordM["model"] = cm
			}
		}
		for key, m := range opts.PreResolvedModels {
			if key == "coordinator" || strings.TrimSpace(m) == "" {
				continue
			}
			for i := range spec.Nodes {
				if spec.Nodes[i].ID == key {
					spec.Nodes[i].Model = m
				}
			}
			if nodesArr, ok := overlaid["nodes"].([]any); ok {
				for _, item := range nodesArr {
					if im, ok := item.(map[string]any); ok {
						if im["id"] == key {
							im["model"] = m
						}
					}
				}
			}
		}
	}
	applyModelOverlay()

	var errs []FieldError
	if unmarshalErr != nil {
		errs = append(errs, FieldError{Path: "", Code: "schema_validation_failed", Message: "unmarshal into spec failed: " + unmarshalErr.Error()})
	}
	// Always run schema validation on overlaid raw map (works even if struct unmarshal partially failed).
	errs = append(errs, validateSchemaValue(overlaid, rootSchema, "", rootSchema)...)

	// defaults must never supply a model
	if dm, ok := overlaid["defaults"].(map[string]any); ok {
		if _, exists := dm["model"]; exists {
			errs = append(errs, FieldError{Path: "/defaults/model", Code: "invalid_spec", Message: "defaults must not specify model; set coordinator.model or node.model explicitly"})
		}
	}

	// Topology checks
	seenID := map[string]int{}
	knownIDs := map[string]bool{}
	uniqueIDs := make([]string, 0, len(spec.Nodes))
	for i, n := range spec.Nodes {
		if prev, dup := seenID[n.ID]; dup && n.ID != "" {
			errs = append(errs, FieldError{
				Path:    fmt.Sprintf("/nodes/%d/id", i),
				Code:    "duplicate_node",
				Message: fmt.Sprintf("duplicate node id %q (first declared at node index %d)", n.ID, prev),
			})
		} else {
			seenID[n.ID] = i
		}
		if !knownIDs[n.ID] {
			knownIDs[n.ID] = true
			uniqueIDs = append(uniqueIDs, n.ID)
		}
	}

	for i, e := range spec.Edges {
		if !knownIDs[e.From] {
			errs = append(errs, FieldError{Path: fmt.Sprintf("/edges/%d/from", i), Code: "invalid_edge", Message: fmt.Sprintf("edge source %q does not reference a declared node", e.From)})
		}
		if !knownIDs[e.To] {
			errs = append(errs, FieldError{Path: fmt.Sprintf("/edges/%d/to", i), Code: "invalid_edge", Message: fmt.Sprintf("edge target %q does not reference a declared node", e.To)})
		}
	}
	if len(spec.Edges) > 0 && GraphHasCycle(uniqueIDs, spec.Edges) {
		errs = append(errs, FieldError{Path: "/edges", Code: "cycle_detected", Message: "forward edges contain a cycle (use feedbackEdges for review/rework loops)"})
	}

	for i, fe := range spec.FeedbackEdges {
		if !knownIDs[fe.From] || !knownIDs[fe.To] {
			errs = append(errs, FieldError{
				Path:    fmt.Sprintf("/feedbackEdges/%d", i),
				Code:    "invalid_feedback_edge",
				Message: fmt.Sprintf("feedback edge %q endpoints from=%q to=%q must reference declared nodes", fe.ID, fe.From, fe.To),
			})
		}
	}

	// Model checks
	coordModel := strings.TrimSpace(spec.Coordinator.Model)
	if coordModel == "" {
		errs = append(errs, FieldError{Path: "/coordinator/model", Code: "model_required", Message: "coordinator.model is required (no default model)"})
	} else if opts.ModelExists != nil && !opts.ModelExists(coordModel) {
		errs = append(errs, FieldError{Path: "/coordinator/model", Code: "model_unknown", Message: fmt.Sprintf("coordinator model alias %q not found in model catalog", coordModel)})
	}

	for i, n := range spec.Nodes {
		m := strings.TrimSpace(n.Model)
		if n.Kind == "work" || n.Kind == "review" {
			if m == "" {
				if !(n.ReuseSessionID != "" && n.KeepSessionModel) {
					errs = append(errs, FieldError{
						Path:    fmt.Sprintf("/nodes/%d/model", i),
						Code:    "model_required",
						Message: fmt.Sprintf("node %q (%s) requires explicit model unless reuseSessionId + keepSessionModel=true", n.ID, n.Kind),
					})
				}
			}
		}
		if m != "" && opts.ModelExists != nil && !opts.ModelExists(m) {
			errs = append(errs, FieldError{Path: fmt.Sprintf("/nodes/%d/model", i), Code: "model_unknown", Message: fmt.Sprintf("node %q model alias %q not found in model catalog", n.ID, m)})
		}
	}

	errs = dedupeValidateFieldErrors(errs)
	return spec, errs
}

func dedupeValidateFieldErrors(in []FieldError) []FieldError {
	if len(in) == 0 {
		return nil
	}
	seen := map[string]bool{}
	out := make([]FieldError, 0, len(in))
	for _, e := range in {
		k := e.Path + "\x00" + e.Code
		if !seen[k] {
			seen[k] = true
			out = append(out, e)
		}
	}
	return out
}

func schemaTypeMatches(val any, typ string) bool {
	switch typ {
	case "object":
		_, ok := val.(map[string]any)
		return ok
	case "array":
		_, ok := val.([]any)
		return ok
	case "string":
		_, ok := val.(string)
		return ok
	case "boolean":
		_, ok := val.(bool)
		return ok
	case "null":
		return val == nil
	case "number":
		_, ok := schemaToFloat(val)
		return ok
	case "integer":
		f, ok := schemaToFloat(val)
		return ok && math.Trunc(f) == f
	}
	return false
}

func schemaToFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

func schemaValEqual(a, b any) bool {
	fa, oka := schemaToFloat(a)
	fb, okb := schemaToFloat(b)
	if oka && okb {
		return fa == fb
	}
	return reflect.DeepEqual(a, b)
}

func schemaResolveRef(ref string, root map[string]any) map[string]any {
	if !strings.HasPrefix(ref, "#") {
		return nil
	}
	ptr := strings.TrimPrefix(ref, "#")
	if ptr == "" {
		return root
	}
	if !strings.HasPrefix(ptr, "/") {
		return nil
	}
	var cur any = root
	for _, tok := range strings.Split(strings.TrimPrefix(ptr, "/"), "/") {
		tok = strings.ReplaceAll(strings.ReplaceAll(tok, "~1", "/"), "~0", "~")
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur, ok = m[tok]
		if !ok {
			return nil
		}
	}
	out, _ := cur.(map[string]any)
	return out
}

func schemaErr(path, msg string) FieldError {
	if path == "" {
		path = "/"
	}
	return FieldError{Path: path, Code: "schema_validation_failed", Message: msg}
}

func validateSchemaValue(val any, schema map[string]any, path string, root map[string]any) []FieldError {
	if schema == nil {
		return nil
	}
	if ref, ok := schema["$ref"].(string); ok {
		target := schemaResolveRef(ref, root)
		if target == nil {
			return []FieldError{schemaErr(path, "unresolvable $ref "+ref)}
		}
		return validateSchemaValue(val, target, path, root)
	}

	var errs []FieldError

	// type
	if t, exists := schema["type"]; exists {
		matched := false
		switch tv := t.(type) {
		case string:
			matched = schemaTypeMatches(val, tv)
		case []any:
			for _, item := range tv {
				if s, ok := item.(string); ok && schemaTypeMatches(val, s) {
					matched = true
					break
				}
			}
		}
		if !matched {
			return []FieldError{schemaErr(path, fmt.Sprintf("expected type %v, got %T", t, val))}
		}
	}

	// enum
	if enumVals, ok := schema["enum"].([]any); ok {
		found := false
		for _, ev := range enumVals {
			if schemaValEqual(val, ev) {
				found = true
				break
			}
		}
		if !found {
			return append(errs, schemaErr(path, fmt.Sprintf("value %v not in enum %v", val, enumVals)))
		}
	}

	// const
	if c, ok := schema["const"]; ok {
		if !schemaValEqual(val, c) {
			return append(errs, schemaErr(path, fmt.Sprintf("value %v != const %v", val, c)))
		}
	}

	// string keywords
	if s, ok := val.(string); ok {
		if minL, ok := schemaToFloat(schema["minLength"]); ok && float64(utf8.RuneCountInString(s)) < minL {
			errs = append(errs, schemaErr(path, fmt.Sprintf("string shorter than minLength %.0f", minL)))
		}
		if maxL, ok := schemaToFloat(schema["maxLength"]); ok && float64(utf8.RuneCountInString(s)) > maxL {
			errs = append(errs, schemaErr(path, fmt.Sprintf("string longer than maxLength %.0f", maxL)))
		}
		if pat, ok := schema["pattern"].(string); ok {
			if re, err := regexp.Compile(pat); err == nil && !re.MatchString(s) {
				errs = append(errs, schemaErr(path, fmt.Sprintf("string does not match pattern %s", pat)))
			}
		}
	}

	// numeric keywords
	if f, ok := schemaToFloat(val); ok {
		if minV, ok := schemaToFloat(schema["minimum"]); ok && f < minV {
			errs = append(errs, schemaErr(path, fmt.Sprintf("value %.g < minimum %.g", f, minV)))
		}
		if maxV, ok := schemaToFloat(schema["maximum"]); ok && f > maxV {
			errs = append(errs, schemaErr(path, fmt.Sprintf("value %.g > maximum %.g", f, maxV)))
		}
		if exMin, ok := schemaToFloat(schema["exclusiveMinimum"]); ok && f <= exMin {
			errs = append(errs, schemaErr(path, fmt.Sprintf("value %.g <= exclusiveMinimum %.g", f, exMin)))
		}
		if exMax, ok := schemaToFloat(schema["exclusiveMaximum"]); ok && f >= exMax {
			errs = append(errs, schemaErr(path, fmt.Sprintf("value %.g >= exclusiveMaximum %.g", f, exMax)))
		}
	}

	// array keywords
	if arr, ok := val.([]any); ok {
		if minI, ok := schemaToFloat(schema["minItems"]); ok && float64(len(arr)) < minI {
			errs = append(errs, schemaErr(path, fmt.Sprintf("array length %d < minItems %.0f", len(arr), minI)))
		}
		if maxI, ok := schemaToFloat(schema["maxItems"]); ok && float64(len(arr)) > maxI {
			errs = append(errs, schemaErr(path, fmt.Sprintf("array length %d > maxItems %.0f", len(arr), maxI)))
		}
		if itemsSchema, ok := schema["items"].(map[string]any); ok {
			for i, item := range arr {
				errs = append(errs, validateSchemaValue(item, itemsSchema, fmt.Sprintf("%s/%d", path, i), root)...)
			}
		}
	}

	// object keywords
	if m, ok := val.(map[string]any); ok {
		if minP, ok := schemaToFloat(schema["minProperties"]); ok && float64(len(m)) < minP {
			errs = append(errs, schemaErr(path, "too few properties"))
		}
		if maxP, ok := schemaToFloat(schema["maxProperties"]); ok && float64(len(m)) > maxP {
			errs = append(errs, schemaErr(path, "too many properties"))
		}
		props, _ := schema["properties"].(map[string]any)
		if reqList, ok := schema["required"].([]any); ok {
			for _, rk := range reqList {
				ks, ok := rk.(string)
				if !ok {
					continue
				}
				if _, present := m[ks]; !present {
					errs = append(errs, schemaErr(path+"/"+ks, fmt.Sprintf("required property %q is missing", ks)))
				}
			}
		}
		for pk, pschema := range props {
			if pv, present := m[pk]; present {
				if pm, ok := pschema.(map[string]any); ok {
					errs = append(errs, validateSchemaValue(pv, pm, path+"/"+escapeJSONPointer(pk), root)...)
				}
			}
		}
		if ap, exists := schema["additionalProperties"]; exists {
			switch apv := ap.(type) {
			case bool:
				if !apv {
					for k := range m {
						if _, declared := props[k]; !declared {
							errs = append(errs, schemaErr(path+"/"+escapeJSONPointer(k), fmt.Sprintf("additional property %q is not allowed", k)))
						}
					}
				}
			case map[string]any:
				for k, mv := range m {
					if _, declared := props[k]; !declared {
						errs = append(errs, validateSchemaValue(mv, apv, path+"/"+escapeJSONPointer(k), root)...)
					}
				}
			}
		}
	}

	// allOf
	if allOf, ok := schema["allOf"].([]any); ok {
		for _, sub := range allOf {
			if sm, ok := sub.(map[string]any); ok {
				errs = append(errs, validateSchemaValue(val, sm, path, root)...)
			}
		}
	}

	// anyOf
	if anyOf, ok := schema["anyOf"].([]any); ok {
		passed := 0
		for _, sub := range anyOf {
			if sm, ok := sub.(map[string]any); ok {
				if len(validateSchemaValue(val, sm, path, root)) == 0 {
					passed++
				}
			}
		}
		if passed == 0 {
			errs = append(errs, schemaErr(path, "value did not match any schema in anyOf (e.g. work/review node requires model or reuseSessionId+keepSessionModel)"))
		}
	}

	// oneOf
	if oneOf, ok := schema["oneOf"].([]any); ok {
		passed := 0
		for _, sub := range oneOf {
			if sm, ok := sub.(map[string]any); ok {
				if len(validateSchemaValue(val, sm, path, root)) == 0 {
					passed++
				}
			}
		}
		if passed != 1 {
			errs = append(errs, schemaErr(path, fmt.Sprintf("expected exactly one matching schema in oneOf, got %d", passed)))
		}
	}

	// if / then / else
	if cond, ok := schema["if"].(map[string]any); ok {
		condErrs := validateSchemaValue(val, cond, path, root)
		if len(condErrs) == 0 {
			if thenS, ok := schema["then"].(map[string]any); ok {
				errs = append(errs, validateSchemaValue(val, thenS, path, root)...)
			}
		} else if elseS, ok := schema["else"].(map[string]any); ok {
			errs = append(errs, validateSchemaValue(val, elseS, path, root)...)
		}
	}

	return errs
}

func escapeJSONPointer(s string) string {
	s = strings.ReplaceAll(s, "~", "~0")
	s = strings.ReplaceAll(s, "/", "~1")
	return s
}
