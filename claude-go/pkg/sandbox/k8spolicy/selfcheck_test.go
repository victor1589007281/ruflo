package k8spolicy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/anthropic/claude-go/pkg/sandbox/k8sclient"
)

type selfcheckMockOpt struct {
	declareDC       bool
	declareVol      bool
	denyRBACKey     string
	denyDryRunCode  int
	denyDryRunMsg   string
	namespaceLabels map[string]string
}

func newSelfCheckServer(t *testing.T, opt selfcheckMockOpt) (*httptest.Server, *int32) {
	t.Helper()
	var sideEffects int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/version":
			writeRespJSON(w, 200, map[string]string{"gitVersion": "v1.34.2", "gitCommit": "cafebabe"})
		case r.URL.Path == "/api/v1/nodes" && r.Method == http.MethodGet:
			feat1 := []string{}
			if opt.declareDC {
				feat1 = append(feat1, "DynamicContainers")
			}
			feat2 := append([]string{}, feat1...)
			if opt.declareVol {
				feat2 = append(feat2, "DynamicNodeLocalEphemeralVolumes")
			}
			writeRespJSON(w, 200, map[string]any{"items": []any{
				map[string]any{"metadata": map[string]any{"name": "n1"}, "status": map[string]any{"declaredFeatures": feat1}},
				map[string]any{"metadata": map[string]any{"name": "n2"}, "status": map[string]any{"declaredFeatures": feat2}},
			}})
		case r.URL.Path == "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			ra := body["spec"].(map[string]any)["resourceAttributes"].(map[string]any)
			key := ra["resource"].(string) + ":" + ra["verb"].(string)
			if sub, ok := ra["subresource"].(string); ok && sub != "" {
				v := ra["verb"].(string)
			if ra["resource"].(string) == "pods" && sub == "dynamic" && v == "update" {
				v = "put" // 对外 SelfCheck RBAC key 固定为 pods/dynamic:put
			}
			key = ra["resource"].(string) + "/" + sub + ":" + v
			}
			if ra["resource"] == "nodes" {
				if ns, _ := ra["namespace"].(string); ns != "" {
					t.Errorf("cluster-scoped nodes SSAR must have empty namespace, got %q", ns)
				}
			}
			allowed := true
			if opt.denyRBACKey != "" && key == opt.denyRBACKey {
				allowed = false
			}
			writeRespJSON(w, 201, map[string]any{"status": map[string]any{"allowed": allowed, "reason": "mock decision"}})
		case strings.HasPrefix(r.URL.Path, "/api/v1/namespaces/") && r.Method == http.MethodGet:
			ns := strings.TrimPrefix(r.URL.Path, "/api/v1/namespaces/")
			labels := opt.namespaceLabels
			if labels == nil {
				labels = map[string]string{"pod-security.kubernetes.io/enforce": "baseline", "claude-go.sandbox-admission": "true"}
			}
			if ns == "missing-ns" {
				writeRespJSON(w, 404, map[string]any{"reason": "NotFound", "message": "namespaces \"missing-ns\" not found", "code": 404})
				return
			}
			writeRespJSON(w, 200, map[string]any{"metadata": map[string]any{"name": ns, "labels": labels}})
		case strings.HasPrefix(r.URL.Path, "/api/v1/namespaces/") && strings.HasSuffix(r.URL.Path, "/pods") && r.Method == http.MethodPost:
			if r.URL.Query().Get("dryRun") != "All" {
				// 非 dry-run 创建！SelfCheck 绝不允许触发真实创建
				atomic.AddInt32(&sideEffects, 1)
				t.Errorf("SelfCheck attempted real Pod create without dryRun=All: %s", r.URL)
			}
			var podBody map[string]any
			_ = json.NewDecoder(r.Body).Decode(&podBody)
			ctrs, _ := podBody["spec"].(map[string]any)["containers"].([]any)
			if len(ctrs) != 1 {
				t.Errorf("probe pod should have exactly 1 container, got %d", len(ctrs))
			} else {
				sc, _ := ctrs[0].(map[string]any)["securityContext"].(map[string]any)
				if priv, _ := sc["privileged"].(bool); priv {
					t.Errorf("probe container must not be privileged")
				}
			}
			if opt.denyDryRunCode != 0 {
				reason := "Forbidden"
				if opt.denyDryRunCode == 404 {
					reason = "NotFound"
				} else if opt.denyDryRunCode == 422 {
					reason = "Invalid"
				}
				writeRespJSON(w, opt.denyDryRunCode, map[string]any{"reason": reason, "message": opt.denyDryRunMsg, "code": opt.denyDryRunCode})
				return
			}
			// 探针本身必须为加固非特权容器
			writeRespJSON(w, 201, map[string]any{"metadata": map[string]any{"name": "claude-go-selfcheck-probe"}})
		case r.Method == http.MethodDelete || r.URL.Path == "/apis/batch/v1/namespaces" || strings.Contains(r.URL.Path, "/jobs"):
			atomic.AddInt32(&sideEffects, 1)
			t.Errorf("SelfCheck triggered non-readonly request: %s %s", r.Method, r.URL.Path)
			writeRespJSON(w, 403, map[string]any{"reason": "Forbidden", "message": "unexpected", "code": 403})
		default:
			writeRespJSON(w, 404, map[string]any{"reason": "NotFound", "message": "no mock route " + r.URL.Path, "code": 404})
		}
	}))
	return srv, &sideEffects
}

