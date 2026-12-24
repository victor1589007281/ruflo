package ledger

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox"
	"github.com/anthropic/claude-go/pkg/sandbox/k8sclient"
)

// 默认标签约定（与 pkg/sandbox 的 k8s_runner / docker_runner 保持一致）：
// claude-go.sandbox=true 标识沙箱资源；claude-go.sandbox.id=<sandboxID> 关联沙箱 ID。
const (
	DefaultLabelKey   = "claude-go.sandbox"
	DefaultNamespace  = "claude-go-sandbox"
	defaultOlderThan  = 10 * time.Minute
	listPageLimit     = 500 // >0 时 k8sclient.ListPods 会自动跟随 continue 分页取齐
	sandboxIDLabelSub = ".id"
)

// LedgerRecord 是 sandbox.LedgerRecord 的类型别名，便于调用方直接使用 ledger.LedgerRecord。
type LedgerRecord = sandbox.LedgerRecord

// PodSource 是 Reaper 依赖的 Kubernetes 窄接口，签名与 k8sclient.API 子集逐字一致，
// *k8sclient.Client 天然满足该接口。
type PodSource interface {
	ListPods(ctx context.Context, ns, labelSelector string, limit int64) (*k8sclient.PodList, error)
	DeletePod(ctx context.Context, ns, name string, graceSeconds *int64) error
	ListJobs(ctx context.Context, ns, labelSelector string) (*k8sclient.JobList, error)
	DeleteJob(ctx context.Context, ns, name string, graceSeconds *int64) error
}

var _ PodSource = (*k8sclient.Client)(nil)

// DockerContainer 是 Reaper 视角下的 Docker 容器摘要（不含环境变量等敏感信息）。
type DockerContainer struct {
	ID        string
	Names     []string
	Labels    map[string]string
	State     string
	CreatedAt time.Time
}

// DockerLister 列出带沙箱标签的候选容器；Reaper 拿到后仍会二次校验 label。
type DockerLister func(ctx context.Context) ([]DockerContainer, error)

// DockerRemover 按容器 ID 删除容器；不存在（等价 404）应视为成功或返回可识别的 NotFound 错误。
type DockerRemover func(ctx context.Context, id string) error

// ReaperConfig 配置孤儿/过期资源回收器。
type ReaperConfig struct {
	Store        *Store // 可为 nil（纯按 label/TTL 兜底清理，不读写账本）
	Pods         PodSource
	Namespace    string // 为空时优先用 Pods 的 Namespace()（若实现），否则 "claude-go-sandbox"
	DockerList   DockerLister
	DockerRemove DockerRemover
	// Force 破坏性删除总开关：默认 false = dry-run，绝不调用任何 Delete/Remove，也绝不写账本状态。
	Force        bool
	GraceSeconds int64         // 删除 Pod/Job 的 grace period 秒数；<=0 默认 0
	OlderThan    time.Duration // 孤儿/终态资源最小存活阈值；<=0 默认 10min
	Now          func() time.Time
	LabelKey     string // 默认 "claude-go.sandbox"，期望值 "true"
}

// ReapAction 记录一次候选资源判定；Deleted 为 true 仅表示 Force 模式下删除请求已成功（或 404 幂等成功）。
type ReapAction struct {
	Kind      string // "pod" | "job" | "container"
	Namespace string
	Name      string
	ID        string
	Reason    string
	Deleted   bool
}

// ReapReport 汇总一轮回收扫描结果。单资源删除失败计入 Errors 且不中断整轮。
type ReapReport struct {
	DryRun     bool
	Scanned    int
	Candidates int
	Deleted    int
	Actions    []ReapAction
	Errors     []string
}

// Reaper 孤儿/过期沙箱资源回收器。内部绝不直接 exec docker/kubectl；外部依赖全部通过接口/函数注入。
type Reaper struct {
	store        *Store
	pods         PodSource
	namespace    string
	dockerList   DockerLister
	dockerRemove DockerRemover
	force        bool
	graceSeconds int64
	olderThan    time.Duration
	now          func() time.Time
	labelKey     string
}

