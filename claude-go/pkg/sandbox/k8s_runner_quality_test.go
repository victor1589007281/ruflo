package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/metrics"
	"github.com/anthropic/claude-go/pkg/sandbox/k8sclient"
)

// fakeK8SHTTP 是 httptest 内存 K8s REST 假服务端：绝不连任何真实集群。
type fakeK8SHTTP struct {
	mu           sync.Mutex
	mode         string // exit42 | exit0 | hang | oom
	failNPCreate bool
	logBody      string

	jobs map[string]*k8sclient.Job
	pods map[string]*k8sclient.Pod
	nps  map[string]*k8sclient.NetworkPolicy

	capturedJobs []*k8sclient.Job
	capturedNP   []*k8sclient.NetworkPolicy
	seq          []string

	reqs         int
	versionCalls int
	jobCreates   int
	jobDeletes   int
	npDeletes    int
	logCalls     int
	jobGets      map[string]int
}

func newFakeK8SHTTP(mode string) *fakeK8SHTTP {
	return &fakeK8SHTTP{
		mode:    mode,
		logBody: "stdout line\nstderr line\n",
		jobs:    make(map[string]*k8sclient.Job),
		pods:    make(map[string]*k8sclient.Pod),
		nps:     make(map[string]*k8sclient.NetworkPolicy),
		jobGets: make(map[string]int),
	}
}

func (f *fakeK8SHTTP) counts() (reqs, ver, jobs, jcreates, nps int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reqs, f.versionCalls, len(f.jobs), f.jobCreates, len(f.nps)
}

func (f *fakeK8SHTTP) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.reqs++
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		writeJSON := func(code int, v any) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(code)
			_ = json.NewEncoder(w).Encode(v)
		}
		ns := ""
		if len(parts) >= 5 && (parts[0] == "api" || parts[0] == "apis") {
			if parts[0] == "api" && parts[2] == "namespaces" {
				ns = parts[3]
			} else if parts[0] == "apis" && parts[3] == "namespaces" {
				ns = parts[4]
			}
		}
		_ = ns

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/version":
			f.versionCalls++
			writeJSON(200, map[string]string{"gitVersion": "v1.31.0-fake", "gitCommit": "deadbeef"})
			return
		case r.Method == http.MethodPost && r.URL.Path == "/apis/authorization.k8s.io/v1/selfsubjectaccessreviews":
			writeJSON(201, map[string]any{
				"apiVersion": "authorization.k8s.io/v1", "kind": "SelfSubjectAccessReview",
				"status": map[string]any{"allowed": true, "reason": "fake allow"},
			})
			return
		case strings.Contains(r.URL.Path, "/networkpolicies"):
			f.handleNP(w, r, parts, writeJSON)
			return
		case strings.Contains(r.URL.Path, "/jobs"):
			f.handleJob(w, r, parts, writeJSON)
			return
		case strings.HasPrefix(r.URL.Path, "/api/v1/namespaces/") && len(parts) >= 5 && parts[4] == "pods":
			f.handlePod(w, r, parts, writeJSON)
			return
		}
		writeJSON(404, map[string]any{"kind": "Status", "reason": "NotFound", "code": 404, "message": "no route " + r.URL.Path})
	})
}

func (f *fakeK8SHTTP) handleNP(w http.ResponseWriter, r *http.Request, parts []string, writeJSON func(int, any)) {
	if r.Method == http.MethodPost && len(parts) == 6 {
		f.seq = append(f.seq, "CreateNP")
		if f.failNPCreate {
			writeJSON(403, map[string]any{
				"kind": "Status", "apiVersion": "v1", "status": "Failure",
				"reason": "Forbidden", "code": 403,
				"message": "networkpolicies.networking.k8s.io is forbidden: User cannot create resource",
			})
			return
		}
		var np k8sclient.NetworkPolicy
		if err := json.NewDecoder(r.Body).Decode(&np); err != nil {
			writeJSON(400, map[string]any{"reason": "BadRequest", "code": 400, "message": err.Error()})
			return
		}
		f.nps[np.Metadata.Name] = &np
		f.capturedNP = append(f.capturedNP, &np)
		writeJSON(201, np)
		return
	}
	if r.Method == http.MethodDelete && len(parts) == 7 {
		f.seq = append(f.seq, "DeleteNP")
		f.npDeletes++
		delete(f.nps, parts[6])
		writeJSON(200, map[string]string{"status": "ok"})
		return
	}
	writeJSON(200, map[string]any{"metadata": map[string]any{}, "items": []any{}})
}

