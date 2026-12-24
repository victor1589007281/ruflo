package k8spod

import (
	"context"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox/k8sclient"
)

// fakePodAPI 是纯内存线程安全 PodAPI fake：绝不连任何真实集群。
type fakePodAPI struct {
	mu          sync.Mutex
	ns          string
	pods        map[string]*k8sclient.Pod
	nps         map[string]*k8sclient.NetworkPolicy
	specs       map[string]*k8sclient.Pod
	npSpecs     map[string]*k8sclient.NetworkPolicy
	createdPods []string
	deletedPods []string
	deletedNP   []string
	calls       []string

	events    []k8sclient.Event
	eventsErr error

	ssar      map[string]bool
	ssarErr   map[string]error
	ssarAllow bool

	createPodErr   error
	logText        string
	logErr         error
	getCalls       int
	deletePodCnt   int
	deleteNPCnt    int
	createNPCnt    int
	createPodCnt   int
	onCreate       func(p *k8sclient.Pod)
	onGet          func(getCount int, p *k8sclient.Pod)
	ignoreSelector bool
	creationTS     time.Time
}

func newFakePodAPI(ns string) *fakePodAPI {
	return &fakePodAPI{
		ns:        ns,
		pods:      make(map[string]*k8sclient.Pod),
		nps:       make(map[string]*k8sclient.NetworkPolicy),
		specs:     make(map[string]*k8sclient.Pod),
		npSpecs:   make(map[string]*k8sclient.NetworkPolicy),
		ssar:      make(map[string]bool),
		ssarErr:   make(map[string]error),
		ssarAllow: true,
	}
}

func (f *fakePodAPI) Namespace() string { return f.ns }

func (f *fakePodAPI) GetPod(ctx context.Context, ns, name string) (*k8sclient.Pod, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "GetPod")
	p, ok := f.pods[name]
	if !ok {
		return nil, &k8sclient.StatusError{Code: 404, Reason: "NotFound", Message: "pod not found"}
	}
	f.getCalls++
	if f.onGet != nil {
		f.onGet(f.getCalls, p)
	}
	cp := *p
	return &cp, nil
}

func (f *fakePodAPI) CreatePod(ctx context.Context, ns string, pod *k8sclient.Pod) (*k8sclient.Pod, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "CreatePod")
	f.createPodCnt++
	if f.createPodErr != nil {
		return nil, f.createPodErr
	}
	cp := *pod
	lbl := make(map[string]string, len(pod.Metadata.Labels))
	for k, v := range pod.Metadata.Labels {
		lbl[k] = v
	}
	cp.Metadata.Labels = lbl
	if cp.Metadata.CreationTimestamp.IsZero() {
		cp.Metadata.CreationTimestamp = time.Now()
	}
	if !f.creationTS.IsZero() {
		cp.Metadata.CreationTimestamp = f.creationTS
	}
	cp.Status.Phase = "Pending"
	cp.Status.ContainerStatuses = []k8sclient.ContainerStatus{{
		Name:  containerName,
		State: k8sclient.ContainerState{Waiting: &k8sclient.WaitingState{Reason: "ContainerCreating"}},
	}}
	if f.onCreate != nil {
		f.onCreate(&cp)
	}
	f.pods[cp.Metadata.Name] = &cp
	f.specs[cp.Metadata.Name] = &cp
	f.createdPods = append(f.createdPods, cp.Metadata.Name)
	out := cp
	return &out, nil
}

func (f *fakePodAPI) DeletePod(ctx context.Context, ns, name string, graceSeconds *int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "DeletePod")
	f.deletePodCnt++
	if _, ok := f.pods[name]; ok {
		delete(f.pods, name)
		f.deletedPods = append(f.deletedPods, name)
	}
	return nil
}

func (f *fakePodAPI) ListPods(ctx context.Context, ns, labelSelector string, limit int64) (*k8sclient.PodList, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "ListPods")
	out := &k8sclient.PodList{}
	for _, p := range f.pods {
		if f.ignoreSelector || labelsMatchSelector(p.Metadata.Labels, labelSelector) {
			out.Items = append(out.Items, *p)
		}
	}
	return out, nil
}

func (f *fakePodAPI) PodLog(ctx context.Context, ns, podName, containerName string, tailLines *int64) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "PodLog")
	return f.logText, f.logErr
}

func (f *fakePodAPI) SelfSubjectAccess(ctx context.Context, verb, group, resource, subresource, namespace string) (bool, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "SSAR:"+verb+":"+group+":"+resource)
	key := verb + "|" + group + "|" + resource
	if err := f.ssarErr[key]; err != nil {
		return false, "", err
	}
	if v, ok := f.ssar[key]; ok {
		return v, "fake decision", nil
	}
	return f.ssarAllow, "fake default", nil
}

func (f *fakePodAPI) CreateNetworkPolicy(ctx context.Context, ns string, np *k8sclient.NetworkPolicy) (*k8sclient.NetworkPolicy, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "CreateNP")
	f.createNPCnt++
	f.nps[np.Metadata.Name] = np
	f.npSpecs[np.Metadata.Name] = np
	return np, nil
}

func (f *fakePodAPI) DeleteNetworkPolicy(ctx context.Context, ns, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "DeleteNP")
	f.deleteNPCnt++
	delete(f.nps, name)
	f.deletedNP = append(f.deletedNP, name)
	return nil
}

func (f *fakePodAPI) ListPodEvents(ctx context.Context, ns, podName string) ([]k8sclient.Event, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "ListPodEvents")
	if f.eventsErr != nil {
		return nil, f.eventsErr
	}
	return f.events, nil
}

// helpers below

func callIndex(calls []string, want string) int {
	for i, c := range calls {
		if c == want {
			return i
		}
	}
	return -1
}

func setContainerRunning(p *k8sclient.Pod, startedAt time.Time) {
	p.Status.Phase = "Running"
	p.Status.ContainerStatuses = []k8sclient.ContainerStatus{{
		Name:  containerName,
		Ready: true,
		State: k8sclient.ContainerState{Running: &k8sclient.RunningState{StartedAt: startedAt}},
	}}
}

func setContainerTerminated(p *k8sclient.Pod, exitCode int32, reason string, startedAt time.Time) {
	phase := "Succeeded"
	if exitCode != 0 {
		phase = "Failed"
	}
	p.Status.Phase = phase
	p.Status.ContainerStatuses = []k8sclient.ContainerStatus{{
		Name:  containerName,
		Ready: false,
		State: k8sclient.ContainerState{Terminated: &k8sclient.TerminatedState{
			ExitCode:   exitCode,
			Reason:     reason,
			StartedAt:  startedAt,
			FinishedAt: startedAt.Add(time.Second),
		}},
	}}
}