// NewReaper 构造回收器并填充默认值。
func NewReaper(cfg ReaperConfig) (*Reaper, error) {
	ns := cfg.Namespace
	if ns == "" && cfg.Pods != nil {
		if p, ok := cfg.Pods.(interface{ Namespace() string }); ok {
			ns = p.Namespace()
		}
	}
	if ns == "" {
		ns = DefaultNamespace
	}
	grace := cfg.GraceSeconds
	if grace < 0 {
		grace = 0
	}
	older := cfg.OlderThan
	if older <= 0 {
		older = defaultOlderThan
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	lk := cfg.LabelKey
	if lk == "" {
		lk = DefaultLabelKey
	}
	return &Reaper{
		store:        cfg.Store,
		pods:         cfg.Pods,
		namespace:    ns,
		dockerList:   cfg.DockerList,
		dockerRemove: cfg.DockerRemove,
		force:        cfg.Force,
		graceSeconds: grace,
		olderThan:    older,
		now:          nowFn,
		labelKey:     lk,
	}, nil
}

// RunOnce 执行一轮扫描回收。
//
// 安全不变量：
//  1. Force=false（dry-run）时 Deleted 恒为 0，绝不调用 DeletePod/DeleteJob/DockerRemove，也绝不写账本；
//     候选仍如实体现在 Candidates 与 Actions（Deleted:false）中。
//  2. 只处理标签 LabelKey=="true" 的 Pod/Job/容器：List 请求传 label selector 之外，对返回对象再次逐条校验。
//  3. 过期判据：
//     - 账本记录 state 为 retired/failed，或 ExpiresAt 非零且不晚于 Now()：回收；
//     - 账本无记录（孤儿）：创建时间（终态 Pod 可取完成时间）距今超过 OlderThan：回收；
//     - Docker 容器状态为 exited/dead/created 且超过 OlderThan（未处于账本 active 未过期保护态）：回收；
//     - 账本 active 且未过期的资源一律保护，绝不回收。
//  4. 删除遇 404（NotFound）按幂等成功处理；其它删除错误计入 report.Errors 继续后续项，该资源 Deleted:false。
//     单项失败/列表失败聚合在 report.Errors 中，RunOnce 返回 nil error（仅 ctx 取消或账本读取失败等整体性
//     中止场景返回非 nil error；账本快照读取失败时为避免误删 active 资源，直接中止本轮且不执行任何删除）。
//  5. Force=true 时，对已成功删除（或本就不存在且已过期/非 active）的账本记录，以记录当前 Epoch 调 UpdateState
//     推进到 retired；遇 ErrLeaseFenced 忽略（说明其它组件已抢先推进）。
func (r *Reaper) RunOnce(ctx context.Context) (ReapReport, error) {
	report := ReapReport{DryRun: !r.force, Actions: make([]ReapAction, 0), Errors: make([]string, 0)}
	now := r.now()

	// 1. 账本快照：读取失败直接中止，防止把账本里的 active 资源误判为孤儿删除。
	var snap ledgerSnapshot
	if r.store != nil {
		recs, err := r.store.listAll(ctx)
		if err != nil {
			return report, fmt.Errorf("ledger: reaper load ledger snapshot: %w", err)
		}
		snap = buildLedgerSnapshot(recs)
	}

	toRetire := make(map[string]retireRequest)
	seenLease := make(map[string]bool)

	// 2. K8s Pods 与 Jobs
	if r.pods != nil {
		selector := r.labelKey + "=true"
		pods, err := r.pods.ListPods(ctx, r.namespace, selector, listPageLimit)
		if err != nil {
			if ctx.Err() != nil {
				return report, ctx.Err()
			}
			report.Errors = append(report.Errors, fmt.Sprintf("list pods ns=%s: %v", r.namespace, err))
		} else if pods != nil {
			for i := range pods.Items {
				if ctx.Err() != nil {
					return report, ctx.Err()
				}
				p := &pods.Items[i]
				report.Scanned++
				if p.Metadata.Labels[r.labelKey] != "true" {
					continue // 二次校验：无标签对象即使被服务端/fake 返回也绝不触碰
				}
				ns := p.Metadata.Namespace
				if ns == "" {
					ns = r.namespace
				}
				rec := snap.matchK8s(ns, p.Metadata.Name, p.Metadata.Labels[r.labelKey+sandboxIDLabelSub])
				if rec != nil {
					seenLease[rec.LeaseID] = true
				}
				ok, reason := r.podCandidate(rec, p, now)
				if !ok {
					continue
				}
				report.Candidates++
				act := ReapAction{Kind: "pod", Namespace: ns, Name: p.Metadata.Name, Reason: reason}
				if r.force {
					grace := r.graceSeconds
					derr := r.pods.DeletePod(ctx, ns, p.Metadata.Name, &grace)
					if derr == nil || isNotFoundErr(derr) {
						act.Deleted = true
						report.Deleted++
						if rec != nil {
							toRetire[rec.LeaseID] = retireRequest{rec: *rec, detail: fmt.Sprintf("reaper: pod %s/%s removed (%s)", ns, p.Metadata.Name, reason)}
						}
					} else {
						report.Errors = append(report.Errors, fmt.Sprintf("delete pod %s/%s: %v", ns, p.Metadata.Name, derr))
					}
				}
				report.Actions = append(report.Actions, act)
			}
		}

		jobs, err := r.pods.ListJobs(ctx, r.namespace, selector)
		if err != nil {
			if ctx.Err() != nil {
				return report, ctx.Err()
			}
			report.Errors = append(report.Errors, fmt.Sprintf("list jobs ns=%s: %v", r.namespace, err))
		} else if jobs != nil {
			for i := range jobs.Items {
				if ctx.Err() != nil {
					return report, ctx.Err()
				}
				j := &jobs.Items[i]
				report.Scanned++
				if j.Metadata.Labels[r.labelKey] != "true" {
					continue
				}
				ns := j.Metadata.Namespace
				if ns == "" {
					ns = r.namespace
				}
				rec := snap.matchK8s(ns, j.Metadata.Name, j.Metadata.Labels[r.labelKey+sandboxIDLabelSub])
				if rec != nil {
					seenLease[rec.LeaseID] = true
				}
				ok, reason := r.jobCandidate(rec, j, now)
				if !ok {
					continue
				}
				report.Candidates++
				act := ReapAction{Kind: "job", Namespace: ns, Name: j.Metadata.Name, Reason: reason}
				if r.force {
					grace := r.graceSeconds
					derr := r.pods.DeleteJob(ctx, ns, j.Metadata.Name, &grace)
					if derr == nil || isNotFoundErr(derr) {
						act.Deleted = true
						report.Deleted++
						if rec != nil {
							toRetire[rec.LeaseID] = retireRequest{rec: *rec, detail: fmt.Sprintf("reaper: job %s/%s removed (%s)", ns, j.Metadata.Name, reason)}
						}
					} else {
						report.Errors = append(report.Errors, fmt.Sprintf("delete job %s/%s: %v", ns, j.Metadata.Name, derr))
					}
				}
				report.Actions = append(report.Actions, act)
			}
		}
	}

	// 3. Docker 容器
	if r.dockerList != nil {
		containers, err := r.dockerList(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return report, ctx.Err()
			}
			report.Errors = append(report.Errors, fmt.Sprintf("list docker containers: %v", err))
		} else {
			for _, c := range containers {
				report.Scanned++
				if c.Labels[r.labelKey] != "true" {
					continue
				}
				rec := snap.matchDocker(c, r.labelKey)
				if rec != nil {
					seenLease[rec.LeaseID] = true
				}
				ok, reason := r.dockerCandidate(rec, c, now)
				if !ok {
					continue
				}
				report.Candidates++
				act := ReapAction{Kind: "container", Name: dockerDisplayName(c), ID: c.ID, Reason: reason}
				if r.force {
					switch {
					case r.dockerRemove == nil:
						report.Errors = append(report.Errors, fmt.Sprintf("remove container %s: no DockerRemove configured", c.ID))
					case c.ID == "":
						report.Errors = append(report.Errors, fmt.Sprintf("remove container %s: empty container ID", act.Name))
					default:
						derr := r.dockerRemove(ctx, c.ID)
						if derr == nil || isNotFoundErr(derr) {
							act.Deleted = true
							report.Deleted++
							if rec != nil {
								toRetire[rec.LeaseID] = retireRequest{rec: *rec, detail: fmt.Sprintf("reaper: container %s removed (%s)", c.ID, reason)}
							}
						} else {
							report.Errors = append(report.Errors, fmt.Sprintf("remove container %s (%s): %v", c.ID, act.Name, derr))
						}
					}
				}
				report.Actions = append(report.Actions, act)
			}
		}
	}

	// 4. Force 模式下推进账本状态到 retired（绝不写未匹配且仍存活的记录）。
	if r.force && r.store != nil {
		for _, rec := range snap.all {
			if rec.State == StateRetired || seenLease[rec.LeaseID] {
				continue
			}
			if _, ok := toRetire[rec.LeaseID]; ok {
				continue
			}
			// 资源在本轮扫描中不存在：仅在记录已非 active 或已过期时视为可收尾，避免 Pod 尚在创建中被误判。
			expired := !rec.ExpiresAt.IsZero() && !rec.ExpiresAt.After(now)
			if r.pods != nil && (rec.State != StateActive || expired) {
				toRetire[rec.LeaseID] = retireRequest{rec: rec, detail: "reaper: backing resource absent and lease eligible for retirement"}
			}
		}
		for _, req := range toRetire {
			err := r.store.UpdateState(ctx, req.rec.LeaseID, req.rec.Epoch, StateRetired, req.detail)
			if err != nil && !errors.Is(err, sandbox.ErrLeaseFenced) && !errors.Is(err, sandbox.ErrInstanceNotFound) {
				report.Errors = append(report.Errors, fmt.Sprintf("retire lease %s: %v", req.rec.LeaseID, err))
			}
		}
	}

	return report, nil
}

