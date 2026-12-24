package k8sclient

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"sync"
)

// openStream 发起流式 GET 请求：使用无 Client.Timeout 限制的 streamClient，由请求 ctx 控制取消。
// 非 2xx 会关闭 body 并返回 *StatusError。
func (c *Client) openStream(ctx context.Context, segs []string, q url.Values, accept string) (*http.Response, error) {
	req, err := c.newRequest(ctx, http.MethodGet, c.buildURL(segs, q), nil, "", accept)
	if err != nil {
		return nil, err
	}
	resp, err := c.streamClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		se := statusErrorFromResponse(resp)
		resp.Body.Close()
		return nil, se
	}
	return resp, nil
}

// WatchPods 发起 GET .../pods?watch=true&allowWatchBookmarks=true&resourceVersion=... 流式监听。
// ns == "" 时监听全命名空间 /api/v1/pods。
func (c *Client) WatchPods(ctx context.Context, ns, labelSelector, resourceVersion string) (WatchStream, error) {
	var segs []string
	if ns == "" {
		segs = []string{"api", "v1", "pods"}
	} else {
		segs = []string{"api", "v1", "namespaces", ns, "pods"}
	}
	q := url.Values{}
	q.Set("watch", "true")
	q.Set("allowWatchBookmarks", "true")
	if labelSelector != "" {
		q.Set("labelSelector", labelSelector)
	}
	if resourceVersion != "" {
		q.Set("resourceVersion", resourceVersion)
	}
	resp, err := c.openStream(ctx, segs, q, "application/json")
	if err != nil {
		return nil, err
	}
	return &watchStream{
		ctx:  ctx,
		resp: resp,
		dec:  json.NewDecoder(resp.Body),
	}, nil
}

type watchStream struct {
	ctx      context.Context
	resp     *http.Response
	dec      *json.Decoder
	mu       sync.Mutex
	closed   bool
	closeErr error
}

func (s *watchStream) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

// Next 逐行解码 K8s Watch JSON 事件：
//   - ADDED/MODIFIED/DELETED：返回 (type, pod, nil)；
//   - BOOKMARK：返回 ("BOOKMARK", bookmarkPod, nil)，bookmarkPod 携带最新 metadata.resourceVersion（若服务端下发），
//     调用方不应把 BOOKMARK 当作业务变更，但可用它推进 relist 游标；
//   - 服务端 ERROR（如 410 Gone）：返回 ("", nil, *StatusError)，并幂等关闭流，供调用方 relist；
//   - EOF：返回 ("", nil, io.EOF)；ctx 取消返回 ("", nil, ctx.Err())。
func (s *watchStream) Next() (string, *Pod, error) {
	for {
		if err := s.ctx.Err(); err != nil {
			return "", nil, err
		}
		if s.isClosed() {
			return "", nil, io.EOF
		}
		var ev struct {
			Type   string          `json:"type"`
			Object json.RawMessage `json:"object"`
		}
		if err := s.dec.Decode(&ev); err != nil {
			if ctxErr := s.ctx.Err(); ctxErr != nil {
				return "", nil, ctxErr
			}
			if s.isClosed() {
				return "", nil, io.EOF
			}
			return "", nil, err
		}
		switch ev.Type {
		case "BOOKMARK":
			var p Pod
			if len(ev.Object) > 0 {
				if err := json.Unmarshal(ev.Object, &p); err != nil {
					return "BOOKMARK", nil, nil
				}
				return "BOOKMARK", &p, nil
			}
			return "BOOKMARK", nil, nil
		case "ERROR":
			se := statusErrorFromBytes(ev.Object, http.StatusInternalServerError)
			_ = s.Close()
			return "", nil, se
		default:
			var p Pod
			if err := json.Unmarshal(ev.Object, &p); err != nil {
				return "", nil, err
			}
			return ev.Type, &p, nil
		}
	}
}

// Close 关闭底层 response body；可重复调用（幂等）。
func (s *watchStream) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	if s.resp != nil && s.resp.Body != nil {
		s.closeErr = s.resp.Body.Close()
	}
	return s.closeErr
}
