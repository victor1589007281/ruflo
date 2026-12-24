package k8spolicy

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v2"
)

func manifestDir() string {
	return filepath.Join("..", "..", "..", "deploy", "sandbox", "policy")
}

func loadYAMLDocuments(t *testing.T, path string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var docs []map[string]any
	for {
		var raw any
		err := dec.Decode(&raw)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("YAML syntax error in %s: %v", path, err)
		}
		if raw == nil {
			continue
		}
		conv := convertYAMLValue(raw)
		m, ok := conv.(map[string]any)
		if !ok || len(m) == 0 {
			t.Fatalf("expected non-empty mapping document in %s, got %T", path, conv)
		}
		docs = append(docs, m)
	}
	if len(docs) == 0 {
		t.Fatalf("no YAML documents found in %s", path)
	}
	return docs
}

func convertYAMLValue(v any) any {
	switch x := v.(type) {
	case map[any]any:
		m := make(map[string]any, len(x))
		for k, val := range x {
			ks, ok := k.(string)
			if !ok {
				ks = strings.TrimSpace(strings.ReplaceAll(strings.TrimSpace(jsonScalarString(k)), "\n", ""))
			}
			m[ks] = convertYAMLValue(val)
		}
		return m
	case map[string]any:
		m := make(map[string]any, len(x))
		for k, val := range x {
			m[k] = convertYAMLValue(val)
		}
		return m
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = convertYAMLValue(val)
		}
		return out
	default:
		return v
	}
}

func jsonScalarString(k any) string {
	b, _ := json.Marshal(k)
	return string(b)
}

func nestedMap(m map[string]any, keys ...string) map[string]any {
	cur := m
	for _, k := range keys {
		if cur == nil {
			return nil
		}
		next, ok := cur[k].(map[string]any)
		if !ok {
			return nil
		}
		cur = next
	}
	return cur
}