func leaseExpired(rec *sandbox.LedgerRecord, now time.Time) bool {
	return !rec.ExpiresAt.IsZero() && !rec.ExpiresAt.After(now)
}

// ledgerCandidate 判断账本托管资源是否满足 3a：终态（retired/failed）或已过期；
// active 且未过期（以及未到期 release_ack/recyclable）受保护。
func ledgerCandidate(rec *sandbox.LedgerRecord, now time.Time) (bool, string) {
	if rec.State == StateRetired || rec.State == StateFailed {
		return true, "ledger state " + rec.State
	}
	if leaseExpired(rec, now) {
		return true, "lease expired at " + rec.ExpiresAt.UTC().Format(time.RFC3339)
	}
	return false, ""
}

func (r *Reaper) podCandidate(rec *sandbox.LedgerRecord, p *k8sclient.Pod, now time.Time) (bool, string) {
	if rec != nil {
		return ledgerCandidate(rec, now)
	}
	// 3b 孤儿：Pod 处于 Succeeded/Failed 终态超过 OlderThan，或创建时间超过 OlderThan。
	created := p.Metadata.CreationTimestamp
	if isTerminalPhase(p.Status.Phase) {
		ref := created
		for _, cs := range p.Status.ContainerStatuses {
			if t := cs.State.Terminated; t != nil && t.FinishedAt.After(ref) {
				ref = t.FinishedAt
			}
		}
		if !ref.IsZero() && now.Sub(ref) > r.olderThan {
			return true, fmt.Sprintf("orphan terminal pod (%s) older than %s", p.Status.Phase, r.olderThan)
		}
	}
	if !created.IsZero() && now.Sub(created) > r.olderThan {
		return true, fmt.Sprintf("orphan pod older than %s", r.olderThan)
	}
	return false, ""
}

