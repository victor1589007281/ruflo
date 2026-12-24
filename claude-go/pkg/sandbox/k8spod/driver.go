// Package k8spod implements the "k8s-pod" sandbox Driver: each Instance.Exec runs in a
// fresh, single-use Kubernetes Pod (no shell wrapping, no kubectl subprocesses, no SA token mount).
package k8spod

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/metrics"
	"github.com/anthropic/claude-go/pkg/sandbox"
	"github.com/anthropic/claude-go/pkg/sandbox/k8sclient"
)

const (
	driverName    = "k8s-pod"
	containerName = "sbx"
	labelSandbox  = "claude-go.sandbox"
	labelDriver   = "claude-go.sandbox-driver"
	labelLease    = "claude-go.sandbox-lease"
	labelPodID    = "claude-go.sandbox-id"
	labelInstID   = "claude-go.sandbox-instance"
)

// PodAPI is the narrow Kubernetes API surface required by the k8s-pod driver.
// *k8sclient.Client satisfies it directly; tests provide in-memory fakes.
type PodAPI interface {
	Namespace() string
	GetPod(ctx context.Context, ns, name string) (*k8sclient.Pod, error)
	CreatePod(ctx context.Context, ns string, pod *k8sclient.Pod) (*k8sclient.Pod, error)
	DeletePod(ctx context.Context, ns, name string, graceSeconds *int64) error
	ListPods(ctx context.Context, ns, labelSelector string, limit int64) (*k8sclient.PodList, error)
	PodLog(ctx context.Context, ns, podName, containerName string, tailLines *int64) (string, error)
	SelfSubjectAccess(ctx context.Context, verb, group, resource, subresource, namespace string) (bool, string, error)
	CreateNetworkPolicy(ctx context.Context, ns string, np *k8sclient.NetworkPolicy) (*k8sclient.NetworkPolicy, error)
	DeleteNetworkPolicy(ctx context.Context, ns, name string) error
	ListPodEvents(ctx context.Context, ns, podName string) ([]k8sclient.Event, error)
}

// Config configures a k8s-pod Driver.
type Config struct {
	Client             PodAPI
	Namespace          string // empty falls back to Client.Namespace()
	ServiceAccount     string
	Image              string
	Images             []string // allowed tool image whitelist (empty means no extra restriction beyond cfg.Image)
	RuntimeClass       string
	PVCName            string // optional workspace PVC
	PVCSubPath         string
	WorkspaceMountPath string        // default /workspace
	DefaultTimeout     time.Duration // default 30s
	OutputMaxBytes     int64         // default 4MiB
	PreviewMaxBytes    int           // default 192KiB
	LogMaxBytes        int64         // default 16MiB
	NetworkDisabled    bool          // default network-deny setting combined via sandbox.EffectiveNetworkDisabled
	NodeSelector       map[string]string

	// StartupGrace bounds Pod scheduling + image pull + container start (not charged to command timeout).
	// Default 90s.
	StartupGrace time.Duration
	// PollInterval is the GetPod polling interval. Default 50ms.
	PollInterval time.Duration
}

// Driver implements sandbox.Driver for one-shot k8s Pods.
type Driver struct {
	cfg       Config
	namespace string

	instances sync.Map // map[string]*trackedState (instanceID -> tracked state)

	eventsMu  sync.Mutex
	eventsOff bool // set when ListPodEvents reports Forbidden (RBAC); avoids repeated failing calls
}

// trackedState is the single source of truth for an instance handle's lease and active pods.
type trackedState struct {
	mu         sync.Mutex
	instanceID string
	lease      sandbox.Lease
	acq        sandbox.DriverAcquireSpec
	createdAt  time.Time
	lastUsedAt time.Time
	phase      string
	lastPod    string
	lastDetail string
	released   bool
	active     map[string]string // active podName -> npName ("" when no NetworkPolicy was created)
}

type instance struct {
	d  *Driver
	st *trackedState
}

var (
	_ sandbox.Driver                               = (*Driver)(nil)
	_ sandbox.Instance                             = (*instance)(nil)
	_ interface{ Status() sandbox.InstanceStatus } = (*instance)(nil)
	_ PodAPI                                       = (*k8sclient.Client)(nil)
)

