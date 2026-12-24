package k8spolicy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/sandbox/k8sclient"
)

func TestSandboxLabelsAndSecurityContext(t *testing.T) {
	labels := SandboxLabels("k8s-dynamic")
	if labels["claude-go.sandbox"] != "true" || labels["claude-go.sandbox-driver"] != "k8s-dynamic" || len(labels) != 2 {
		t.Fatalf("SandboxLabels = %v", labels)
	}

	sc := HardenedSecurityContext()
	if sc.Privileged != nil {
		t.Fatalf("Privileged must be nil (unset), got %v", *sc.Privileged)
	}
	if sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation != false {
		t.Fatal("AllowPrivilegeEscalation must be explicit false")
	}
	if sc.Capabilities == nil || len(sc.Capabilities.Drop) != 1 || sc.Capabilities.Drop[0] != "ALL" {
		t.Fatalf("Capabilities.Drop = %+v", sc.Capabilities)
	}
	if sc.SeccompProfile == nil || sc.SeccompProfile.Type != "RuntimeDefault" {
		t.Fatalf("SeccompProfile = %+v", sc.SeccompProfile)
	}
	b, _ := json.Marshal(sc)
	js := string(b)
	if !strings.Contains(js, `"allowPrivilegeEscalation":false`) || !strings.Contains(js, `"drop":["ALL"]`) {
		t.Fatalf("SecurityContext JSON = %s", js)
	}
}

func TestIsHardenedDynamicContainer(t *testing.T) {
	good := map[string]any{
		"name":  "worker",
		"image": "alpine:3.20",
		"securityContext": map[string]any{
			"allowPrivilegeEscalation": false,
			"capabilities":             map[string]any{"drop": []any{"ALL"}},
		},
		"ports": []any{map[string]any{"containerPort": 8080}, map[string]any{"hostPort": float64(0)}},
		"resources": map[string]any{
			"requests": map[string]any{"cpu": "100m", "memory": "128Mi"},
			"limits":   map[string]any{"cpu": "1", "memory": "512Mi"},
		},
	}
	v := IsHardenedDynamicContainer(good)
	if v == nil || len(v) != 0 {
		t.Fatalf("compliant container must return non-nil empty violations, got %#v", v)
	}

	bad := map[string]any{
		"name":                "evil",
		"hostCgroupNamespace": true,
		"securityContext":     map[string]any{"privileged": true, "cgroupOptions": map[string]any{}},
		"cgroupOptions":       map[string]any{"systemd": "x"},
		"ports": []any{
			map[string]any{"hostPort": float64(8080)},
			map[string]any{"hostPort": float64(0)},
			map[string]any{"containerPort": float64(9000)},
		},
		"resources": map[string]any{
			"requests": map[string]any{"cpu": "1", "ephemeral-storage": "1Gi"},
			"limits":   map[string]any{"memory": "1Gi", "nvidia.com/gpu": "1"},
		},
	}
	vb := IsHardenedDynamicContainer(bad)
	// 预期 7 条违规：privileged、securityContext.cgroupOptions、hostCgroupNamespace、顶层 cgroupOptions、hostPort、ephemeral-storage、扩展资源
	if len(vb) != 7 {
		t.Fatalf("expected 7 violations, got %d: %v", len(vb), vb)
	}
	joined := strings.Join(vb, "\n")
	for _, want := range []string{"privileged", "securityContext.cgroupOptions", "hostCgroupNamespace", "cgroupOptions", "ports[0].hostPort", "ephemeral-storage", "nvidia.com/gpu"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("violations missing %q: %v", want, vb)
		}
	}
	if strings.Contains(joined, "ports[1]") {
		t.Fatalf("hostPort=0 must be allowed: %v", vb)
	}

	// securityContext.cgroupOptions.mountMode=ReadWrite 即使非空字段也必须被识别违规；hostCgroupNamespace=false 允许。
	cgRW := map[string]any{
		"name": "w-rw", "securityContext": map[string]any{"cgroupOptions": map[string]any{"mountMode": "ReadWrite"}},
	}
	if v := IsHardenedDynamicContainer(cgRW); len(v) == 0 || !strings.Contains(strings.Join(v, " "), "cgroupOptions") {
		t.Fatalf("securityContext.cgroupOptions ReadWrite must be rejected, got %v", v)
	}
	goodFalseHCN := map[string]any{"name": "w-hcn", "hostCgroupNamespace": false}
	if v := IsHardenedDynamicContainer(goodFalseHCN); len(v) != 0 {
		t.Fatalf("hostCgroupNamespace=false is allowed, got %v", v)
	}
}

