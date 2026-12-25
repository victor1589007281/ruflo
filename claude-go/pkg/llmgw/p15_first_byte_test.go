package llmgw

// P1-5 网关层首字节超时预算测试 (全部使用本地 httptest.NewServer)。

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func p15LLMGWSendStream(t *testing.T, gwURL string) (int, []byte, time.Duration) {
	t.Helper()
	payload := []byte(`{"model":"opencode:deepseek-v4.1-flash","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`)
	start := time.Now()
	resp, err := http.Post(gwURL+"/v1/messages", "application/json", bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("POST 网关失败: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b, time.Since(start)
}

func p15NewLLMGW(t *testing.T, upstreamURL string, rtMod func(*Route)) *httptest.Server {
	t.Helper()
	rt := Route{
		Provider: "opencode", BaseURL: upstreamURL, APIKey: "k",
		Models: []string{"deepseek-v4.1-flash"}, RetryCount: -1,
	}
	if rtMod != nil {
		rtMod(&rt)
	}
	srv, err := NewServer([]Route{rt}, "opencode", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	gw := httptest.NewServer(srv.Handler())
	t.Cleanup(gw.Close)
	return gw
}

func p15DecodeErrType(body []byte) string {
	var v struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &v)
	return v.Error.Type
}

func TestP15LLMGWSlowHeadersAndSlowBodyFirstByteTimeout(t *testing.T) {
	t.Run("上游响应头慢于阈值返回 504 upstream_first_byte_timeout", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(2 * time.Second):
			case <-r.Context().Done():
			}
		}))
		defer up.Close()
		gw := p15NewLLMGW(t, up.URL, func(r *Route) { r.FirstTokenTimeoutSec = 1 })
		code, body, elapsed := p15LLMGWSendStream(t, gw.URL)
		if code != http.StatusGatewayTimeout || p15DecodeErrType(body) != "upstream_first_byte_timeout" {
			t.Fatalf("应返回 504 + upstream_first_byte_timeout, got code=%d body=%s", code, body)
		}
		if elapsed > 1900*time.Millisecond {
			t.Fatalf("首字节超时未按 1s 阈值收紧: %v", elapsed)
		}
	})

	t.Run("上游 200 响应头后正文首字节慢同样返回 504", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			select {
			case <-time.After(2 * time.Second):
			case <-r.Context().Done():
			}
		}))
		defer up.Close()
		gw := p15NewLLMGW(t, up.URL, func(r *Route) { r.FirstTokenTimeoutSec = 1 })
		code, body, elapsed := p15LLMGWSendStream(t, gw.URL)
		if code != http.StatusGatewayTimeout || p15DecodeErrType(body) != "upstream_first_byte_timeout" {
			t.Fatalf("200 后正文慢应返回 504 + upstream_first_byte_timeout, got code=%d body=%s", code, body)
		}
		if elapsed > 1900*time.Millisecond {
			t.Fatalf("正文首字节超时未及时触发: %v", elapsed)
		}
	})
}

func TestP15LLMGWExplicitTimeoutAndDisabledAndHealthyLongStream(t *testing.T) {
	// 1.2s 才发响应头: FirstTokenTimeoutSec=1 拒绝 (504), FirstTokenTimeoutSec=-1 显式关闭则放行 (200)。
	slowHeaders := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(1200 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"message_start\"}\n\ndata: {\"type\":\"message_stop\"}\n\n"))
	}))
	defer slowHeaders.Close()

	gwOn := p15NewLLMGW(t, slowHeaders.URL, func(r *Route) { r.FirstTokenTimeoutSec = 1 })
	codeOn, _, _ := p15LLMGWSendStream(t, gwOn.URL)
	if codeOn != http.StatusGatewayTimeout {
		t.Fatalf("1s 阈值下 1.2s 响应头应超时, got %d", codeOn)
	}

	gwOff := p15NewLLMGW(t, slowHeaders.URL, func(r *Route) { r.FirstTokenTimeoutSec = -1 })
	codeOff, bodyOff, _ := p15LLMGWSendStream(t, gwOff.URL)
	if codeOff != http.StatusOK || !bytes.Contains(bodyOff, []byte("message_stop")) {
		t.Fatalf("FirstTokenTimeoutSec=-1 显式关闭时不应超时: code=%d body=%s", codeOff, bodyOff)
	}

	// 健康长流: 首块立即返回 (1s 预算通过), 后续分片耗时 > 首字节预算也不被掐断且预读字节零丢失。
	part1 := "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"前半\"}}\n\n"
	part2 := "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"后半\"}}\n\n"
	longStream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(part1))
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		time.Sleep(1500 * time.Millisecond) // 超过 1s 首字节预算, 但首块已拿到
		_, _ = w.Write([]byte(part2))
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
	}))
	defer longStream.Close()

	gwStream := p15NewLLMGW(t, longStream.URL, func(r *Route) { r.FirstTokenTimeoutSec = 1 })
	codeS, bodyS, _ := p15LLMGWSendStream(t, gwStream.URL)
	if codeS != http.StatusOK || string(bodyS) != part1+part2 {
		t.Fatalf("健康长流应完整透传且首块字节不丢:\ncode=%d\ngot=%q\nwant=%q", codeS, bodyS, part1+part2)
	}
}