func (f *fakeK8SHTTP) handleJob(w http.ResponseWriter, r *http.Request, parts []string, writeJSON func(int, any)) {
	switch {
	case r.Method == http.MethodPost && len(parts) == 6:
		f.seq = append(f.seq, "CreateJob")
		f.jobCreates++
		var j k8sclient.Job
		if err := json.NewDecoder(r.Body).Decode(&j); err != nil {
			writeJSON(400, map[string]any{"reason": "BadRequest", "code": 400, "message": err.Error()})
			return
		}
		now := time.Now()
		j.Metadata.CreationTimestamp = now
		st := now
		j.Status.StartTime = &st
		j.Status.Active = 1
		f.jobs[j.Metadata.Name] = &j
		cp := j
		f.capturedJobs = append(f.capturedJobs, &cp)

		podLabels := map[string]string{"job-name": j.Metadata.Name}
		for k, v := range j.Spec.Template.Metadata.Labels {
			podLabels[k] = v
		}
		pod := &k8sclient.Pod{
			APIVersion: "v1", Kind: "Pod",
			Metadata: k8sclient.ObjectMeta{Name: "pod-" + j.Metadata.Name, Namespace: j.Metadata.Namespace, Labels: podLabels, CreationTimestamp: now},
		}
		switch f.mode {
		case "hang":
			pod.Status.Phase = "Running"
			pod.Status.ContainerStatuses = []k8sclient.ContainerStatus{{
				Name: "runner", Ready: true, State: k8sclient.ContainerState{Running: &k8sclient.RunningState{StartedAt: now}},
			}}
		default:
			setK8SJobPodTerminated(pod, f.mode, now)
		}
		f.pods[pod.Metadata.Name] = pod
		writeJSON(201, j)
		return
	case r.Method == http.MethodGet && len(parts) == 7:
		name := parts[6]
		j, ok := f.jobs[name]
		if !ok {
			writeJSON(404, map[string]any{"kind": "Status", "reason": "NotFound", "code": 404, "message": "job not found"})
			return
		}
		f.jobGets[name]++
		if f.mode != "hang" && f.jobGets[name] >= 2 {
			jj := *j
			if f.mode == "exit0" {
				jj.Status.Conditions = []k8sclient.JobCondition{{Type: "Complete", Status: "True"}}
				jj.Status.Succeeded = 1
			} else {
				jj.Status.Conditions = []k8sclient.JobCondition{{Type: "Failed", Status: "True", Reason: "BackoffLimitExceeded", Message: "job failed"}}
				jj.Status.Failed = 1
			}
			f.jobs[name] = &jj
			writeJSON(200, jj)
			return
		}
		writeJSON(200, j)
		return
	case r.Method == http.MethodDelete && len(parts) == 7:
		name := parts[6]
		f.seq = append(f.seq, "DeleteJob")
		f.jobDeletes++
		delete(f.jobs, name)
		for pname, p := range f.pods {
			if p.Metadata.Labels["job-name"] == name {
				delete(f.pods, pname)
			}
		}
		writeJSON(200, map[string]string{"kind": "Job", "status": "ok"})
		return
	case r.Method == http.MethodGet && len(parts) == 6:
		items := make([]k8sclient.Job, 0, len(f.jobs))
		for _, j := range f.jobs {
			items = append(items, *j)
		}
		writeJSON(200, k8sclient.JobList{Metadata: k8sclient.ListMeta{}, Items: items})
		return
	}
	writeJSON(405, map[string]any{"reason": "MethodNotAllowed", "code": 405, "message": "bad job method"})
}