func isTerminalPhase(phase string) bool {
	return phase == "Succeeded" || phase == "Failed"
}

func (r *Reaper) jobCandidate(rec *sandbox.LedgerRecord, j *k8sclient.Job, now time.Time) (bool, string) {
	if rec != nil {
		return ledgerCandidate(rec, now)
	}
	created := j.Metadata.CreationTimestamp
	terminal := j.Status.CompletionTime != nil || j.Status.Succeeded > 0 || j.Status.Failed > 0
	for _, c := range j.Status.Conditions {
		if (c.Type == "Complete" || c.Type == "Failed") && c.Status == "True" {
			terminal = true
		}
	}
	ref := created
	if terminal && j.Status.CompletionTime != nil && j.Status.CompletionTime.After(ref) {
		ref = *j.Status.CompletionTime
	}
	if !ref.IsZero() && now.Sub(ref) > r.olderThan {
		if terminal {
			return true, fmt.Sprintf("orphan finished job older than %s", r.olderThan)
		}
		return true, fmt.Sprintf("orphan job older than %s", r.olderThan)
	}
	return false, ""
}

func (r *Reaper) dockerCandidate(rec *sandbox.LedgerRecord, c DockerContainer, now time.Time) (bool, string) {
	if rec != nil {
		if rec.State == StateRetired || rec.State == StateFailed {
			return true, "ledger state " + rec.State
		}
		if leaseExpired(rec, now) {
			return true, "lease expired at " + rec.ExpiresAt.UTC().Format(time.RFC3339)
		}
		if rec.State == StateActive {
			return false, "" // 账本 active 且未过期绝不删
		}
	}
	// 3c：exited/dead/created 超过 OlderThan
	st := strings.ToLower(strings.TrimSpace(c.State))
	if st == "exited" || st == "dead" || st == "created" {
		if !c.CreatedAt.IsZero() && now.Sub(c.CreatedAt) > r.olderThan {
			return true, fmt.Sprintf("docker container in state %s older than %s", st, r.olderThan)
		}
	}
	return false, ""
}

func dockerDisplayName(c DockerContainer) string {
	for _, n := range c.Names {
		if n = strings.TrimPrefix(n, "/"); n != "" {
			return n
		}
	}
	return c.ID
}

func isNotFoundErr(err error) bool {
	if err == nil {
		return false
	}
	var se *k8sclient.StatusError
	if errors.As(err, &se) && se.Code == http.StatusNotFound {
		return true
	}
	// 兼容自定义 DockerRemover 直接透出的 CLI not found 文本
	return strings.Contains(strings.ToLower(err.Error()), "no such container")
}
