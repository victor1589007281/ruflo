package k8sclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const defaultTimeout = 30 * time.Second

var _ API = (*Client)(nil)

// Client 是纯 net/http Kubernetes REST 客户端。
// Token 与客户端证书私钥只保存在内存 TLS/Header 配置中，绝不写入错误字符串、日志或指标。
type Client struct {
	cfg          Config
	baseURL      *url.URL
	httpClient   *http.Client // 普通 REST：带 cfg.Timeout（默认 30s）
	streamClient *http.Client // Watch / LogStream：无 Client.Timeout，由请求 ctx 控制生命周期
	userAgent    string
}

// ContextName 返回实际生效的 kubeconfig context 名（直连 Server 模式为空），供调用方做受保护集群护栏。
func (c *Client) ContextName() string { return c.cfg.Context }

func newClient(cfg Config) (*Client, error) {
	res, u, rt, err := resolveAuth(cfg)
	if err != nil {
		return nil, err
	}
	tlsCfg, err := buildTLSConfig(rt)
	if err != nil {
		return nil, err
	}
	tr := &http.Transport{
		TLSClientConfig:     tlsCfg,
		MaxIdleConns:        64,
		MaxIdleConnsPerHost: 16,
		IdleConnTimeout:     90 * time.Second,
	}
	timeout := res.Timeout
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	return &Client{
		cfg:          res,
		baseURL:      u,
		httpClient:   &http.Client{Transport: tr, Timeout: timeout},
		streamClient: &http.Client{Transport: tr}, // 不设 Client.Timeout：流式响应由 ctx 取消控制
		userAgent:    res.UserAgent,
	}, nil
}

// Namespace 返回默认命名空间。
func (c *Client) Namespace() string { return c.cfg.Namespace }

// BaseURL 返回规范化后的 server 根地址（不带尾部斜杠）。
func (c *Client) BaseURL() string {
	return strings.TrimRight(c.baseURL.String(), "/")
}

func (c *Client) nsOrDefault(ns string) string {
	if ns == "" {
		return c.cfg.Namespace
	}
	return ns
}

// buildURL 拼接已转义 path 段与 query 参数，并保留 server 可能自带的 base path 前缀。
func (c *Client) buildURL(segs []string, q url.Values) string {
	u := *c.baseURL
	basePath := strings.TrimRight(u.Path, "/")
	baseRaw := strings.TrimRight(u.EscapedPath(), "/")
	plainParts := make([]string, 0, len(segs))
	escParts := make([]string, 0, len(segs))
	for _, s := range segs {
		plainParts = append(plainParts, s)
		escParts = append(escParts, url.PathEscape(s))
	}
	p := strings.Join(plainParts, "/")
	ep := strings.Join(escParts, "/")
	if p != "" {
		u.Path = basePath + "/" + p
		u.RawPath = baseRaw + "/" + ep
	} else {
		u.Path = basePath
		u.RawPath = baseRaw
	}
	if u.RawPath == u.Path {
		u.RawPath = ""
	}
	u.RawQuery = ""
	if len(q) > 0 {
		u.RawQuery = q.Encode()
	}
	return u.String()
}

func (c *Client) newRequest(ctx context.Context, method, u string, body io.Reader, contentType, accept string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	} else {
		req.Header.Set("Accept", "application/json")
	}
	if c.userAgent != "" {
		req.Header.Set("User-Agent", c.userAgent)
	}
	if c.cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.cfg.Token)
	}
	return req, nil
}

// doRaw 执行请求并处理非 2xx 为 *StatusError。2xx 返回响应体字节。
func (c *Client) doRaw(ctx context.Context, hc *http.Client, method, u string, bodyBytes []byte, contentType, accept string) ([]byte, error) {
	var reader io.Reader
	if bodyBytes != nil {
		reader = bytes.NewReader(bodyBytes)
	}
	req, err := c.newRequest(ctx, method, u, reader, contentType, accept)
	if err != nil {
		return nil, err
	}
	resp, err := hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, statusErrorFromResponse(resp)
	}
	if method == http.MethodHead {
		return nil, nil
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	return b, nil
}

func (c *Client) doJSON(ctx context.Context, method string, segs []string, q url.Values, body any, out any) error {
	var bodyBytes []byte
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("k8sclient: marshal request body: %w", err)
		}
		bodyBytes = b
	}
	ct := ""
	if body != nil {
		ct = "application/json"
	}
	raw, err := c.doRaw(ctx, c.httpClient, method, c.buildURL(segs, q), bodyBytes, ct, "application/json")
	if err != nil {
		return err
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("k8sclient: decode response JSON: %w", err)
		}
	}
	return nil
}

func (c *Client) deleteResource(ctx context.Context, segs []string, q url.Values, body any) error {
	var bodyBytes []byte
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("k8sclient: marshal delete options: %w", err)
		}
		bodyBytes = b
	}
	ct := ""
	if bodyBytes != nil {
		ct = "application/json"
	}
	_, err := c.doRaw(ctx, c.httpClient, http.MethodDelete, c.buildURL(segs, q), bodyBytes, ct, "application/json")
	var se *StatusError
	if errors.As(err, &se) && se.Code == http.StatusNotFound {
		return nil
	}
	return err
}

func statusErrorFromResponse(resp *http.Response) *StatusError {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return statusErrorFromBytes(raw, resp.StatusCode)
}

func statusErrorFromBytes(raw []byte, fallbackCode int) *StatusError {
	var st struct {
		Reason  string `json:"reason"`
		Message string `json:"message"`
		Code    int    `json:"code"`
	}
	code := fallbackCode
	reason := ""
	msg := ""
	if err := json.Unmarshal(raw, &st); err == nil {
		if st.Code != 0 {
			code = st.Code
		}
		reason = st.Reason
		msg = st.Message
	}
	if code == 0 {
		code = fallbackCode
	}
	if code == 0 {
		code = http.StatusInternalServerError
	}
	if reason == "" {
		reason = http.StatusText(code)
	}
	if msg == "" {
		msg = strings.TrimSpace(string(raw))
		if len(msg) > 1024 {
			msg = msg[:1024] + "..."
		}
		if msg == "" {
			msg = http.StatusText(code)
		}
	}
	return &StatusError{Code: code, Reason: reason, Message: msg}
}

func encodePositiveInt(v *int64) string {
	if v == nil {
		return ""
	}
	return strconv.FormatInt(*v, 10)
}