func setK8SJobPodTerminated(pod *k8sclient.Pod, mode string, now time.Time) {
	exitCode := int32(0)
	reason := "Completed"
	phase := "Succeeded"
	if mode == "exit42" {
		exitCode, reason, phase = 42, "Error", "Failed"
	} else if mode == "oom" {
		exitCode, reason, phase = 137, "OOMKilled", "Failed"
	}
	pod.Status.Phase = phase
	pod.Status.ContainerStatuses = []k8sclient.ContainerStatus{{
		Name: "runner",
		State: k8sclient.ContainerState{Terminated: &k8sclient.TerminatedState{
			ExitCode: exitCode, Reason: reason, StartedAt: now.Add(-time.Second), FinishedAt: now,
		}},
	}}
}

func (f *fakeK8SHTTP) handlePod(w http.ResponseWriter, r *http.Request, parts []string, writeJSON func(int, any)) {
	if r.Method == http.MethodGet && len(parts) == 7 && parts[6] == "log" {
		f.logCalls++
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(200)
		_, _ = w.Write([]byte(f.logBody))
		return
	}
	if r.Method == http.MethodGet && len(parts) == 5 {
		sel := r.URL.Query().Get("labelSelector")
		var jobName string
		for _, term := range strings.Split(sel, ",") {
			if k, v, ok := strings.Cut(term, "="); ok && strings.TrimSpace(k) == "job-name" {
				jobName = strings.TrimSpace(v)
			}
		}
		items := []k8sclient.Pod{}
		for _, p := range f.pods {
			if jobName == "" || p.Metadata.Labels["job-name"] == jobName {
				items = append(items, *p)
			}
		}
		writeJSON(200, k8sclient.PodList{Metadata: k8sclient.ListMeta{}, Items: items})
		return
	}
	writeJSON(404, map[string]any{"reason": "NotFound", "code": 404})
}