func stringSliceField(m map[string]any, key string) []string {
	var out []string
	if arr, ok := m[key].([]any); ok {
		for _, v := range arr {
			if s, ok := v.(string); ok {
				out = append(out, s)
			}
		}
	}
	return out
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func TestSandboxPolicyManifestsValidAndSafe(t *testing.T) {
	dir := manifestDir()
	files := []string{"namespace.yaml", "rbac.yaml", "networkpolicy.yaml", "validating-admission-policy.yaml"}
	allDocs := map[string][]map[string]any{}
	for _, f := range files {
		docs := loadYAMLDocuments(t, filepath.Join(dir, f))
		allDocs[f] = docs
		for _, doc := range docs {
			if kind, _ := doc["kind"].(string); kind == "" {
				t.Errorf("%s: document missing kind", f)
			}
			if av, _ := doc["apiVersion"].(string); av == "" {
				t.Errorf("%s: document missing apiVersion", f)
			}
			if name, _ := nestedMap(doc, "metadata")["name"].(string); name == "" {
				t.Errorf("%s: document missing metadata.name", f)
			}
			// 权限红线：解析后的对象 JSON 绝不包含 cluster-admin 角色绑定
			jb, _ := json.Marshal(doc)
			if strings.Contains(string(jb), "cluster-admin") {
				t.Errorf("%s (%v): must not reference cluster-admin", f, nestedMap(doc, "metadata")["name"])
			}
		}
	}

	// 1) Namespace 标签
	nsDoc := allDocs["namespace.yaml"][0]
	if nsDoc["kind"] != "Namespace" || nestedMap(nsDoc, "metadata")["name"] != "claude-go-sandbox" {
		t.Fatalf("namespace.yaml must define Namespace claude-go-sandbox")
	}
	nsLabels := nestedMap(nsDoc, "metadata", "labels")
	if nsLabels["pod-security.kubernetes.io/enforce"] != "baseline" ||
		nsLabels["pod-security.kubernetes.io/enforce-version"] != "latest" ||
		nsLabels["claude-go.sandbox-admission"] != "true" {
		t.Fatalf("namespace labels wrong: %v", nsLabels)
	}

	// 2) RBAC 最小权限、无 "*" 通配符、RoleBinding 引用闭合
	rbacDocs := allDocs["rbac.yaml"]
	roles := map[string]map[string]any{}
	saNames := map[string]bool{}
	var bindings []map[string]any
	for _, d := range rbacDocs {
		switch d["kind"] {
		case "ServiceAccount":
			saNames[d["metadata"].(map[string]any)["name"].(string)] = true
		case "Role", "ClusterRole":
			name := d["metadata"].(map[string]any)["name"].(string)
			roles[name] = d
			rules, ok := d["rules"].([]any)
			if !ok || len(rules) == 0 {
				t.Fatalf("Role %s has empty rules", name)
			}
			for _, r := range rules {
				rule := r.(map[string]any)
				verbs := stringSliceField(rule, "verbs")
				res := stringSliceField(rule, "resources")
				if len(verbs) == 0 || len(res) == 0 {
					t.Fatalf("Role %s rule missing verbs/resources: %v", name, rule)
				}
				for _, field := range []string{"verbs", "resources", "apiGroups"} {
					for _, val := range stringSliceField(rule, field) {
						if strings.Contains(val, "*") {
							t.Fatalf("Role %s has wildcard in %s: %s", name, field, val)
						}
					}
				}
				if containsString(res, "secrets") {
					t.Fatalf("Role %s must not grant secrets access", name)
				}
			}
		case "RoleBinding":
			bindings = append(bindings, d)
		case "ClusterRoleBinding":
			t.Fatalf("rbac.yaml must not create ClusterRoleBinding: %v", d["metadata"])
		}
	}
	if !saNames["claude-go-sandbox"] {
		t.Fatal("ServiceAccount claude-go-sandbox missing")
	}
	if len(bindings) < 2 {
		t.Fatalf("expected RoleBindings for sandbox Roles, got %d", len(bindings))
	}
	for _, b := range bindings {
		bm := b["metadata"].(map[string]any)
		if bm["namespace"] != "claude-go-sandbox" {
			t.Fatalf("RoleBinding namespace must be claude-go-sandbox: %v", bm)
		}
		rref := nestedMap(b, "roleRef")
		rname, _ := rref["name"].(string)
		role, ok := roles[rname]
		if !ok || rref["kind"] != "Role" {
			t.Fatalf("RoleBinding %v references unknown/non-Role roleRef %v", bm["name"], rref)
		}
		if _, exists := role["metadata"]; !exists {
			t.Fatal("role missing metadata")
		}
	}
	// 确认 pods/dynamic 权限存在
	foundDyn := false
	for _, r := range roles["claude-go-sandbox"]["rules"].([]any) {
		if containsString(stringSliceField(r.(map[string]any), "resources"), "pods/dynamic") {
			foundDyn = true
		}
	}
	if !foundDyn {
		t.Fatal("Role claude-go-sandbox missing pods/dynamic permission")
	}

	// 3) NetworkPolicy 显式空数组与 selector
	npDocs := allDocs["networkpolicy.yaml"]
	var defaultDeny map[string]any
	for _, np := range npDocs {
		if nestedMap(np, "metadata")["name"] == "claude-go-sandbox-default-deny" {
			defaultDeny = np
		}
	}
	if defaultDeny == nil {
		t.Fatal("claude-go-sandbox-default-deny NetworkPolicy missing")
	}
	if nestedMap(defaultDeny, "spec", "podSelector", "matchLabels")["claude-go.sandbox"] != "true" {
		t.Fatalf("NetworkPolicy selector must match claude-go.sandbox=true")
	}
	ing, ingExists := defaultDeny["spec"].(map[string]any)["ingress"]
	eg, egExists := defaultDeny["spec"].(map[string]any)["egress"]
	ingSlice, ingOK := ing.([]any)
	egSlice, egOK := eg.([]any)
	if !ingExists || !egExists || !ingOK || !egOK || len(ingSlice) != 0 || len(egSlice) != 0 {
		t.Fatalf("default-deny NetworkPolicy must explicitly set ingress: [] and egress: [] in YAML")
	}
	specJSON, _ := json.Marshal(defaultDeny["spec"])
	if !strings.Contains(string(specJSON), `"ingress":[]`) || !strings.Contains(string(specJSON), `"egress":[]`) {
		t.Fatalf("marshaled default-deny spec must contain explicit [] arrays: %s", string(specJSON))
	}

	// 4) VAP 与 Binding 绑定 selector 正确、规则覆盖 pods 与 pods/dynamic、CEL 括号/引号配平
	vapDocs := allDocs["validating-admission-policy.yaml"]
	var vap, binding map[string]any
	for _, d := range vapDocs {
		switch d["kind"] {
		case "ValidatingAdmissionPolicy":
			vap = d
		case "ValidatingAdmissionPolicyBinding":
			binding = d
		}
	}
	if vap == nil || binding == nil {
		t.Fatal("VAP YAML must contain both ValidatingAdmissionPolicy and ValidatingAdmissionPolicyBinding")
	}
	vapName := nestedMap(vap, "metadata")["name"].(string)
	if nestedMap(binding, "spec")["policyName"] != vapName {
		t.Fatalf("Binding spec.policyName must equal VAP name %q", vapName)
	}
	bindLabels := nestedMap(binding, "spec", "matchResources", "namespaceSelector", "matchLabels")
	if bindLabels["claude-go.sandbox-admission"] != "true" || len(bindLabels) != 1 || bindLabels["kubernetes.io/metadata.name"] == "default" {
		t.Fatalf("Binding namespaceSelector must scope strictly to sandbox-admission label namespaces: %v", bindLabels)
	}

	vapSpec := nestedMap(vap, "spec")
	rules := vapSpec["matchConstraints"].(map[string]any)["resourceRules"].([]any)
	hasPodsRule := false
	hasDynamicRule := false
	for _, rr := range rules {
		rule := rr.(map[string]any)
		res := stringSliceField(rule, "resources")
		ops := stringSliceField(rule, "operations")
		if containsString(res, "pods") && containsString(ops, "CREATE") && containsString(ops, "UPDATE") {
			hasPodsRule = true
		}
		if containsString(res, "pods/dynamic") && containsString(ops, "UPDATE") {
			hasDynamicRule = true
		}
	}
	if !hasPodsRule || !hasDynamicRule {
		t.Fatalf("VAP resourceRules must cover pods (CREATE/UPDATE) and pods/dynamic (UPDATE)")
	}

	vals, ok := vapSpec["validations"].([]any)
	if !ok || len(vals) < 6 {
		t.Fatalf("VAP validations must have >= 6 rules, got %d", len(vals))
	}
	for i, v := range vals {
		expr, ok := v.(map[string]any)["expression"].(string)
		if !ok || strings.TrimSpace(expr) == "" || !balancedCEL(expr) {
			t.Fatalf("VAP validation[%d] expression invalid or unbalanced: %q", i, expr)
		}
	}
	if vars, ok := vapSpec["variables"].([]any); ok {
		for _, v := range vars {
			expr := v.(map[string]any)["expression"].(string)
			if !balancedCEL(expr) {
				t.Fatalf("VAP variable expression unbalanced: %q", expr)
			}
		}
	}
}

// balancedCEL 做轻量级括号与引号配平检查（忽略字符串字面量内部的括号）。
func balancedCEL(s string) bool {
	depth := 0
	var quote rune
	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if quote != 0 {
			if r == '\\' {
				i++
				continue
			}
			if r == quote {
				quote = 0
			}
			continue
		}
		switch r {
		case '\'', '"':
			quote = r
		case '(':
			depth++
		case ')':
			depth--
			if depth < 0 {
				return false
			}
		}
	}
	return quote == 0 && depth == 0
}
