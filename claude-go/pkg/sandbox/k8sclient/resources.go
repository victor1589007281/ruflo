package k8sclient

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// ServerVersion GET /version，返回 gitVersion 与 gitCommit。
func (c *Client) ServerVersion(ctx context.Context) (string, string, error) {
	var v struct {
		GitVersion string `json:"gitVersion"`
		GitCommit  string `json:"gitCommit"`
	}
	if err := c.doJSON(ctx, http.MethodGet, []string{"version"}, nil, nil, &v); err != nil {
		return "", "", err
	}
	return v.GitVersion, v.GitCommit, nil
}

func podSegs(ns, name string) []string {
	return []string{"api", "v1", "namespaces", ns, "pods", name}
}

// GetPod GET /api/v1/namespaces/{ns}/pods/{name}。
func (c *Client) GetPod(ctx context.Context, ns, name string) (*Pod, error) {
	ns = c.nsOrDefault(ns)
	var p Pod
	if err := c.doJSON(ctx, http.MethodGet, podSegs(ns, name), nil, nil, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

// GetPodRaw 获取完整 Pod JSON map（供动态子资源深拷贝修改）。
func (c *Client) GetPodRaw(ctx context.Context, ns, name string) (map[string]any, error) {
	ns = c.nsOrDefault(ns)
	var raw map[string]any
	if err := c.doJSON(ctx, http.MethodGet, podSegs(ns, name), nil, nil, &raw); err != nil {
		return nil, err
	}
	if raw == nil {
		raw = map[string]any{}
	}
	return raw, nil
}

func (c *Client) createPod(ctx context.Context, ns string, pod *Pod, dryRun bool) (*Pod, error) {
	ns = c.nsOrDefault(ns)
	if pod == nil {
		return nil, errors.New("k8sclient: nil pod")
	}
	p := *pod
	if p.APIVersion == "" {
		p.APIVersion = "v1"
	}
	if p.Kind == "" {
		p.Kind = "Pod"
	}
	if p.Metadata.Namespace == "" {
		p.Metadata.Namespace = ns
	}
	q := url.Values{}
	if dryRun {
		q.Set("dryRun", "All")
	}
	var out Pod
	segs := []string{"api", "v1", "namespaces", ns, "pods"}
	if err := c.doJSON(ctx, http.MethodPost, segs, q, &p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// CreatePod POST /api/v1/namespaces/{ns}/pods。
func (c *Client) CreatePod(ctx context.Context, ns string, pod *Pod) (*Pod, error) {
	return c.createPod(ctx, ns, pod, false)
}

// CreatePodDryRun POST .../pods?dryRun=All（dryRun 是 query 参数而非 body 字段）。
func (c *Client) CreatePodDryRun(ctx context.Context, ns string, pod *Pod) (*Pod, error) {
	return c.createPod(ctx, ns, pod, true)
}

// ListPodEvents GET /api/v1/namespaces/{ns}/events?fieldSelector=involvedObject.name%3D<podName>。
func (c *Client) ListPodEvents(ctx context.Context, ns, podName string) ([]Event, error) {
	ns = c.nsOrDefault(ns)
	q := url.Values{}
	q.Set("fieldSelector", "involvedObject.name="+podName)
	var list EventList
	segs := []string{"api", "v1", "namespaces", ns, "events"}
	if err := c.doJSON(ctx, http.MethodGet, segs, q, nil, &list); err != nil {
		return nil, err
	}
	if list.Items == nil {
		return []Event{}, nil
	}
	return list.Items, nil
}

// DeletePod DELETE Pod；graceSeconds 非 nil 时带 gracePeriodSeconds query；404 视为成功。
func (c *Client) DeletePod(ctx context.Context, ns, name string, graceSeconds *int64) error {
	ns = c.nsOrDefault(ns)
	q := url.Values{}
	if gs := encodePositiveInt(graceSeconds); gs != "" {
		q.Set("gracePeriodSeconds", gs)
	}
	return c.deleteResource(ctx, podSegs(ns, name), q, nil)
}

// PutDynamicPod PUT /api/v1/namespaces/{ns}/pods/{name}/dynamic。
func (c *Client) PutDynamicPod(ctx context.Context, ns, name string, rawPod map[string]any) (*Pod, error) {
	ns = c.nsOrDefault(ns)
	if rawPod == nil {
		return nil, errors.New("k8sclient: nil rawPod")
	}
	var out Pod
	segs := append(podSegs(ns, name), "dynamic")
	if err := c.doJSON(ctx, http.MethodPut, segs, nil, rawPod, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdatePodDynamic 对 pods/dynamic 做单层 409 冲突重试（最多 3 次尝试）：
// 每轮 fresh GetPodRaw → JSON 深拷贝 → mutate（error 立即中止，绝不 PUT）→ 回填本次 GET 的 resourceVersion
// → PutDynamicPod。仅 *StatusError.Code == 409 重试（间隔 50ms，尊重 ctx 取消），403/422 等绝不重试。
// 上层调用方不应再自行实现 409 重试（重试只能单层）。
func (c *Client) UpdatePodDynamic(ctx context.Context, ns, name string, mutate func(rawPod map[string]any) error) (*Pod, error) {
	if mutate == nil {
		return nil, errors.New("k8sclient: nil mutate function")
	}
	const maxAttempts = 3
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		got, err := c.GetPodRaw(ctx, ns, name)
		if err != nil {
			return nil, err
		}
		rv := extractResourceVersion(got)

		// JSON 深拷贝，避免 mutate 污染缓存或上一轮残留
		b, err := json.Marshal(got)
		if err != nil {
			return nil, err
		}
		raw := map[string]any{}
		if err := json.Unmarshal(b, &raw); err != nil {
			return nil, err
		}
		if err := mutate(raw); err != nil {
			return nil, err
		}
		if rv != "" {
			meta, ok := raw["metadata"].(map[string]any)
			if !ok || meta == nil {
				meta = map[string]any{}
				raw["metadata"] = meta
			}
			meta["resourceVersion"] = rv
		}

		pod, err := c.PutDynamicPod(ctx, ns, name, raw)
		if err == nil {
			return pod, nil
		}
		lastErr = err
		var se *StatusError
		if !errors.As(err, &se) || se.Code != http.StatusConflict {
			return nil, err // 403/422 等立即返回，绝不重试
		}
		if attempt < maxAttempts-1 {
			t := time.NewTimer(50 * time.Millisecond)
			select {
			case <-ctx.Done():
				t.Stop()
				return nil, ctx.Err()
			case <-t.C:
			}
		}
	}
	return nil, lastErr
}

func extractResourceVersion(raw map[string]any) string {
	if meta, ok := raw["metadata"].(map[string]any); ok && meta != nil {
		if rv, ok := meta["resourceVersion"].(string); ok {
			return rv
		}
	}
	return ""
}

// ListPods 列表 Pod；ns == "" 走 /api/v1/pods（全命名空间），否则 /api/v1/namespaces/{ns}/pods。
// limit > 0 时带 limit query，并自动跟随 metadata.continue 分页取齐全部页。
func (c *Client) ListPods(ctx context.Context, ns, labelSelector string, limit int64) (*PodList, error) {
	var segs []string
	if ns == "" {
		segs = []string{"api", "v1", "pods"}
	} else {
		segs = []string{"api", "v1", "namespaces", ns, "pods"}
	}
	all := &PodList{Items: []Pod{}}
	q := url.Values{}
	if labelSelector != "" {
		q.Set("labelSelector", labelSelector)
	}
	if limit > 0 {
		q.Set("limit", strconv.FormatInt(limit, 10))
	}
	continueToken := ""
	seen := map[string]bool{}
	for {
		pageQ := cloneValues(q)
		if continueToken != "" {
			pageQ.Set("continue", continueToken)
		}
		var page PodList
		if err := c.doJSON(ctx, http.MethodGet, segs, pageQ, nil, &page); err != nil {
			return nil, err
		}
		if all.Metadata.ResourceVersion == "" && page.Metadata.ResourceVersion != "" {
			all.Metadata.ResourceVersion = page.Metadata.ResourceVersion
		}
		all.Items = append(all.Items, page.Items...)
		next := page.Metadata.Continue
		if next == "" || seen[next] {
			break
		}
		seen[next] = true
		continueToken = next
	}
	return all, nil
}

func cloneValues(v url.Values) url.Values {
	out := make(url.Values, len(v))
	for k, vals := range v {
		cp := make([]string, len(vals))
		copy(cp, vals)
		out[k] = cp
	}
	return out
}

func logQuery(container string, tailLines *int64) url.Values {
	q := url.Values{}
	if container != "" {
		q.Set("container", container)
	}
	if tailLines != nil {
		q.Set("tailLines", strconv.FormatInt(*tailLines, 10))
	}
	return q
}

func logSegs(ns, name string) []string {
	return []string{"api", "v1", "namespaces", ns, "pods", name, "log"}
}

// PodLog GET Pod 日志并返回完整字符串（普通 REST 超时控制）。
func (c *Client) PodLog(ctx context.Context, ns, podName, containerName string, tailLines *int64) (string, error) {
	ns = c.nsOrDefault(ns)
	b, err := c.doRaw(ctx, c.httpClient, http.MethodGet, c.buildURL(logSegs(ns, podName), logQuery(containerName, tailLines)), nil, "", "text/plain, application/json;q=0.9")
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// PodLogStream GET Pod 日志流（无 Client.Timeout，由 ctx 控制）；调用方负责 Close 返回的 io.ReadCloser。
func (c *Client) PodLogStream(ctx context.Context, ns, podName, containerName string) (io.ReadCloser, error) {
	ns = c.nsOrDefault(ns)
	q := logQuery(containerName, nil)
	resp, err := c.openStream(ctx, logSegs(ns, podName), q, "text/plain, application/json;q=0.9")
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

func jobSegs(ns string) []string {
	return []string{"apis", "batch", "v1", "namespaces", ns, "jobs"}
}

// CreateJob POST /apis/batch/v1/namespaces/{ns}/jobs。
func (c *Client) CreateJob(ctx context.Context, ns string, job *Job) (*Job, error) {
	ns = c.nsOrDefault(ns)
	if job == nil {
		return nil, errors.New("k8sclient: nil job")
	}
	j := *job
	if j.APIVersion == "" {
		j.APIVersion = "batch/v1"
	}
	if j.Kind == "" {
		j.Kind = "Job"
	}
	if j.Metadata.Namespace == "" {
		j.Metadata.Namespace = ns
	}
	var out Job
	if err := c.doJSON(ctx, http.MethodPost, jobSegs(ns), nil, &j, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetJob GET /apis/batch/v1/namespaces/{ns}/jobs/{name}。
func (c *Client) GetJob(ctx context.Context, ns, name string) (*Job, error) {
	ns = c.nsOrDefault(ns)
	var out Job
	if err := c.doJSON(ctx, http.MethodGet, append(jobSegs(ns), name), nil, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListJobs GET /apis/batch/v1/namespaces/{ns}/jobs?labelSelector=...。
func (c *Client) ListJobs(ctx context.Context, ns, labelSelector string) (*JobList, error) {
	ns = c.nsOrDefault(ns)
	q := url.Values{}
	if labelSelector != "" {
		q.Set("labelSelector", labelSelector)
	}
	var out JobList
	if err := c.doJSON(ctx, http.MethodGet, jobSegs(ns), q, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteJob DELETE Job，带 DeleteOptions propagationPolicy=Foreground JSON body，404 视为成功。
func (c *Client) DeleteJob(ctx context.Context, ns, name string, graceSeconds *int64) error {
	ns = c.nsOrDefault(ns)
	q := url.Values{}
	if gs := encodePositiveInt(graceSeconds); gs != "" {
		q.Set("gracePeriodSeconds", gs)
	}
	body := struct {
		Kind              string `json:"kind"`
		APIVersion        string `json:"apiVersion"`
		PropagationPolicy string `json:"propagationPolicy"`
	}{Kind: "DeleteOptions", APIVersion: "v1", PropagationPolicy: "Foreground"}
	return c.deleteResource(ctx, append(jobSegs(ns), name), q, &body)
}

// ListNodes GET /api/v1/nodes?labelSelector=...（自动跟随 continue 分页）。
func (c *Client) ListNodes(ctx context.Context, labelSelector string) (*NodeList, error) {
	q := url.Values{}
	if labelSelector != "" {
		q.Set("labelSelector", labelSelector)
	}
	out := &NodeList{Items: []Node{}}
	continueToken := ""
	seen := map[string]bool{}
	for {
		pageQ := cloneValues(q)
		if continueToken != "" {
			pageQ.Set("continue", continueToken)
		}
		var page struct {
			Metadata ListMeta `json:"metadata"`
			Items    []Node   `json:"items"`
		}
		if err := c.doJSON(ctx, http.MethodGet, []string{"api", "v1", "nodes"}, pageQ, nil, &page); err != nil {
			return nil, err
		}
		out.Items = append(out.Items, page.Items...)
		next := page.Metadata.Continue
		if next == "" || seen[next] {
			break
		}
		seen[next] = true
		continueToken = next
	}
	return out, nil
}

// SelfSubjectAccess POST /apis/authorization.k8s.io/v1/selfsubjectaccessreviews。
func (c *Client) SelfSubjectAccess(ctx context.Context, verb, group, resource, subresource, namespace string) (bool, string, error) {
	type resourceAttributes struct {
		Verb        string `json:"verb"`
		Group       string `json:"group"`
		Resource    string `json:"resource"`
		Subresource string `json:"subresource"`
		Namespace   string `json:"namespace"`
	}
	type ssarSpec struct {
		ResourceAttributes resourceAttributes `json:"resourceAttributes"`
	}
	type ssarRequest struct {
		APIVersion string   `json:"apiVersion"`
		Kind       string   `json:"kind"`
		Spec       ssarSpec `json:"spec"`
	}
	var out struct {
		Status struct {
			Allowed bool   `json:"allowed"`
			Reason  string `json:"reason"`
		} `json:"status"`
	}
	reqBody := ssarRequest{
		APIVersion: "authorization.k8s.io/v1",
		Kind:       "SelfSubjectAccessReview",
		Spec: ssarSpec{ResourceAttributes: resourceAttributes{
			Verb: verb, Group: group, Resource: resource, Subresource: subresource, Namespace: namespace,
		}},
	}
	segs := []string{"apis", "authorization.k8s.io", "v1", "selfsubjectaccessreviews"}
	if err := c.doJSON(ctx, http.MethodPost, segs, nil, &reqBody, &out); err != nil {
		return false, "", err
	}
	return out.Status.Allowed, out.Status.Reason, nil
}

func networkPolicySegs(ns string) []string {
	return []string{"apis", "networking.k8s.io", "v1", "namespaces", ns, "networkpolicies"}
}

// CreateNetworkPolicy POST NetworkPolicy。
// 注意：types.go 的 ingress/egress 带 omitempty，若需显式发送 `"ingress":[]` 请用 CreateNetworkPolicyRaw。
func (c *Client) CreateNetworkPolicy(ctx context.Context, ns string, np *NetworkPolicy) (*NetworkPolicy, error) {
	ns = c.nsOrDefault(ns)
	if np == nil {
		return nil, errors.New("k8sclient: nil network policy")
	}
	p := *np
	if p.APIVersion == "" {
		p.APIVersion = "networking.k8s.io/v1"
	}
	if p.Kind == "" {
		p.Kind = "NetworkPolicy"
	}
	if p.Metadata.Namespace == "" {
		p.Metadata.Namespace = ns
	}
	var out NetworkPolicy
	if err := c.doJSON(ctx, http.MethodPost, networkPolicySegs(ns), nil, &p, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// CreateNetworkPolicyRaw 发送原始 NetworkPolicy JSON map（仅加在 *Client 上，不扩展 API 接口以免破坏 fake），
// 用于保留 `"ingress":[]` / `"egress":[]` 显式空数组语义。
func (c *Client) CreateNetworkPolicyRaw(ctx context.Context, ns string, raw map[string]any) (*NetworkPolicy, error) {
	ns = c.nsOrDefault(ns)
	if raw == nil {
		return nil, errors.New("k8sclient: nil raw network policy")
	}
	var out NetworkPolicy
	if err := c.doJSON(ctx, http.MethodPost, networkPolicySegs(ns), nil, raw, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// networkPolicyList 是 NetworkPolicy 列表响应（仅加在 *Client 上，不扩展 API 接口以免破坏 fake）。
type networkPolicyList struct {
	Metadata ListMeta        `json:"metadata"`
	Items    []NetworkPolicy `json:"items"`
}

// ListNetworkPolicies 列表 NetworkPolicy，支持分页取齐；仅加在 *Client 上。
func (c *Client) ListNetworkPolicies(ctx context.Context, ns, labelSelector string, limit int64) (*networkPolicyList, error) {
	segs := networkPolicySegs(ns)
	all := &networkPolicyList{Items: []NetworkPolicy{}}
	q := url.Values{}
	if labelSelector != "" {
		q.Set("labelSelector", labelSelector)
	}
	if limit > 0 {
		q.Set("limit", strconv.FormatInt(limit, 10))
	}
	continueToken := ""
	seen := map[string]bool{}
	for {
		pageQ := cloneValues(q)
		if continueToken != "" {
			pageQ.Set("continue", continueToken)
		}
		var page networkPolicyList
		if err := c.doJSON(ctx, http.MethodGet, segs, pageQ, nil, &page); err != nil {
			return nil, err
		}
		all.Items = append(all.Items, page.Items...)
		next := page.Metadata.Continue
		if next == "" || seen[next] {
			return all, nil
		}
		seen[next] = true
		continueToken = next
	}
}

// DeleteNetworkPolicy DELETE NetworkPolicy；404 视为成功。
func (c *Client) DeleteNetworkPolicy(ctx context.Context, ns, name string) error {
	ns = c.nsOrDefault(ns)
	return c.deleteResource(ctx, append(networkPolicySegs(ns), name), nil, nil)
}

// GetNamespaceLabels 只读获取 Namespace 的 labels（供 SelfCheck 报告 PSA 标签，仅加在 *Client 上）。
func (c *Client) GetNamespaceLabels(ctx context.Context, ns string) (map[string]string, error) {
	ns = c.nsOrDefault(ns)
	var out struct {
		Metadata struct {
			Labels map[string]string `json:"labels"`
		} `json:"metadata"`
	}
	segs := []string{"api", "v1", "namespaces", ns}
	if err := c.doJSON(ctx, http.MethodGet, segs, nil, nil, &out); err != nil {
		return nil, err
	}
	if out.Metadata.Labels == nil {
		return map[string]string{}, nil
	}
	return out.Metadata.Labels, nil
}
