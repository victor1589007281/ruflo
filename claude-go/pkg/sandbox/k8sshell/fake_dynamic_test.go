package k8sshell

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/anthropic/claude-go/pkg/sandbox/k8sclient"
)

func (f *fakeKube) UpdatePodDynamic(ctx context.Context, ns, name string, mutate func(rawPod map[string]any) error) (*k8sclient.Pod, error) {
	f.updateWrapperIncr()
	const maxAttempts = 3
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		f.mu.Lock()
		st := f.pods[ns+"/"+name]
		if st == nil {
			f.mu.Unlock()
			return nil, &k8sclient.StatusError{Code: 404, Reason: "NotFound"}
		}
		f.advanceLocked(st)
		oldPod := deepCopyPod(&st.pod)
		raw := podToRawMap(oldPod)
		rv := oldPod.Metadata.ResourceVersion
		f.mu.Unlock()

		if err := mutate(raw); err != nil {
			return nil, err
		}
		b, _ := json.Marshal(raw)
		var next k8sclient.Pod
		_ = json.Unmarshal(b, &next)
		next.Status = oldPod.Status // DynamicStrategy 保留旧 status

		f.mu.Lock()
		st = f.pods[ns+"/"+name]
		if st == nil {
			f.mu.Unlock()
			return nil, &k8sclient.StatusError{Code: 404, Reason: "NotFound"}
		}
		f.innerPutAttempts++
		if f.inject409OnNextDynamicPut > 0 {
			f.inject409OnNextDynamicPut--
			f.mu.Unlock()
			lastErr = &k8sclient.StatusError{Code: 409, Reason: "Conflict", Message: "resource version conflict"}
			continue
		}
		if f.failUpdateDynamicErr != nil {
			err := f.failUpdateDynamicErr
			f.mu.Unlock()
			return nil, err
		}
		op, verr := f.validateDynamicRaw(oldPod, &next, raw)
		if verr != nil {
			f.validation422Count++
			f.mu.Unlock()
			return nil, verr // 422 绝不重试
		}
		next.Metadata.ResourceVersion = nextRV(rv)
		f.applyDynamicToStateLocked(st, oldPod, &next, &op)
		f.pods[ns+"/"+name] = st
		st.pod = next
		f.dynamicOps = append(f.dynamicOps, op)
		f.mu.Unlock()
		return deepCopyPod(&next), nil
	}
	return nil, lastErr
}

func (f *fakeKube) updateWrapperIncr() {
	f.mu.Lock()
	f.updateWrapperCalls++
	f.mu.Unlock()
}

func nextRV(rv string) string {
	return rv + "0" // 仅用于变化
}

func (f *fakeKube) validateDynamicRaw(oldPod, newPod *k8sclient.Pod, raw map[string]any) (fakeDynamicOp, error) {
	op := fakeDynamicOp{removeHadStatus: map[string]bool{}, specStatusCleanAtRemove: map[string]bool{}}
	err422 := func(msg string) (fakeDynamicOp, error) {
		return op, &k8sclient.StatusError{Code: 422, Reason: "Invalid", Message: msg}
	}
	specRaw, _ := raw["spec"].(map[string]any)
	ctrsRaw, _ := specRaw["containers"].([]any)

	// initContainers 不可变
	if !reflect.DeepEqual(oldPod.Spec.InitContainers, newPod.Spec.InitContainers) {
		if len(oldPod.Spec.InitContainers) != len(newPod.Spec.InitContainers) {
			return err422("init containers may not be added or removed")
		}
		return err422("init containers spec may not be mutated by k8sshell")
	}
	if newPod.Metadata.DeletionTimestamp != nil || oldPod.Metadata.DeletionTimestamp != nil {
		return err422("pod is terminating")
	}
	if oldPod.Status.Phase != "Running" || !hasPodCondition(oldPod, "Initialized", "True") {
		return err422("pod not Running or not initialized for dynamic change")
	}
	if computeFakeQoS(newPod) != computeFakeQoS(oldPod) {
		return err422("pod QoS class may not change on dynamic container update")
	}

	oldByName := map[string]k8sclient.Container{}
	for _, c := range oldPod.Spec.Containers {
		oldByName[c.Name] = c
	}
	newByName := map[string]k8sclient.Container{}
	for _, c := range newPod.Spec.Containers {
		newByName[c.Name] = c
	}

	for _, c := range newPod.Spec.Containers {
		if _, ok := oldByName[c.Name]; !ok {
			// 新增容器校验
			op.added = append(op.added, c.Name)
			if hasStatusInAll(oldPod, c.Name) {
				return err422(fmt.Sprintf("name %s may not be reused until the previous container's status is removed", c.Name))
			}
		}
	}
	// 对新增 raw 字段做严格校验（cgroupOptions/hostPort/ephemeral-storage/privileged）
	newRawByName := map[string]map[string]any{}
	for _, item := range ctrsRaw {
		if m, ok := item.(map[string]any); ok {
			nm, _ := m["name"].(string)
			newRawByName[nm] = m
		}
	}
	for _, name := range op.added {
		rm := newRawByName[name]
		if rm == nil {
			return err422("missing raw container map for " + name)
		}
		img, _ := rm["image"].(string)
		if strings.TrimSpace(img) == "" {
			return err422("image required")
		}
		if sc, ok := rm["securityContext"].(map[string]any); ok {
			if p, ok := sc["privileged"].(bool); ok && p {
				return err422("privileged containers may not be added")
			}
			if _, ok := sc["cgroupOptions"]; ok {
				return err422("cgroupOptions forbidden")
			}
		}
		if _, ok := rm["cgroupOptions"]; ok {
			return err422("top-level cgroupOptions forbidden")
		}
		if ports, ok := rm["ports"].([]any); ok {
			for _, p := range ports {
				pm, _ := p.(map[string]any)
				if hp, ok := pm["hostPort"]; ok && hp != nil && fmt.Sprint(hp) != "0" {
					return err422("hostPort forbidden")
				}
			}
		}
		res, _ := rm["resources"].(map[string]any)
		for _, sec := range []string{"requests", "limits"} {
			m, _ := res[sec].(map[string]any)
			for k := range m {
				if k != "cpu" && k != "memory" {
					return err422("resource " + k + " is NotSupported for dynamic containers")
				}
			}
		}
		if _, exists := f.lastAddedRaw[name]; exists {
			// 整个 fake 生命周期内同名只允许一次新增（测试也直接断言）
			return err422("container name globally reused in fake lifetime: " + name)
		}
		f.lastAddedRaw[name] = rm
	}

	for _, c := range oldPod.Spec.Containers {
		if _, ok := newByName[c.Name]; !ok {
			// 移除容器校验（allowRemoved && hasStatus）
			op.removed = append(op.removed, c.Name)
			cs := findContainerStatus(oldPod, c.Name)
			hasStatus := cs != nil
			op.removeHadStatus[c.Name] = hasStatus
			op.specStatusCleanAtRemove[c.Name] = !hasStatusInAll(oldPod, c.Name)
			if !hasStatus {
				return err422(fmt.Sprintf("container %s may not be removed until its status is reported", c.Name))
			}
			if c.Name == keeperName {
				return err422("keeper container must never be dynamically removed")
			}
			// 被移除容器原 resources 只允许 cpu/memory
			for k := range c.Resources.Requests {
				if k != "cpu" && k != "memory" {
					return err422("removed container has unsupported resource " + k)
				}
			}
		}
	}
	return op, nil
}

