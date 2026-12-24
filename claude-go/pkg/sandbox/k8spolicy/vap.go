package k8spolicy

import (
	"bytes"
	"fmt"
	"io"

	"go.yaml.in/yaml/v2"
)

// DefaultVAPBundle 返回可直接 `kubectl apply -f` 的 ValidatingAdmissionPolicy + Binding 多文档 YAML。
// 与 deploy/sandbox/policy/validating-admission-policy.yaml 内容保持一致（测试校验逐字节相同）。
//
// 与 K8s 内置 422 校验的分工：
//   - K8s 内置校验（ValidatePodCreate / ValidatePodUpdate / ValidatePodDynamicUpdate）负责 schema 合法性、
//     不可变字段、pods/dynamic 主容器增删、resize、QoS 等核心规则；违反返回 422 StatusReason=Invalid。
//   - 本 VAP 在其之上叠加沙箱安全策略兜底（VAP 校验失败的 admission 响应同样为 422 Invalid）：
//     禁 hostNetwork/hostPID/hostIPC、禁任何容器 privileged=true、serviceAccountName 白名单、
//     pods/dynamic 新增容器禁 hostPort / ephemeral-storage 资源键。
//     即使 namespace 的 PSA 标签被误改或某集群放宽了内置限制，本策略仍独立生效。
//   - 403 Forbidden 属于 RBAC / PSA enforce 拒绝层，与本 VAP 的 422 策略拒绝分层互补。
//
// 作用域：ValidatingAdmissionPolicyBinding 通过 namespaceSelector.matchLabels 绑定
// `claude-go.sandbox-admission: "true"`，只对显式打该标签的沙箱 namespace 生效，绝不污染 default 或集群全局。
func DefaultVAPBundle() (string, error) {
	// 自检常量 YAML 语法，保证导出的字符串始终可解析
	dec := yaml.NewDecoder(bytes.NewReader([]byte(vapBundleYAML)))
	docs := 0
	for {
		var m map[string]any
		err := dec.Decode(&m)
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", fmt.Errorf("k8spolicy: internal VAP YAML invalid: %w", err)
		}
		if len(m) > 0 {
			docs++
		}
	}
	if docs != 2 {
		return "", fmt.Errorf("k8spolicy: internal VAP bundle expected 2 documents, got %d", docs)
	}
	return vapBundleYAML, nil
}

