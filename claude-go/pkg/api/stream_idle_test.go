package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/types"
)

func TestEffectiveStreamIdleTimeout(t *testing.T) {
	c := &Client{}
	if c.effectiveStreamIdleTimeout() != DefaultStreamIdleTimeout {
		t.Fatalf("zero should map to default %v, got %v", DefaultStreamIdleTimeout, c.effectiveStreamIdleTimeout())
	}
	c.StreamIdleTimeout = -1
	if c.effectiveStreamIdleTimeout() != 0 {
		t.Fatal("negative should disable idle timeout")
	}
	c.StreamIdleTimeout = 5 * time.Second
	if c.effectiveStreamIdleTimeout() != 5*time.Second {
		t.Fatal("explicit override ignored")
	}
}

func TestStreamMessageInterChunkIdleTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		// 先正常发首字节与部分正文帧（首字节闸就此失效），然后彻底静默。
		fmt.Fprint(w, "data: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"m\",\"usage\":{\"input_tokens\":3}}}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		fmt.Fprint(w, "data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hello\"}}\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "k", "m")
	c.Client = srv.Client()
	c.RetryCount = -1
	c.StreamIdleTimeout = 200 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()
	start := time.Now()
	evCh, errCh := c.StreamMessage(ctx, []types.APIMessage{{Role: "user", Content: json.RawMessage(`[{"type":"text","text":"hi"}]`)}}, nil, nil, 32)
	for range evCh {
	}
	var gotErr error
	for err := range errCh {
		if err != nil {
			gotErr = err
		}
	}
	elapsed := time.Since(start)
	if gotErr == nil {
		// idle 超时也可能被首字节阶段/外层包装为断流错误，但必须按时返回且不能 6s 超时假成功。
		t.Fatalf(" stalled SSE stream should return error within idle budget, got nil after %v", elapsed)
	}
	if errors.Is(gotErr, ErrStreamIdleTimeout) || elapsed < 4*time.Second {
		// 快于 5s 服务端自然收尾即说明看门狗提前断开了静默流（或返回了 ErrStreamIdleTimeout）。
		return
	}
	t.Fatalf("idle watchdog did not fire before server natural end: elapsed=%v err=%v", elapsed, gotErr)
}