func setupLegacyK8STest(t *testing.T, mode string) (*fakeK8SHTTP, *httptest.Server) {
	t.Helper()
	f := newFakeK8SHTTP(mode)
	srv := httptest.NewServer(f.Handler())
	t.Cleanup(srv.Close)

	// 空 PATH：任何尝试调用外部 CLI/子进程的行为都会立即失败，证明实现是纯 HTTP。
	t.Setenv("PATH", t.TempDir())
	kc := fmt.Sprintf(`apiVersion: v1
kind: Config
current-context: test
clusters:
  - name: test
    cluster:
      server: %s
      insecure-skip-tls-verify: true
contexts:
  - name: test
    context:
      cluster: test
      user: test
users:
  - name: test
    user:
      token: unit-test-fake-token
`, srv.URL)
	kcPath := filepath.Join(t.TempDir(), "kubeconfig.yaml")
	if err := os.WriteFile(kcPath, []byte(kc), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KUBECONFIG", kcPath)

	t.Cleanup(ResetConfigForTest)
	on := true
	sandboxCfg := Config{
		StateDir: t.TempDir(),
		K8S: K8SConfig{
			Enabled:   &on,
			Namespace: "cg-test",
			Image:     "golang:1.24",
			// 故意不设置 WorkspacePVC：必须支持 emptyDir 而非硬要求 PVC。
		},
	}
	Configure(sandboxCfg)
	return f, srv
}

func TestK8SRunnerZeroValueAndProbeTTL(t *testing.T) {
	f, _ := setupLegacyK8STest(t, "exit0")
	var r *K8SRunner = &K8SRunner{}
	var _ Runner = r
	if r.Name() != "k8s" {
		t.Fatalf("Name() = %q, want k8s", r.Name())
	}
	ctx := context.Background()
	p1 := r.Probe(ctx)
	if !p1.OK || !p1.CanMemory || !p1.CanCPU || p1.CanPids || p1.Runtime != "k8s" {
		t.Fatalf("unexpected probe1: %+v", p1)
	}
	_, ver1, _, _, _ := f.counts()
	reqs1, _, _, _, _ := f.counts()
	p2 := r.Probe(ctx)
	_, ver2, _, _, _ := f.counts()
	reqs2, _, _, _, _ := f.counts()
	if !p2.OK || ver1 != 1 || ver2 != 1 || reqs2 != reqs1 {
		t.Fatalf("Probe TTL cache failed: ver1=%d ver2=%d reqs1=%d reqs2=%d", ver1, ver2, reqs1, reqs2)
	}
	if p2.Latency != p1.Latency {
		t.Fatalf("cached Probe must keep measured Latency: %v vs %v", p2.Latency, p1.Latency)
	}
}

func TestK8SRunnerRunRealExitCodeSpecAndCleanup(t *testing.T) {
	f, _ := setupLegacyK8STest(t, "exit42")
	r := &K8SRunner{}
	ctx := context.Background()
	res, err := r.Run(ctx, CommandSpec{
		ID:   "qtest_42",
		Args: []string{"/bin/sh", "-c", "exit 42"},
		// 非宿主机路径的显式容器内绝对路径应原样映射进 Job workingDir。
		Cwd: "/app/work",
		Env: map[string]string{"MY_ENV": "42"},
		Limits: ResourceLimits{
			Timeout: 10 * time.Second, MemoryMaxMB: 512, CPUQuotaPercent: 200,
			OutputMaxBytes: 1 << 20, PreviewMaxBytes: 64 << 10, LogMaxBytes: 1 << 20,
		},
	})
	if err == nil || res == nil || res.Err == nil {
		t.Fatalf("exit 42 must return non-nil error: res=%+v err=%v", res, err)
	}
	if res.ExitCode != 42 || res.FailureKind != FailureProcessFailed {
		t.Fatalf("expected real ExitCode=42 and process_failed, got %+v", res)
	}
	if res.Runtime != "k8s" || res.AcquirePath != AcquireLegacy || res.SetupDuration != 0 {
		t.Fatalf("legacy result metadata wrong: %+v", res)
	}
	if !strings.Contains(res.CombinedPreview, "stdout line") || res.StdoutPreview == "" || res.StderrPreview != "" {
		t.Fatalf("bounded merged logs previews wrong: %+v", res)
	}

	_, _, jobsLeft, _, npsLeft := f.counts()
	if jobsLeft != 0 || npsLeft != 0 {
		t.Fatalf("leaked Job or NetworkPolicy after Run: jobs=%d nps=%d", jobsLeft, npsLeft)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.capturedJobs) != 1 {
		t.Fatalf("expected 1 job created, got %d", len(f.capturedJobs))
	}
	npIdx, jobIdx := indexStr(f.seq, "CreateNP"), indexStr(f.seq, "CreateJob")
	if npIdx < 0 || jobIdx < 0 || npIdx > jobIdx || indexStr(f.seq, "DeleteJob") < 0 || indexStr(f.seq, "DeleteNP") < 0 {
		t.Fatalf("NP/Job lifecycle sequence wrong: %v", f.seq)
	}

	j := f.capturedJobs[0]
	if !strings.HasPrefix(j.Metadata.Name, "cg-job-") || j.Metadata.Namespace != "cg-test" {
		t.Fatalf("job name/ns wrong: %+v", j.Metadata)
	}
	if j.Metadata.Labels["claude-go.sandbox"] != "true" || j.Metadata.Labels["claude-go.sandbox-driver"] != "legacy-k8s" {
		t.Fatalf("job labels wrong: %v", j.Metadata.Labels)
	}
	js := j.Spec
	if js.BackoffLimit == nil || *js.BackoffLimit != 0 || js.TTLSecondsAfterFinished == nil || *js.TTLSecondsAfterFinished != 3600 {
		t.Fatalf("backoff/ttl wrong: %+v", js)
	}
	if js.ActiveDeadlineSeconds == nil || *js.ActiveDeadlineSeconds != 70 {
		t.Fatalf("activeDeadlineSeconds want 70 got %+v", js.ActiveDeadlineSeconds)
	}
	ps := js.Template.Spec
	if ps.RestartPolicy != "Never" || ps.AutomountServiceAccountToken == nil || *ps.AutomountServiceAccountToken {
		t.Fatalf("restart/automount wrong: %+v", ps)
	}
	if ps.SecurityContext == nil || ps.SecurityContext.SeccompProfile == nil || ps.SecurityContext.SeccompProfile.Type != "RuntimeDefault" {
		t.Fatalf("seccomp missing: %+v", ps.SecurityContext)
	}
	if len(ps.Volumes) != 1 || ps.Volumes[0].EmptyDir == nil || ps.Volumes[0].PersistentVolumeClaim != nil {
		t.Fatalf("expected emptyDir volume without PVC: %+v", ps.Volumes)
	}
	c := ps.Containers[0]
	if c.WorkingDir != "/app/work" || len(c.Command) != 3 || c.Command[0] != "/bin/sh" {
		t.Fatalf("command/cwd wrong: cmd=%v cwd=%s", c.Command, c.WorkingDir)
	}
	foundEnv := false
	for _, e := range c.Env {
		if e.Name == "MY_ENV" && e.Value == "42" {
			foundEnv = true
		}
	}
	if !foundEnv {
		t.Fatalf("spec.Env not mapped: %+v", c.Env)
	}
	if c.SecurityContext == nil || c.SecurityContext.AllowPrivilegeEscalation == nil || *c.SecurityContext.AllowPrivilegeEscalation {
		t.Fatal("allowPrivilegeEscalation must be false")
	}
	if len(c.SecurityContext.Capabilities.Drop) != 1 || c.SecurityContext.Capabilities.Drop[0] != "ALL" {
		t.Fatalf("must drop ALL caps: %+v", c.SecurityContext.Capabilities)
	}
	if len(c.Resources.Limits) != 2 || c.Resources.Limits["memory"] != "512Mi" || c.Resources.Limits["cpu"] != "2000m" {
		t.Fatalf("resources must only declare cpu/memory: %+v", c.Resources)
	}
	np := f.capturedNP[0]
	if np.Spec.PodSelector.MatchLabels["claude-go.sandbox-job"] != j.Metadata.Name {
		t.Fatalf("NP selector must target only this job: %+v", np.Spec.PodSelector)
	}

	// 指标校验：MSandboxSetupMs 自报一次且标签正确；K8SRunner.Run 本身不重复写 sandbox_run_count。
	raw, rerr := os.ReadFile(filepath.Join(CurrentConfig().StateDir, "metrics", "sandbox.jsonl"))
	if rerr != nil {
		t.Fatalf("read metrics jsonl: %v", rerr)
	}
	foundSetup := false
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var e struct {
			Name   string            `json:"name"`
			Labels map[string]string `json:"labels"`
		}
		if json.Unmarshal([]byte(line), &e) != nil {
			continue
		}
		if e.Name == metrics.MSandboxSetupMs && e.Labels["runtime"] == "k8s" {
			if e.Labels["driver"] != "legacy-k8s" || e.Labels["acquire_path"] != "legacy" {
				t.Fatalf("setup_ms labels wrong: %+v", e.Labels)
			}
			foundSetup = true
		}
		if e.Name == metrics.MSandboxRunCount {
			t.Fatalf("K8SRunner.Run must not emit sandbox_run_count directly")
		}
	}
	if !foundSetup {
		t.Fatal("MSandboxSetupMs not emitted")
	}
}

