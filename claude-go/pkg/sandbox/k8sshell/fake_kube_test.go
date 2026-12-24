package k8sshell

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox/k8sclient"
)

var (
	_ ShellAPI = (*fakeKube)(nil)
	_ ShellAPI = (*k8sclient.Client)(nil)
)

type fakeDynamicOp struct {
	added                   []string
	removed                 []string
	removeHadStatus         map[string]bool
	specStatusCleanAtRemove map[string]bool
}

type fakePodState struct {
	pod             k8sclient.Pod
	initPolls       int
	workerReadyPoll map[string]int
	statusGoneAfter map[string]int
	terminateAfter  map[string]int // 非 nil 时：移除后 status 变 Terminated 的轮询倒计时（不删除 status）
}

type fakeKube struct {
	mu sync.Mutex
	ns string

	pods map[string]*fakePodState
	nps  map[string]*k8sclient.NetworkPolicy

	nodes     []k8sclient.Node
	ssarDeny  map[string]bool // key verb/resource[/subresource]
	ssarCalls []string
	ssarErr   error
	podLogs   map[string]string

	initReadyAfterPolls     int // 默认 0：第一次 GetPod 即 Running+Initialized
	workerRunningAfterPolls int // 默认 1：PUT 后 containerStatuses 先出现（Waiting），1 次 GetPod 后转 Running
	removeStatusClearPolls  int // 默认 1：remove PUT 后 status 仍保留，再轮询 1~2 次 GetPod 后消失
	// modelKubeletRemovedRetention 模拟真实 kubelet：移除容器进程退出后 status 变为 Terminated 并长期残留
	// （kubelet pruneRemovedContainers 只保留最近 maxRemovedContainers=10 个被移除名字，普通壳内 status 不消失）。
	modelKubeletRemovedRetention bool
	terminateAfterPolls          int // modelKubeletRemovedRetention 下多少轮 GetPod 后转 Terminated（默认 1）
	inject409OnNextDynamicPut    int

	failCreatePodErr     error
	failDeletePodErr     error
	failNPCreateErr      error
	failUpdateDynamicErr error

	createPodCalls          int
	updateWrapperCalls      int
	innerPutAttempts        int
	deletePodCalls          int
	podLogCalls             int
	podLogBeforeRemoveCount int
	validation422Count      int
	peakLivePods            int
	livePodsNow             int

	createdPods  []k8sclient.Pod
	dynamicOps   []fakeDynamicOp
	lastAddedRaw map[string]map[string]any // containerName -> raw map 记录
}

func newFakeKube() *fakeKube {
	return &fakeKube{
		ns:                      "sandbox-test",
		pods:                    make(map[string]*fakePodState),
		nps:                     make(map[string]*k8sclient.NetworkPolicy),
		podLogs:                 make(map[string]string),
		workerRunningAfterPolls: 1,
		removeStatusClearPolls:  1,
		ssarDeny:                make(map[string]bool),
		lastAddedRaw:            make(map[string]map[string]any),
		nodes: []k8sclient.Node{
			{Metadata: k8sclient.ObjectMeta{Name: "node-1"}, Status: k8sclient.NodeStatus{DeclaredFeatures: []string{"DynamicContainers"}}},
		},
	}
}

func (f *fakeKube) Namespace() string { return f.ns }

func deepCopyPod(p *k8sclient.Pod) *k8sclient.Pod {
	b, _ := json.Marshal(p)
	var out k8sclient.Pod
	_ = json.Unmarshal(b, &out)
	return &out
}

func podToRawMap(p *k8sclient.Pod) map[string]any {
	b, _ := json.Marshal(p)
	m := map[string]any{}
	_ = json.Unmarshal(b, &m)
	return m
}

func (f *fakeKube) GetPod(ctx context.Context, ns, name string) (*k8sclient.Pod, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st := f.pods[ns+"/"+name]
	if st == nil {
		return nil, &k8sclient.StatusError{Code: 404, Reason: "NotFound", Message: "pod not found"}
	}
	f.advanceLocked(st)
	return deepCopyPod(&st.pod), nil
}

func (f *fakeKube) GetPodRaw(ctx context.Context, ns, name string) (map[string]any, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st := f.pods[ns+"/"+name]
	if st == nil {
		return nil, &k8sclient.StatusError{Code: 404, Reason: "NotFound", Message: "pod not found"}
	}
	f.advanceLocked(st)
	return podToRawMap(&st.pod), nil
}

