package memsync

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// DefaultURL 与设计稿附录 A 一致：memd 并入 agentdb serve，同地址。
const DefaultURL = "http://127.0.0.1:8080"

const (
	// read/search/entity 用短超时，避免阻塞会话；write 允许稍长。
	defaultTimeout = 2 * time.Second
	writeTimeout   = 5 * time.Second

	maxErrorBody = 300
)

// Client 是 memd HTTP 客户端，只用标准库。BaseURL 来自 MEMD_URL。
type Client struct {
	BaseURL string
	HTTP    *http.Client
}

// NewClient 构造客户端；base 为空时用 MEMD_URL，仍为空则用 DefaultURL。
func NewClient(base string) *Client {
	if strings.TrimSpace(base) == "" {
		base = DefaultURL
	}
	return &Client{
		BaseURL: strings.TrimRight(strings.TrimSpace(base), "/"),
		HTTP:    &http.Client{},
	}
}

// NewClientFromEnv 从 MEMD_URL 构造。
func NewClientFromEnv() *Client {
	return NewClient(envString("MEMD_URL", DefaultURL))
}

// Search 调用 POST /v1/mem/search，返回原始 JSON（memd 可能返回数组或对象）。
func (c *Client) Search(ctx context.Context, req SearchRequest) (json.RawMessage, error) {
	if strings.TrimSpace(req.QueryText) == "" {
		return nil, fmt.Errorf("query_text must not be empty")
	}
	if req.TopK <= 0 {
		req.TopK = 8
	}
	if req.TopK > 50 {
		req.TopK = 50
	}
	return c.doJSON(ctx, http.MethodPost, "/v1/mem/search", req, defaultTimeout)
}

// Read 调用 GET /v1/mem/read?id=...&max_chars=...
func (c *Client) Read(ctx context.Context, id string, maxChars int) (json.RawMessage, error) {
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("id must not be empty")
	}
	q := url.Values{}
	q.Set("id", id)
	if maxChars > 0 {
		q.Set("max_chars", strconv.Itoa(maxChars))
	}
	return c.doJSON(ctx, http.MethodGet, "/v1/mem/read?"+q.Encode(), nil, defaultTimeout)
}

// Write 调用 POST /v1/mem/write。
func (c *Client) Write(ctx context.Context, req WriteRequest) (json.RawMessage, error) {
	if strings.TrimSpace(req.WriteID) == "" {
		return nil, fmt.Errorf("write_id must not be empty")
	}
	if strings.TrimSpace(req.Record.Content) == "" {
		return nil, fmt.Errorf("record.content must not be empty")
	}
	if req.Lane == "" {
		req.Lane = "hot"
	}
	return c.doJSON(ctx, http.MethodPost, "/v1/mem/write", req, writeTimeout)
}

// Entity 调用 GET /v1/mem/entity?name=...
func (c *Client) Entity(ctx context.Context, name string) (json.RawMessage, error) {
	if strings.TrimSpace(name) == "" {
		return nil, fmt.Errorf("name must not be empty")
	}
	q := url.Values{}
	q.Set("name", name)
	return c.doJSON(ctx, http.MethodGet, "/v1/mem/entity?"+q.Encode(), nil, defaultTimeout)
}

func (c *Client) doJSON(ctx context.Context, method, path string, body any, timeout time.Duration) (json.RawMessage, error) {
	var reader io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("encode request: %w", err)
		}
		reader = bytes.NewReader(buf)
	}

	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, method, c.BaseURL+path, reader)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("memd request %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()

	payload, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("memd %s %s: HTTP %d: %s", method, path, resp.StatusCode, truncate(string(payload), maxErrorBody))
	}
	return json.RawMessage(payload), nil
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

func envString(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