func TestK8SRunnerWorkingDirHostMappingAndExplicitNetworkAllowed(t *testing.T) {
	f, _ := setupLegacyK8STest(t, "exit0")
	// 显式允许网络：不应创建 NP。
	allowed := false
	Configure(Config{
		NetworkDisabled: &allowed,
		K8S:             K8SConfig{Enabled: CurrentConfig().K8S.Enabled, Namespace: "cg-test", Image: "golang:1.24"},
	})
	hostDir := t.TempDir() // /tmp/... 宿主机临时目录
	r := &K8SRunner{}
	res, err := r.Run(context.Background(), CommandSpec{
		Args:  []string{"go", "version"},
		Cwd:   hostDir,
		Image: "golang:1.24",
	})
	if err != nil || res.ExitCode != 0 || res.FailureKind != FailureNone || res.Err != nil {
		t.Fatalf("expected exit 0 success, got res=%+v err=%v", res, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.createNPCountLocked() != 0 {
		t.Fatal("NetworkAllowed must not create NetworkPolicy")
	}
	if len(f.capturedJobs) != 1 {
		t.Fatalf("expected 1 job, got %d", len(f.capturedJobs))
	}
	cwd := f.capturedJobs[0].Spec.Template.Spec.Containers[0].WorkingDir
	if cwd != "/workspace" || strings.Contains(cwd, hostDir) {
		t.Fatalf("host Cwd not mapped safely to /workspace: %s (hostDir=%s)", cwd, hostDir)
	}
	if f.capturedJobs[0].Spec.Template.Spec.Containers[0].Image != "golang:1.24" {
		t.Fatalf("image fallback wrong: %s", f.capturedJobs[0].Spec.Template.Spec.Containers[0].Image)
	}
}

func (f *fakeK8SHTTP) createNPCountLocked() int {
	n := 0
	for _, s := range f.seq {
		if s == "CreateNP" {
			n++
		}
	}
	return n
}

func TestK8SRunnerTimeoutAndNPCreateFailure(t *testing.T) {
	f, _ := setupLegacyK8STest(t, "hang")
	r := &K8SRunner{}
	start := time.Now()
	res, err := r.Run(context.Background(), CommandSpec{
		Args:   []string{"sleep", "60"},
		Limits: ResourceLimits{Timeout: 400 * time.Millisecond},
	})
	wall := time.Since(start)
	if err == nil || res.FailureKind != FailureTimeout || res.Err == nil {
		t.Fatalf("expected FailureTimeout with non-nil Err: res=%+v err=%v", res, err)
	}
	if res.ExitCode != -1 {
		t.Fatalf("ExitCode must be -1 when container exit unknown on timeout, got %d", res.ExitCode)
	}
	if wall > 5*time.Second {
		t.Fatalf("timeout run took too long: %v", wall)
	}
	_, _, jobsLeft, _, npsLeft := f.counts()
	if jobsLeft != 0 || npsLeft != 0 {
		t.Fatalf("timeout leaked Job or NP: jobs=%d nps=%d", jobsLeft, npsLeft)
	}

	// NP 创建 403 Forbidden -> FailureSetup 且绝不创建 Job。
	f2, _ := setupLegacyK8STest(t, "exit0")
	f2.failNPCreate = true
	r2 := &K8SRunner{}
	res2, err2 := r2.Run(context.Background(), CommandSpec{
		Args:   []string{"echo", "hi"},
		Limits: ResourceLimits{Timeout: 5 * time.Second},
	})
	if err2 == nil || res2.FailureKind != FailureSetup {
		t.Fatalf("NP create failure must return FailureSetup: res=%+v err=%v", res2, err2)
	}
	_, _, _, jcreates2, npsLeft2 := f2.counts()
	if jcreates2 != 0 || npsLeft2 != 0 {
		t.Fatalf("Job must not be created when NP fails: jobCreates=%d npsLeft=%d", jcreates2, npsLeft2)
	}
	if errors.Is(err2, context.DeadlineExceeded) {
		t.Fatalf("NP failure should not be timeout: %v", err2)
	}
}

func indexStr(s []string, want string) int {
	for i, v := range s {
		if v == want {
			return i
		}
	}
	return -1
}