// NewDriver constructs a k8s-pod Driver. Client must be non-nil.
func NewDriver(cfg Config) (*Driver, error) {
	if cfg.Client == nil {
		return nil, errors.New("k8s-pod: Client is required")
	}
	if cfg.Namespace == "" {
		cfg.Namespace = cfg.Client.Namespace()
	}
	if cfg.Namespace == "" {
		cfg.Namespace = "default"
	}
	if cfg.WorkspaceMountPath == "" {
		cfg.WorkspaceMountPath = "/workspace"
	}
	if cfg.DefaultTimeout <= 0 {
		cfg.DefaultTimeout = 30 * time.Second
	}
	if cfg.OutputMaxBytes <= 0 {
		cfg.OutputMaxBytes = 4 * 1024 * 1024
	}
	if cfg.PreviewMaxBytes <= 0 {
		cfg.PreviewMaxBytes = 192 * 1024
	}
	if cfg.LogMaxBytes <= 0 {
		cfg.LogMaxBytes = 16 * 1024 * 1024
	}
	if cfg.StartupGrace <= 0 {
		cfg.StartupGrace = 90 * time.Second
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = 50 * time.Millisecond
	}
	cfg.Images = append([]string(nil), cfg.Images...)
	if cfg.NodeSelector != nil {
		cp := make(map[string]string, len(cfg.NodeSelector))
		for k, v := range cfg.NodeSelector {
			cp[k] = v
		}
		cfg.NodeSelector = cp
	}
	return &Driver{cfg: cfg, namespace: cfg.Namespace}, nil
}

// Name returns the driver name "k8s-pod".
func (d *Driver) Name() string { return driverName }

// Capabilities honestly declares what a plain one-shot Pod provides.
func (d *Driver) Capabilities(ctx context.Context) sandbox.Capabilities {
	wsModes := []string{"emptyDir", "none"}
	if d.cfg.PVCName != "" {
		wsModes = append(wsModes, "pvc")
	}
	caps := sandbox.Capabilities{
		IsolationClass:         sandbox.IsolationContainer,
		ExecTransport:          "k8s-container-command",
		SessionReuse:           false,
		CleanInstancePool:      false,
		PooledShells:           false,
		WorkspaceModes:         wsModes,
		NetworkModes:           []string{"inherit", "none"},
		K8SNetworkIsolatedPods: true,
		FileAPI:                false,
		CanMemory:              true,
		CanCPU:                 true,
		CanPids:                false, // plain Pods do not promise PID-count limits here
	}
	if d.cfg.RuntimeClass != "" {
		caps.RuntimeClasses = []string{d.cfg.RuntimeClass}
	}
	return caps
}

// Probe checks Kubernetes API authorization via SelfSubjectAccessReview only (read-only, never creates Pods).
func (d *Driver) Probe(ctx context.Context) sandbox.ProbeResult {
	start := time.Now()
	res := sandbox.ProbeResult{
		Runtime:   driverName,
		CanMemory: true,
		CanCPU:    true,
		CanPids:   false,
	}
	if d == nil || d.cfg.Client == nil {
		res.Detail = "k8s-pod client is nil"
		res.Latency = time.Since(start)
		return res
	}
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	checks := []struct {
		verb, group, resource string
	}{
		{"create", "", "pods"},
		{"get", "", "pods"},
		{"delete", "", "pods"},
		{"create", "networking.k8s.io", "networkpolicies"},
	}
	okAll := true
	details := make([]string, 0, len(checks))
	for _, c := range checks {
		if err := pctx.Err(); err != nil {
			okAll = false
			details = append(details, "context ended before remaining RBAC checks: "+err.Error())
			break
		}
		allowed, reason, err := d.cfg.Client.SelfSubjectAccess(pctx, c.verb, c.group, c.resource, "", d.namespace)
		name := c.verb + " " + c.resource
		if c.group != "" {
			name = c.verb + " " + c.group + "/" + c.resource
		}
		switch {
		case err != nil:
			// SSAR itself failed (RBAC forbids SSAR, local fake unsupported, etc.): permission is unknown/unavailable.
			okAll = false
			details = append(details, fmt.Sprintf("%s=unknown(SSAR error: %s)", name, truncateStr(err.Error(), 160)))
		case !allowed:
			okAll = false
			details = append(details, fmt.Sprintf("%s=denied(%s)", name, truncateStr(reason, 120)))
		default:
			details = append(details, name+"=allowed")
		}
	}
	res.OK = okAll
	res.Detail = "namespace=" + d.namespace + "; " + strings.Join(details, "; ")
	res.Latency = time.Since(start)
	return res
}

