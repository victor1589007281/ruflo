package k8spod

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox"
	"github.com/anthropic/claude-go/pkg/sandbox/k8sclient"
)

func TestNewDriverAndCapabilities(t *testing.T) {
	if _, err := NewDriver(Config{}); err == nil {
		t.Fatal("expected error for nil Client")
	}
	f := newFakePodAPI("sbx-ns")
	d, err := NewDriver(Config{
		Client:       f,
		RuntimeClass: "gvisor",
		NodeSelector: map[string]string{"pool": "sandbox"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var _ sandbox.Driver = d
	if d.Name() != "k8s-pod" {
		t.Fatalf("Name() = %q", d.Name())
	}
	caps := d.Capabilities(context.Background())
	if caps.IsolationClass != sandbox.IsolationContainer || caps.ExecTransport != "k8s-container-command" {
		t.Fatalf("unexpected caps: %+v", caps)
	}
	if caps.SessionReuse || caps.CleanInstancePool || caps.PooledShells || caps.FileAPI {
		t.Fatalf("caps must not claim reuse/pool/fileAPI: %+v", caps)
	}
	if !caps.CanMemory || !caps.CanCPU || caps.CanPids || !caps.K8SNetworkIsolatedPods {
		t.Fatalf("caps resource/network flags wrong: %+v", caps)
	}
	if !containsStr(caps.WorkspaceModes, "emptyDir") || !containsStr(caps.WorkspaceModes, "none") || containsStr(caps.WorkspaceModes, "pvc") {
		t.Fatalf("workspace modes wrong without PVC: %v", caps.WorkspaceModes)
	}
	if !containsStr(caps.NetworkModes, "inherit") || !containsStr(caps.NetworkModes, "none") {
		t.Fatalf("network modes wrong: %v", caps.NetworkModes)
	}
	if len(caps.RuntimeClasses) != 1 || caps.RuntimeClasses[0] != "gvisor" {
		t.Fatalf("runtime classes wrong: %v", caps.RuntimeClasses)
	}
	if !containsStr(capsFor(t, f, Config{PVCName: "ws"}).WorkspaceModes, "pvc") {
		t.Fatal("pvc mode should be declared when PVCName configured")
	}

	inst, err := d.Acquire(context.Background(), sandbox.DriverAcquireSpec{})
	if err != nil {
		t.Fatal(err)
	}
	if err := inst.ReadFile(context.Background(), "/a", io.Discard); !errors.Is(err, sandbox.ErrCapabilityMissing) {
		t.Fatalf("ReadFile err = %v, want ErrCapabilityMissing", err)
	}
	if err := inst.WriteFile(context.Background(), "/a", strings.NewReader("x")); !errors.Is(err, sandbox.ErrCapabilityMissing) {
		t.Fatalf("WriteFile err = %v, want ErrCapabilityMissing", err)
	}
}

func capsFor(t *testing.T, f PodAPI, cfg Config) sandbox.Capabilities {
	t.Helper()
	cfg.Client = f
	d, err := NewDriver(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return d.Capabilities(context.Background())
}

func containsStr(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func TestProbeRBAC(t *testing.T) {
	f := newFakePodAPI("sbx-ns")
	d, err := NewDriver(Config{Client: f})
	if err != nil {
		t.Fatal(err)
	}
	p := d.Probe(context.Background())
	if !p.OK || p.Runtime != "k8s-pod" || !p.CanMemory || !p.CanCPU || p.CanPids || p.Latency <= 0 {
		t.Fatalf("unexpected probe result: %+v", p)
	}
	if len(f.createdPods) != 0 {
		t.Fatal("Probe must never create Pods")
	}

	f.ssar["create|networking.k8s.io|networkpolicies"] = false
	p = d.Probe(context.Background())
	if p.OK || !strings.Contains(p.Detail, "networkpolicies") || !strings.Contains(p.Detail, "denied") {
		t.Fatalf("denied NP should make Probe fail with detail: %+v", p)
	}

	delete(f.ssar, "create|networking.k8s.io|networkpolicies")
	f.ssarErr["get||pods"] = errors.New("ssar forbidden")
	p = d.Probe(context.Background())
	if p.OK || !strings.Contains(p.Detail, "unknown") || !strings.Contains(p.Detail, "SSAR") {
		t.Fatalf("SSAR error should mark unknown and OK=false: %+v", p)
	}
}

func TestExecSuccessSpecSecurityNetworkAndPVC(t *testing.T) {
	f := newFakePodAPI("sbx-ns")
	f.logText = "hello\nworld\n"
	f.onGet = func(n int, p *k8sclient.Pod) {
		if n == 1 {
			p.Status.Conditions = []k8sclient.PodCondition{{Type: "PodScheduled", Status: "True", LastTransitionTime: time.Now().Add(-50 * time.Millisecond)}}
			setContainerRunning(p, time.Now())
			p.Status.Conditions = []k8sclient.PodCondition{{Type: "PodScheduled", Status: "True", LastTransitionTime: time.Now().Add(-50 * time.Millisecond)}}
			return
		}
		setContainerTerminated(p, 0, "Completed", time.Now().Add(-time.Second))
	}
	d, err := NewDriver(Config{
		Client:          f,
		Image:           "golang:1.24",
		Images:          []string{"golang:1.24", "python:3.12-slim"},
		RuntimeClass:    "gvisor",
		ServiceAccount:  "sbx-sa",
		NodeSelector:    map[string]string{"pool": "sbx"},
		NetworkDisabled: true,
		PVCName:         "ws-pvc",
		PVCSubPath:      "base",
		PollInterval:    15 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	inst, err := d.Acquire(context.Background(), sandbox.DriverAcquireSpec{AcquireSpec: sandbox.AcquireSpec{
		TrustDomain: sandbox.TrustDomainUntrusted,
		SessionID:   "sess-1",
		Workspace:   sandbox.WorkspaceSpec{Mode: sandbox.WorkspacePVC, SubPath: "team/run"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	l := inst.Lease()
	if l.ID == "" || l.SandboxID != inst.ID() || l.Epoch != 1 || l.Driver != "k8s-pod" || l.TrustDomain != sandbox.TrustDomainUntrusted {
		t.Fatalf("bad lease: %+v", l)
	}
	if rem := time.Until(l.ExpiresAt); rem < 9*time.Minute || rem > 11*time.Minute {
		t.Fatalf("default lease expiry not ~10m: %v", rem)
	}
	if len(f.pods) != 0 {
		t.Fatal("Acquire must not pre-create Pods")
	}

	args := []string{"go", "version", "./pkg/..."}
	res, err := inst.Exec(context.Background(), sandbox.CommandSpec{
		ID:    "cmd-1",
		Cwd:   "/home/victor/host/project", // host path must NOT leak into container workingDir
		Args:  args,
		Env:   map[string]string{"FOO": "bar"},
		Image: "python:3.12-slim",
		Limits: sandbox.ResourceLimits{
			MemoryMaxMB: 512, CPUQuotaPercent: 200, Timeout: 5 * time.Second,
		},
	})
	if err != nil || res.Failed() {
		t.Fatalf("expected success, got res=%+v err=%v", res, err)
	}
	if res.ExitCode != 0 || res.FailureKind != sandbox.FailureNone || res.Err != nil {
		t.Fatalf("unexpected result: %+v", res)
	}
	if res.Runtime != "k8s-pod" || res.DriverName != "k8s-pod" || res.IsolationClass != "container" || res.AcquirePath != sandbox.AcquireNewPod || res.TrustDomain != sandbox.TrustDomainUntrusted {
		t.Fatalf("result metadata wrong: %+v", res)
	}
	if res.StdoutPreview != "hello\nworld\n" || res.CombinedPreview != "hello\nworld\n" || res.StderrPreview != "" || !strings.Contains(res.RuntimeDetail, "merged") {
		t.Fatalf("log preview fields wrong: %+v", res)
	}
	if res.Duration <= 0 || res.OutputTruncated {
		t.Fatalf("duration/truncated wrong: %+v", res)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.specs) != 1 || len(f.pods) != 0 || len(f.nps) != 0 {
		t.Fatalf("pods/NP not cleaned up: pods=%v nps=%v", f.pods, f.nps)
	}
	npCreateIdx, podCreateIdx := callIndex(f.calls, "CreateNP"), callIndex(f.calls, "CreatePod")
	if npCreateIdx < 0 || podCreateIdx < 0 || npCreateIdx > podCreateIdx {
		t.Fatalf("NP must be created before Pod: %v", f.calls)
	}
	if callIndex(f.calls, "DeletePod") < 0 || callIndex(f.calls, "DeleteNP") < 0 {
		t.Fatalf("cleanup calls missing: %v", f.calls)
	}

	var pod *k8sclient.Pod
	for _, p := range f.specs {
		pod = p
	}
	podName := pod.Metadata.Name
	if !strings.HasPrefix(podName, "cg-pod-") || len(podName) > 63 {
		t.Fatalf("bad pod name %q", podName)
	}
	labels := pod.Metadata.Labels
	if labels[labelSandbox] != "true" || labels[labelDriver] != "k8s-pod" || labels[labelLease] == "" || labels[labelPodID] != podName {
		t.Fatalf("pod labels wrong: %v", labels)
	}
	ps := pod.Spec
	if ps.RestartPolicy != "Never" || ps.AutomountServiceAccountToken == nil || *ps.AutomountServiceAccountToken {
		t.Fatalf("restartPolicy / automountSA wrong: %+v", ps)
	}
	if ps.ActiveDeadlineSeconds == nil || *ps.ActiveDeadlineSeconds < 65 || ps.TerminationGracePeriodSeconds == nil || *ps.TerminationGracePeriodSeconds != 5 {
		t.Fatalf("deadline/grace ptr wrong: %+v", ps)
	}
	if ps.SecurityContext == nil || ps.SecurityContext.SeccompProfile == nil || ps.SecurityContext.SeccompProfile.Type != "RuntimeDefault" {
		t.Fatalf("pod seccomp wrong: %+v", ps.SecurityContext)
	}
	if ps.ServiceAccountName != "sbx-sa" || ps.RuntimeClassName == nil || *ps.RuntimeClassName != "gvisor" || ps.NodeSelector["pool"] != "sbx" {
		t.Fatalf("optional pod fields not propagated: %+v", ps)
	}
	if len(ps.Containers) != 1 {
		t.Fatalf("expected 1 container, got %d", len(ps.Containers))
	}
	c := ps.Containers[0]
	if c.Name != "sbx" || c.Image != "python:3.12-slim" || !reflect.DeepEqual(c.Command, args) {
		t.Fatalf("container name/image/argv wrong: %+v", c)
	}
	if c.WorkingDir == "/home/victor/host/project" || c.WorkingDir == "" || !strings.HasPrefix(c.WorkingDir, "/workspace") {
		t.Fatalf("host Cwd leaked into workingDir: %q", c.WorkingDir)
	}
	if c.SecurityContext == nil || c.SecurityContext.AllowPrivilegeEscalation == nil || *c.SecurityContext.AllowPrivilegeEscalation {
		t.Fatalf("allowPrivilegeEscalation must be false")
	}
	if c.SecurityContext.RunAsNonRoot != nil && *c.SecurityContext.RunAsNonRoot {
		t.Fatal("must not force RunAsNonRoot=true")
	}
	if !reflect.DeepEqual(c.SecurityContext.Capabilities.Drop, []string{"ALL"}) {
		t.Fatalf("capabilities drop ALL required: %+v", c.SecurityContext.Capabilities)
	}
	if len(c.Resources.Limits) != 2 || len(c.Resources.Requests) != 2 {
		t.Fatalf("only cpu/memory allowed: %+v", c.Resources)
	}
	if c.Resources.Limits["memory"] != "512Mi" || c.Resources.Requests["memory"] != "512Mi" || c.Resources.Limits["cpu"] != "2000m" {
		t.Fatalf("resource quantities wrong: %+v", c.Resources)
	}
	if len(ps.Volumes) != 1 || ps.Volumes[0].PersistentVolumeClaim == nil || ps.Volumes[0].PersistentVolumeClaim.ClaimName != "ws-pvc" {
		t.Fatalf("PVC volume wrong: %+v", ps.Volumes)
	}
	if len(c.VolumeMounts) != 1 || c.VolumeMounts[0].SubPath != "team/run" {
		t.Fatalf("PVC subPath mount wrong: %+v", c.VolumeMounts)
	}

	if len(f.npSpecs) != 1 {
		t.Fatalf("expected 1 NP spec, got %d", len(f.npSpecs))
	}
	for _, np := range f.npSpecs {
		if np.Metadata.Name != "np-"+podName {
			t.Fatalf("np name = %s, want np-%s", np.Metadata.Name, podName)
		}
		if !reflect.DeepEqual(np.Spec.PodSelector.MatchLabels, map[string]string{labelPodID: podName}) {
			t.Fatalf("NP selector must be exact single pod label: %+v", np.Spec.PodSelector.MatchLabels)
		}
		if len(np.Spec.PolicyTypes) != 2 || len(np.Spec.Ingress) != 0 || len(np.Spec.Egress) != 0 {
			t.Fatalf("NP deny-all spec wrong: %+v", np.Spec)
		}
	}
}

func TestEffectiveNetworkModesAndWhitelist(t *testing.T) {
	// NetworkDisabled=false in cfg, spec.NetworkMode=none -> NP created.
	f := newFakePodAPI("sbx-ns")
	f.onGet = func(n int, p *k8sclient.Pod) { setContainerTerminated(p, 0, "Completed", time.Now()) }
	d, _ := NewDriver(Config{Client: f, NetworkDisabled: false, PollInterval: 10 * time.Millisecond})
	inst, _ := d.Acquire(context.Background(), sandbox.DriverAcquireSpec{})
	if _, err := inst.Exec(context.Background(), sandbox.CommandSpec{Args: []string{"true"}, NetworkMode: sandbox.NetworkDisabled}); err != nil {
		t.Fatal(err)
	}
	if f.createNPCnt != 1 || f.createPodCnt != 1 {
		t.Fatalf("explicit NetworkDisabled should create NP: np=%d pod=%d", f.createNPCnt, f.createPodCnt)
	}

	// cfg NetworkDisabled=true + explicit NetworkAllowed -> NO NP.
	f2 := newFakePodAPI("sbx-ns")
	f2.onGet = func(n int, p *k8sclient.Pod) { setContainerTerminated(p, 0, "Completed", time.Now()) }
	d2, _ := NewDriver(Config{Client: f2, NetworkDisabled: true, Image: "golang:1.24", Images: []string{"golang:1.24"}, PollInterval: 10 * time.Millisecond})
	inst2, _ := d2.Acquire(context.Background(), sandbox.DriverAcquireSpec{})
	if _, err := inst2.Exec(context.Background(), sandbox.CommandSpec{Args: []string{"true"}, NetworkMode: sandbox.NetworkAllowed}); err != nil {
		t.Fatal(err)
	}
	if f2.createNPCnt != 0 || f2.createPodCnt != 1 {
		t.Fatalf("explicit NetworkAllowed should skip NP: np=%d pod=%d", f2.createNPCnt, f2.createPodCnt)
	}

	// Non-whitelisted image rejected BEFORE CreatePod.
	res, err := inst2.Exec(context.Background(), sandbox.CommandSpec{Args: []string{"true"}, Image: "evil:latest"})
	if err == nil || res.FailureKind != sandbox.FailureAdmissionDenied && res.FailureKind != sandbox.FailureSetup {
		t.Fatalf("non-whitelisted image should fail setup/admission: %+v %v", res, err)
	}
	// Empty args rejected without CreatePod.
	res, err = inst2.Exec(context.Background(), sandbox.CommandSpec{Args: nil})
	if err == nil || res.FailureKind != sandbox.FailureSetup {
		t.Fatalf("empty args should fail setup: %+v %v", res, err)
	}
	if f2.createPodCnt != 1 {
		t.Fatalf("CreatePod called for rejected requests: total=%d want=1", f2.createPodCnt)
	}
}