const vapBundleYAML = `# ValidatingAdmissionPolicy 沙箱安全准入策略 + 限定作用域 Binding。
#
# 与 K8s 内置 422 校验的分工：
#   1) K8s 内置 API 校验（ValidatePodCreate / ValidatePodDynamicUpdate 等）负责 OpenAPI schema、
#      不可变字段（如容器名集合常规变更限制、serviceAccountName 创建后不可变）、pods/dynamic 只允许增删
#      主容器（initContainers 不可增删）、in-place resize 与 QoS Class 不变等规则，违反时返回 422 Invalid。
#   2) 本 VAP 在内置 422 之上叠加“沙箱安全基线策略”（拒绝同样以 422 Invalid 返回）：
#      - 禁 hostNetwork / hostPID / hostIPC；
#      - 禁 containers / initContainers / ephemeralContainers 任意容器 securityContext.privileged == true；
#      - serviceAccountName 若非空必须在白名单内（variables.allowedServiceAccounts，默认 default 与 claude-go-sandbox）；
#      - pods/dynamic UPDATE 时“新增容器”（对比 oldObject 不存在的容器名）禁带非 0 hostPort 与
#        ephemeral-storage 资源键，禁 hostCgroupNamespace=true 与 securityContext.cgroupOptions
#        （后两项真实字段路径受 Alpha feature gate 控制，未开时 apiserver 在 admission 前剥离字段；
#        本条作为 feature gate 未来开启后的纵深防御，内建动态更新规则本身不专门限制这些字段）。
#      这样即使 namespace 的 PSA enforce 标签被误改或放宽，仍有独立策略层兜底。
#   3) RBAC 与 Pod Security Admission (PSA) 负责 403 层面的身份/标签拦截（见 rbac.yaml 与 namespace.yaml）。
#
# 作用域安全：Binding 只在带 label claude-go.sandbox-admission="true" 的 namespace 生效（见 namespace.yaml），
# 绝不作用于 default、kube-system 或集群全局默认命名空间。
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicy
metadata:
  name: claude-go-sandbox-hardening
  labels:
    app.kubernetes.io/managed-by: claude-go
spec:
  failurePolicy: Fail
  variables:
    # 沙箱允许使用的非空 serviceAccountName 白名单；空字符串（默认 default SA）单独放行
    - name: allowedServiceAccounts
      expression: "['default', 'claude-go-sandbox']"
  matchConstraints:
    resourceRules:
      - apiGroups: [""]
        apiVersions: ["v1"]
        operations: ["CREATE", "UPDATE"]
        resources: ["pods"]
      - apiGroups: [""]
        apiVersions: ["v1"]
        operations: ["UPDATE"]
        resources: ["pods/dynamic"]
  validations:
    - expression: "!has(object.spec) || !has(object.spec.hostNetwork) || !object.spec.hostNetwork"
      message: "sandbox pods must not enable hostNetwork (use pod network namespace)"
    - expression: "!has(object.spec) || !has(object.spec.hostPID) || !object.spec.hostPID"
      message: "sandbox pods must not enable hostPID"
    - expression: "!has(object.spec) || !has(object.spec.hostIPC) || !object.spec.hostIPC"
      message: "sandbox pods must not enable hostIPC"
    - expression: >-
        (!has(object.spec) || !has(object.spec.containers) || !object.spec.containers.exists(c, has(c.securityContext) && has(c.securityContext.privileged) && c.securityContext.privileged))
        && (!has(object.spec) || !has(object.spec.initContainers) || !object.spec.initContainers.exists(c, has(c.securityContext) && has(c.securityContext.privileged) && c.securityContext.privileged))
        && (!has(object.spec) || !has(object.spec.ephemeralContainers) || !object.spec.ephemeralContainers.exists(c, has(c.securityContext) && has(c.securityContext.privileged) && c.securityContext.privileged))
      message: "privileged containers (securityContext.privileged=true) are forbidden in sandbox pods"
    - expression: >-
        !has(object.spec) || !has(object.spec.serviceAccountName) || object.spec.serviceAccountName == '' || object.spec.serviceAccountName in variables.allowedServiceAccounts
      message: "serviceAccountName is not in the sandbox whitelist (default, claude-go-sandbox)"
    - expression: >-
        !has(request.subResource) || request.subResource != 'dynamic' || oldObject == null || !has(oldObject.spec)
        || !has(object.spec) || !has(object.spec.containers)
        || !object.spec.containers.exists(nc,
             !oldObject.spec.containers.exists(oc, oc.name == nc.name) && (
               (has(nc.ports) && nc.ports.exists(p, has(p.hostPort) && p.hostPort != 0))
               || (has(nc.resources) && (
                    (has(nc.resources.requests) && 'ephemeral-storage' in nc.resources.requests)
                    || (has(nc.resources.limits) && 'ephemeral-storage' in nc.resources.limits)
                  ))
             ))
      message: "dynamically added containers via pods/dynamic must not set non-zero hostPort or ephemeral-storage requests/limits"
    - expression: >-
        !has(request.subResource) || request.subResource != 'dynamic' || oldObject == null || !has(oldObject.spec)
        || !has(object.spec) || !has(object.spec.containers)
        || !object.spec.containers.exists(nc,
             !oldObject.spec.containers.exists(oc, oc.name == nc.name) && (
               (has(nc.hostCgroupNamespace) && nc.hostCgroupNamespace)
               || (has(nc.securityContext) && has(nc.securityContext.cgroupOptions))
             )
           )
      message: "dynamically added containers via pods/dynamic must not set hostCgroupNamespace=true or securityContext.cgroupOptions"
---
apiVersion: admissionregistration.k8s.io/v1
kind: ValidatingAdmissionPolicyBinding
metadata:
  name: claude-go-sandbox-hardening
  labels:
    app.kubernetes.io/managed-by: claude-go
spec:
  policyName: claude-go-sandbox-hardening
  validationActions: ["Deny"]
  matchResources:
    namespaceSelector:
      matchLabels:
        claude-go.sandbox-admission: "true"
`