func (f *fakeKube) advanceLocked(st *fakePodState) {
	if st.pod.Metadata.DeletionTimestamp != nil {
		return
	}
	if st.pod.Status.Phase == "Pending" {
		if st.initPolls <= 0 {
			st.pod.Status.Phase = "Running"
			st.pod.Status.PodIP = fmt.Sprintf("10.244.%d.%d", len(st.pod.Metadata.Name)%200+1, (len(st.pod.Metadata.Name)*7)%200+2)
			condSet(&st.pod.Status.Conditions, "Initialized", "True")
			st.pod.Status.InitContainerStatuses = []k8sclient.ContainerStatus{
				{Name: initName, Ready: true, Image: st.pod.Spec.InitContainers[0].Image, State: k8sclient.ContainerState{Terminated: &k8sclient.TerminatedState{ExitCode: 0}}},
			}
			// 补齐 keeper 的 Running status（原有动态 worker status 若有则保留）。
			var nonKeeper []k8sclient.ContainerStatus
			for _, cs := range st.pod.Status.ContainerStatuses {
				if cs.Name != keeperName {
					nonKeeper = append(nonKeeper, cs)
				}
			}
			keeperCS := k8sclient.ContainerStatus{
				Name: keeperName, Ready: true, Image: st.pod.Spec.Containers[0].Image,
				State: k8sclient.ContainerState{Running: &k8sclient.RunningState{StartedAt: time.Now()}},
			}
			st.pod.Status.ContainerStatuses = append([]k8sclient.ContainerStatus{keeperCS}, nonKeeper...)
		} else {
			st.initPolls--
			return
		}
	}
	for cname, rem := range st.workerReadyPoll {
		csIdx := -1
		for i := range st.pod.Status.ContainerStatuses {
			if st.pod.Status.ContainerStatuses[i].Name == cname {
				csIdx = i
				break
			}
		}
		if csIdx < 0 {
			delete(st.workerReadyPoll, cname)
			continue
		}
		if rem <= 0 {
			st.pod.Status.ContainerStatuses[csIdx].State = k8sclient.ContainerState{Running: &k8sclient.RunningState{StartedAt: time.Now()}}
			st.pod.Status.ContainerStatuses[csIdx].Ready = true
			st.pod.Status.ContainerStatuses[csIdx].ContainerID = "container://" + cname
			delete(st.workerReadyPoll, cname)
		} else {
			st.workerReadyPoll[cname] = rem - 1
		}
	}
	for cname, rem := range st.terminateAfter {
		csIdx := -1
		for i := range st.pod.Status.ContainerStatuses {
			if st.pod.Status.ContainerStatuses[i].Name == cname {
				csIdx = i
				break
			}
		}
		if csIdx < 0 {
			delete(st.terminateAfter, cname)
			continue
		}
		if rem <= 0 {
			st.pod.Status.ContainerStatuses[csIdx].State = k8sclient.ContainerState{
				Terminated: &k8sclient.TerminatedState{ExitCode: 0, Reason: "Completed", FinishedAt: time.Now()},
			}
			st.pod.Status.ContainerStatuses[csIdx].Ready = false
			delete(st.terminateAfter, cname)
		} else {
			st.terminateAfter[cname] = rem - 1
		}
	}
	for cname, rem := range st.statusGoneAfter {
		if rem < 0 {
			continue // 负值表示 status 长期残留（模拟 kubelet 保留被移除死容器 status）
		}
		if rem <= 0 {
			out := st.pod.Status.ContainerStatuses[:0]
			for _, cs := range st.pod.Status.ContainerStatuses {
				if cs.Name != cname {
					out = append(out, cs)
				}
			}
			st.pod.Status.ContainerStatuses = out
			delete(st.statusGoneAfter, cname)
		} else {
			st.statusGoneAfter[cname] = rem - 1
		}
	}
}

func condSet(conds *[]k8sclient.PodCondition, typ, status string) {
	for i := range *conds {
		if (*conds)[i].Type == typ {
			(*conds)[i].Status = status
			return
		}
	}
	*conds = append(*conds, k8sclient.PodCondition{Type: typ, Status: status})
}

func (f *fakeKube) CreatePod(ctx context.Context, ns string, pod *k8sclient.Pod) (*k8sclient.Pod, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failCreatePodErr != nil {
		return nil, f.failCreatePodErr
	}
	if pod == nil || len(pod.Spec.Containers) == 0 {
		return nil, &k8sclient.StatusError{Code: 422, Reason: "Invalid", Message: "spec.containers required"}
	}
	// 壳初始 Pod 必须 Guaranteed QoS（init + keeper 各自 cpu/memory requests==limits 非零）
	if q := computeFakeQoS(pod); q != "Guaranteed" {
		f.validation422Count++
		return nil, &k8sclient.StatusError{Code: 422, Reason: "Invalid", Message: "shell pod QoS is " + q + ", expected Guaranteed"}
	}
	cp := deepCopyPod(pod)
	cp.Metadata.ResourceVersion = "1"
	cp.Metadata.UID = randHex(4)
	cp.Metadata.CreationTimestamp = time.Now()
	st := &fakePodState{
		pod:             *cp,
		initPolls:       f.initReadyAfterPolls,
		workerReadyPoll: make(map[string]int),
		statusGoneAfter: make(map[string]int),
		terminateAfter:  make(map[string]int),
	}
	st.pod.Status = k8sclient.PodStatus{
		Phase:      "Pending",
		Conditions: []k8sclient.PodCondition{{Type: "Initialized", Status: "False"}},
	}
	f.pods[ns+"/"+pod.Metadata.Name] = st
	f.createPodCalls++
	f.createdPods = append(f.createdPods, *deepCopyPod(cp))
	f.livePodsNow++
	if f.livePodsNow > f.peakLivePods {
		f.peakLivePods = f.livePodsNow
	}
	return deepCopyPod(cp), nil
}

func computeFakeQoS(pod *k8sclient.Pod) string {
	all := append(append([]k8sclient.Container{}, pod.Spec.InitContainers...), pod.Spec.Containers...)
	for _, c := range all {
		for _, r := range []string{"cpu", "memory"} {
			req := c.Resources.Requests[r]
			lim := c.Resources.Limits[r]
			if req == "" || req != lim || req == "0" || req == "0m" {
				return "Burstable"
			}
		}
	}
	return "Guaranteed"
}

func (f *fakeKube) DeletePod(ctx context.Context, ns, name string, graceSeconds *int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletePodCalls++
	if f.failDeletePodErr != nil {
		return f.failDeletePodErr
	}
	key := ns + "/" + name
	if _, ok := f.pods[key]; !ok {
		return &k8sclient.StatusError{Code: 404, Reason: "NotFound", Message: "already gone"}
	}
	delete(f.pods, key)
	f.livePodsNow--
	return nil
}