func (f *fakeKube) applyDynamicToStateLocked(st *fakePodState, oldPod, newPod *k8sclient.Pod, op *fakeDynamicOp) {
	// 移除：先从 spec 移除，但 status 在 kubelet 清理前仍保留一段时间（K8s 真实行为）
	for _, cname := range op.removed {
		if f.modelKubeletRemovedRetention {
			st.statusGoneAfter[cname] = -1 // status 不消失（或长期残留）
			if st.terminateAfter == nil {
				st.terminateAfter = make(map[string]int)
			}
			st.terminateAfter[cname] = f.terminateAfterPolls
			continue
		}
		st.statusGoneAfter[cname] = f.removeStatusClearPolls
	}
	// 新增：先上报 Waiting status
	for _, cname := range op.added {
		newPod.Status.ContainerStatuses = append(newPod.Status.ContainerStatuses, k8sclient.ContainerStatus{
			Name: cname, Image: containerImageInSpec(newPod, cname),
			State: k8sclient.ContainerState{Waiting: &k8sclient.WaitingState{Reason: "ContainerCreating"}},
		})
		st.workerReadyPoll[cname] = f.workerRunningAfterPolls
	}
}

func containerImageInSpec(p *k8sclient.Pod, name string) string {
	for _, c := range p.Spec.Containers {
		if c.Name == name {
			return c.Image
		}
	}
	return ""
}

func (f *fakeKube) ListPods(ctx context.Context, ns, labelSelector string, limit int64) (*k8sclient.PodList, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := &k8sclient.PodList{}
	for k, st := range f.pods {
		if ns != "" && !strings.HasPrefix(k, ns+"/") {
			continue
		}
		if matchLabels(st.pod.Metadata.Labels, labelSelector) {
			out.Items = append(out.Items, *deepCopyPod(&st.pod))
		}
	}
	return out, nil
}

func matchLabels(labels map[string]string, selector string) bool {
	if selector == "" {
		return true
	}
	for _, part := range strings.Split(selector, ",") {
		kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
		if len(kv) != 2 || labels[kv[0]] != kv[1] {
			return false
		}
	}
	return true
}

func (f *fakeKube) PodLog(ctx context.Context, ns, podName, containerName string, tailLines *int64) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.podLogCalls++
	st := f.pods[ns+"/"+podName]
	if st == nil {
		return "", &k8sclient.StatusError{Code: 404, Reason: "NotFound"}
	}
	if specHasContainer(&st.pod, containerName) || findContainerStatus(&st.pod, containerName) != nil {
		f.podLogBeforeRemoveCount++
	}
	if s, ok := f.podLogs[podName+"/"+containerName]; ok {
		return s, nil
	}
	return "container-log-line\n", nil
}

func (f *fakeKube) SelfSubjectAccess(ctx context.Context, verb, group, resource, subresource, namespace string) (bool, string, error) {
	if f.ssarErr != nil {
		return false, "", f.ssarErr
	}
	key := verb + "/" + resource
	if subresource != "" {
		key += "/" + subresource
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ssarCalls = append(f.ssarCalls, key)
	if f.ssarDeny[key] {
		return false, "denied by fake RBAC for " + key, nil
	}
	return true, "", nil
}

func (f *fakeKube) ListNodes(ctx context.Context, labelSelector string) (*k8sclient.NodeList, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]k8sclient.Node, len(f.nodes))
	copy(out, f.nodes)
	return &k8sclient.NodeList{Items: out}, nil
}

func (f *fakeKube) CreateNetworkPolicy(ctx context.Context, ns string, np *k8sclient.NetworkPolicy) (*k8sclient.NetworkPolicy, error) {
	if f.failNPCreateErr != nil {
		return nil, f.failNPCreateErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nps[ns+"/"+np.Metadata.Name] = np
	return np, nil
}

func (f *fakeKube) DeleteNetworkPolicy(ctx context.Context, ns, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.nps, ns+"/"+name)
	return nil
}

func (f *fakeKube) liveShellPods() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.pods)
}