func TestNetworkPolicyExplicitEmptyArrays(t *testing.T) {
	sel := map[string]string{"claude-go.sandbox": "true"}
	np := DefaultDenyNetworkPolicy("deny-all", sel)

	// 验证 types.go omitempty 确实会吞掉 struct 空切片（证明为什么必须走 Raw 通道）
	structJSON, _ := json.Marshal(np)
	if strings.Contains(string(structJSON), `"ingress":[]`) {
		t.Fatalf("precondition check failed: struct marshal unexpectedly kept empty slice: %s", structJSON)
	}

	// 我们的 Raw 序列化保留显式 "ingress":[] 与 "egress":[]
	rawJSON, err := MarshalNetworkPolicyJSON(np)
	if err != nil {
		t.Fatal(err)
	}
	s := string(rawJSON)
	if !strings.Contains(s, `"ingress":[]`) || !strings.Contains(s, `"egress":[]`) || !strings.Contains(s, `"policyTypes":["Ingress","Egress"]`) {
		t.Fatalf("raw NetworkPolicy JSON missing explicit []: %s", s)
	}

	// nil 切片仍然省略字段（灵活语义）
	np.Spec.Egress = nil
	m, err := NetworkPolicyToRaw(np)
	if err != nil {
		t.Fatal(err)
	}
	spec := m["spec"].(map[string]any)
	if _, ok := spec["egress"]; ok {
		t.Fatal("nil Egress should omit egress field")
	}
	if _, ok := spec["ingress"]; !ok {
		t.Fatal("non-nil empty Ingress must be present")
	}

	// PodDenyEgress：egress 显式空数组，ingress 默认 [{}]
	eg := PodDenyEgressNetworkPolicy("deny-egress", sel)
	egJSON, err := MarshalNetworkPolicyJSON(eg)
	if err != nil {
		t.Fatal(err)
	}
	egs := string(egJSON)
	if !strings.Contains(egs, `"egress":[]`) || !strings.Contains(egs, `"ingress":[{}]`) {
		t.Fatalf("PodDenyEgress JSON = %s", egs)
	}

	// 通过 httptest 验证 CreateNetworkPolicy 辅助函数线上发出的 body 真实含 "ingress":[]
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/apis/networking.k8s.io/v1/namespaces/sandbox-ns/networkpolicies" || r.Method != http.MethodPost {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		writeRespJSON(w, 201, map[string]any{"metadata": map[string]any{"name": "deny-all"}})
	}))
	defer srv.Close()

	c, err := k8sclient.New(k8sclient.Config{Server: srv.URL, InsecureSkipTLSVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	npCreate := DefaultDenyNetworkPolicy("deny-all", sel)
	npCreate.Metadata.Namespace = "sandbox-ns"
	if _, err := CreateNetworkPolicy(context.Background(), c, npCreate); err != nil {
		t.Fatalf("k8spolicy.CreateNetworkPolicy: %v", err)
	}
	if !strings.Contains(gotBody, `"ingress":[]`) || !strings.Contains(gotBody, `"egress":[]`) {
		t.Fatalf("server received body missing explicit []: %s", gotBody)
	}
}

func writeRespJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func TestDefaultVAPBundleMatchesFile(t *testing.T) {
	s, err := DefaultVAPBundle()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(s, "ValidatingAdmissionPolicyBinding") || !strings.Contains(s, `claude-go.sandbox-admission: "true"`) {
		t.Fatalf("VAP bundle missing key parts")
	}
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "deploy", "sandbox", "policy", "validating-admission-policy.yaml"))
	if err != nil {
		t.Fatalf("read VAP YAML file: %v", err)
	}
	if string(data) != s {
		t.Fatalf("validating-admission-policy.yaml differs from DefaultVAPBundle() output; regenerate via DefaultVAPBundle()")
	}
}