// Acquire returns a logical lease handle without pre-creating any Pod. Each Exec creates its own Pod.
func (d *Driver) Acquire(ctx context.Context, spec sandbox.DriverAcquireSpec) (sandbox.Instance, error) {
	if d == nil || d.cfg.Client == nil {
		return nil, errors.New("k8s-pod: client is nil")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	ttl := spec.LeaseTTL
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	id := "k8spod-" + randomHex(12)
	leaseID := "lease-" + randomHex(16)
	now := time.Now()
	lease := sandbox.Lease{
		ID:          leaseID,
		SandboxID:   id,
		Epoch:       1,
		ExpiresAt:   now.Add(ttl),
		TrustDomain: spec.TrustDomain,
		Driver:      driverName,
		SessionID:   spec.SessionID,
	}
	st := &trackedState{
		instanceID: id,
		lease:      lease,
		acq:        spec,
		createdAt:  now,
		lastUsedAt: now,
		phase:      "Active",
		active:     make(map[string]string),
	}
	d.instances.Store(id, st)
	d.pruneReleasedInstances()
	return &instance{d: d, st: st}, nil
}

// Inspect returns the latest known state of an instance handle tracked by this Driver.
func (d *Driver) Inspect(ctx context.Context, id string) (sandbox.InstanceStatus, error) {
	if d != nil {
		if v, ok := d.instances.Load(id); ok {
			return v.(*trackedState).statusSnapshot(), nil
		}
	}
	return sandbox.InstanceStatus{}, fmt.Errorf("%w: k8s-pod instance %s", sandbox.ErrInstanceNotFound, id)
}

// Destroy fences an instance handle and deletes its active/remaining sandbox Pods and NetworkPolicies.
// If id is not a tracked instance ID, it is treated as a candidate Pod name; only Pods carrying both
// claude-go.sandbox=true and claude-go.sandbox-driver=k8s-pod labels are ever deleted (never blind delete).
func (d *Driver) Destroy(ctx context.Context, id string, reason string) error {
	if d == nil || d.cfg.Client == nil {
		return errors.New("k8s-pod: client is nil")
	}
	cctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	var errs []error
	if v, ok := d.instances.Load(id); ok {
		st := v.(*trackedState)
		st.mu.Lock()
		st.released = true
		st.phase = "Retiring"
		pods := snapshotActivePodsLocked(st)
		st.active = make(map[string]string)
		st.mu.Unlock()
		for podName, npName := range pods {
			errs = append(errs, d.deletePodAndNP(cctx, podName, npName)...)
		}
		// Sweep by instance label in case a concurrent Exec was mid-create.
		sel := labelSandbox + "=true," + labelDriver + "=" + driverName + "," + labelInstID + "=" + labelValueSafe(id)
		errs = append(errs, d.sweepPodsBySelector(cctx, sel)...)
		d.instances.Delete(id)
	} else if id != "" {
		// Compatible path: caller passed a real Pod name or pod-id label value.
		if pod, err := d.cfg.Client.GetPod(cctx, d.namespace, id); err == nil && isOwnedPod(pod) {
			errs = append(errs, d.deletePodAndNP(cctx, pod.Metadata.Name, npNameFor(pod.Metadata.Name))...)
		}
		sel := labelSandbox + "=true," + labelDriver + "=" + driverName + "," + labelPodID + "=" + labelValueSafe(id)
		errs = append(errs, d.sweepPodsBySelector(cctx, sel)...)
	}
	return errors.Join(errs...)
}

func (d *Driver) sweepPodsBySelector(ctx context.Context, sel string) []error {
	pl, err := d.cfg.Client.ListPods(ctx, d.namespace, sel, 500)
	if err != nil {
		return []error{fmt.Errorf("list sandbox pods for destroy: %w", err)}
	}
	var errs []error
	if pl == nil {
		return nil
	}
	for i := range pl.Items {
		p := &pl.Items[i]
		// Defense in depth: never trust server-side selector alone for destructive cleanup.
		if !isOwnedPod(p) || !labelsMatchSelector(p.Metadata.Labels, sel) {
			continue
		}
		errs = append(errs, d.deletePodAndNP(ctx, p.Metadata.Name, npNameFor(p.Metadata.Name))...)
	}
	return errs
}

func (d *Driver) deletePodAndNP(ctx context.Context, podName, npName string) []error {
	var errs []error
	g := int64(5)
	if err := d.cfg.Client.DeletePod(ctx, d.namespace, podName, &g); err != nil && !isNotFound(err) {
		sandbox.RecordSandboxMetric(metrics.MSandboxCleanupFailedCount, 1, map[string]string{
			"runtime": driverName, "driver": driverName, "reason": "delete_failed",
		})
		errs = append(errs, fmt.Errorf("delete pod %s: %w", podName, err))
	}
	if npName != "" {
		if err := d.cfg.Client.DeleteNetworkPolicy(ctx, d.namespace, npName); err != nil && !isNotFound(err) {
			sandbox.RecordSandboxMetric(metrics.MSandboxCleanupFailedCount, 1, map[string]string{
				"runtime": driverName, "driver": driverName, "reason": "delete_failed",
			})
			errs = append(errs, fmt.Errorf("delete networkpolicy %s: %w", npName, err))
		}
	}
	return errs
}

func (d *Driver) pruneReleasedInstances() {
	count := 0
	d.instances.Range(func(_, _ any) bool { count++; return count <= 2048 })
	if count <= 2048 {
		return
	}
	cutoff := time.Now().Add(-30 * time.Minute)
	d.instances.Range(func(k, v any) bool {
		st := v.(*trackedState)
		st.mu.Lock()
		old := st.released && st.lastUsedAt.Before(cutoff)
		st.mu.Unlock()
		if old {
			d.instances.Delete(k)
		}
		return true
	})
}

func snapshotActivePodsLocked(st *trackedState) map[string]string {
	out := make(map[string]string, len(st.active))
	for k, v := range st.active {
		out[k] = v
	}
	return out
}

func (st *trackedState) statusSnapshot() sandbox.InstanceStatus {
	st.mu.Lock()
	defer st.mu.Unlock()
	containerField := containerName
	if st.lastPod != "" {
		containerField = st.lastPod
	}
	detail := st.lastDetail
	if st.lastPod != "" {
		detail = joinNonEmpty(detail, "pod="+st.lastPod+" container="+containerName)
	}
	return sandbox.InstanceStatus{
		ID:             st.instanceID,
		Driver:         driverName,
		Phase:          st.phase,
		Lease:          st.lease,
		AcquirePath:    sandbox.AcquireNewPod,
		TrustDomain:    st.lease.TrustDomain,
		IsolationClass: sandbox.IsolationContainer,
		CreatedAt:      st.createdAt,
		LastUsedAt:     st.lastUsedAt,
		ContainerName:  containerField,
		Detail:         detail,
	}
}

func (in *instance) ID() string                     { return in.st.instanceID }
func (in *instance) Lease() sandbox.Lease           { return in.st.lease }
func (in *instance) Status() sandbox.InstanceStatus { return in.st.statusSnapshot() }

// ReadFile is unsupported on k8s-pod (FileAPI=false).
func (in *instance) ReadFile(ctx context.Context, path string, w io.Writer) error {
	return fmt.Errorf("%w: k8s-pod does not provide a sandbox file API", sandbox.ErrCapabilityMissing)
}

// WriteFile is unsupported on k8s-pod (FileAPI=false).
func (in *instance) WriteFile(ctx context.Context, path string, r io.Reader) error {
	return fmt.Errorf("%w: k8s-pod does not provide a sandbox file API", sandbox.ErrCapabilityMissing)
}

// Release is idempotent: it fences subsequent Exec calls and deletes any still-tracked active Pods.
func (in *instance) Release(ctx context.Context) error {
	st := in.st
	st.mu.Lock()
	if st.released {
		st.mu.Unlock()
		return nil
	}
	st.released = true
	st.phase = "Retiring"
	st.lastUsedAt = time.Now()
	pods := snapshotActivePodsLocked(st)
	st.active = make(map[string]string)
	st.mu.Unlock()

	cctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for podName, npName := range pods {
		in.d.deletePodAndNP(cctx, podName, npName)
	}
	st.mu.Lock()
	if st.phase == "Retiring" {
		st.phase = "Terminated"
	}
	st.mu.Unlock()
	return nil
}