func TestSelfCheckHealthyAndRBACDeny(t *testing.T) {
	// 1) 全就绪场景：OK=true、Dynamic 字段与 RBAC map 正确、无真实写副作用
	srv, sideEffects := newSelfCheckServer(t, selfcheckMockOpt{declareDC: true, declareVol: true})
	defer srv.Close()
	c, err := k8sclient.New(k8sclient.Config{Server: srv.URL, InsecureSkipTLSVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := SelfCheck(context.Background(), c, "claude-go-sandbox")
	if err != nil {
		t.Fatal(err)
	}
	if !rep.OK || !rep.DynamicContainersDeclared || !rep.DynamicVolumesDeclared || !rep.DryRunCreateOK {
		t.Fatalf("healthy SelfCheck report not OK: %+v", rep)
	}
	if rep.Version.GitVersion != "v1.34.2" || rep.Version.GitCommit != "cafebabe" {
		t.Fatalf("Version = %+v", rep.Version)
	}
	if len(rep.RBAC) != len(selfCheckRBACItems) {
		t.Fatalf("RBAC map size = %d, want %d", len(rep.RBAC), len(selfCheckRBACItems))
	}
	if !rep.RBAC["pods/dynamic:put"] || !rep.RBAC["networkpolicies:create"] || !rep.RBAC["jobs:create"] || !rep.RBAC["nodes:list"] {
		t.Fatalf("RBAC entries wrong: %v", rep.RBAC)
	}
	if rep.PSANamespaceLabels["pod-security.kubernetes.io/enforce"] != "baseline" {
		t.Fatalf("PSANamespaceLabels = %v", rep.PSANamespaceLabels)
	}
	if rep.PSABlocksSandboxPods || rep.DryRunError != "" {
		t.Fatalf("unexpected PSA/dryRun error fields: %+v", rep)
	}
	if atomic.LoadInt32(sideEffects) != 0 {
		t.Fatalf("SelfCheck caused side effects")
	}
	if rep.RemediationHints == nil {
		t.Fatal("RemediationHints must be non-nil")
	}

	// 2) 动态必需权限 pods/dynamic:put 被拒：OK=false，RBAC 对应键为 false，有修复提示
	srv2, _ := newSelfCheckServer(t, selfcheckMockOpt{declareDC: true, denyRBACKey: "pods/dynamic:put"})
	defer srv2.Close()
	c2, _ := k8sclient.New(k8sclient.Config{Server: srv2.URL, InsecureSkipTLSVerify: true})
	rep2, err := SelfCheck(context.Background(), c2, "claude-go-sandbox")
	if err != nil {
		t.Fatal(err)
	}
	if rep2.OK {
		t.Fatalf("OK must be false when pods/dynamic:put denied")
	}
	if rep2.RBAC["pods/dynamic:put"] {
		t.Fatal("RBAC[pods/dynamic:put] must be false")
	}
	if !strings.Contains(strings.Join(rep2.RemediationHints, "\n"), "pods/dynamic:put") {
		t.Fatalf("RemediationHints must mention denied pods/dynamic:put: %v", rep2.RemediationHints)
	}
	// 非动态必需权限被拒（如 jobs:delete）：RBAC 记录 false，但不拖垮动态壳核心 OK 判定
	srv3, _ := newSelfCheckServer(t, selfcheckMockOpt{declareDC: true, denyRBACKey: "jobs:delete"})
	defer srv3.Close()
	c3, _ := k8sclient.New(k8sclient.Config{Server: srv3.URL, InsecureSkipTLSVerify: true})
	rep3, _ := SelfCheck(context.Background(), c3, "claude-go-sandbox")
	if rep3.RBAC["jobs:delete"] || !rep3.OK {
		t.Fatalf("jobs:delete denial should be reported in RBAC but not break core dynamic-shell OK: %+v", rep3)
	}
}

func TestSelfCheckPSARejectsDryRun(t *testing.T) {
	srv, sideEffects := newSelfCheckServer(t, selfcheckMockOpt{
		declareDC:      true,
		denyDryRunCode: 403,
		denyDryRunMsg:  `pods "claude-go-selfcheck-probe" is forbidden: violates PodSecurity "restricted:latest": runAsNonRoot != true (pod or container "probe" must set securityContext.runAsNonRoot=true)`,
		namespaceLabels: map[string]string{
			"pod-security.kubernetes.io/enforce": "restricted",
		},
	})
	defer srv.Close()
	c, _ := k8sclient.New(k8sclient.Config{Server: srv.URL, InsecureSkipTLSVerify: true})
	rep, err := SelfCheck(context.Background(), c, "claude-go-sandbox")
	if err != nil {
		t.Fatal(err)
	}
	if rep.DryRunCreateOK || !rep.PSABlocksSandboxPods {
		t.Fatalf("expected DryRunCreateOK=false and PSABlocksSandboxPods=true: %+v", rep)
	}
	if !strings.Contains(rep.DryRunError, "PodSecurity") {
		t.Fatalf("DryRunError should record PSA rejection reason: %q", rep.DryRunError)
	}
	if rep.PSANamespaceLabels["pod-security.kubernetes.io/enforce"] != "restricted" {
		t.Fatalf("PSANamespaceLabels = %v", rep.PSANamespaceLabels)
	}
	hints := strings.Join(rep.RemediationHints, "\n")
	if !strings.Contains(hints, "PSA") || !strings.Contains(hints, "baseline") {
		t.Fatalf("RemediationHints should include PSA baseline guidance: %v", rep.RemediationHints)
	}
	// PSA 基线拒绝单独呈现并给提示，动态壳核心项全部就绪时 OK 仍为 true 且报告可读
	if !rep.OK {
		t.Fatalf("OK should reflect dynamic-shell essentials only; got false: %+v", rep)
	}
	if atomic.LoadInt32(sideEffects) != 0 {
		t.Fatal("SelfCheck caused non-dry-run side effects")
	}
}

func TestSelfCheckMissingFeatureAndNamespace(t *testing.T) {
	srv, _ := newSelfCheckServer(t, selfcheckMockOpt{
		declareDC:      false,
		denyDryRunCode: 404,
		denyDryRunMsg:  `namespaces "missing-ns" not found`,
	})
	defer srv.Close()
	c, _ := k8sclient.New(k8sclient.Config{Server: srv.URL, InsecureSkipTLSVerify: true})
	rep, err := SelfCheck(context.Background(), c, "missing-ns")
	if err != nil {
		t.Fatal(err)
	}
	if rep.DynamicContainersDeclared || rep.OK || rep.PSABlocksSandboxPods || rep.DryRunCreateOK {
		t.Fatalf("missing feature/ns flags wrong: %+v", rep)
	}
	hints := strings.Join(rep.RemediationHints, "\n")
	if !strings.Contains(hints, "DynamicContainers") || !strings.Contains(hints, "namespace.yaml") {
		t.Fatalf("expected feature gate and namespace remediation hints: %s", hints)
	}
}
