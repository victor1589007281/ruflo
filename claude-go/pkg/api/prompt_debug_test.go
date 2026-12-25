package api

import (
	"os"
	"path/filepath"
	"testing"
)

// prompt_debug_test.go — PromptDebug 开关与采样率边界单测（纯本地 t.TempDir()，无网络）。

func TestPromptDebugDisabledNeverWrites(t *testing.T) {
	rates := []float64{0, -1, 0.5, 1}
	for _, rate := range rates {
		dir := filepath.Join(t.TempDir(), "pd-disabled")
		c := &Client{
			PromptDebugEnabled:    false,
			PromptDebugDir:        dir,
			PromptDebugSampleRate: rate,
		}
		cap := c.newPromptDebugCapture("messages", false)
		if cap != nil {
			t.Fatalf("rate=%v: PromptDebugEnabled=false 时 newPromptDebugCapture 应返回 nil, got %+v", rate, cap)
		}
		// nil capture 方法全部 nil-safe
		cap.addAttempt(1, "http://127.0.0.1:1/v1/messages", "fake", []byte(`{"model":"fake"}`))
		cap.addStreamEvent(`{"type":"message_stop"}`)
		cap.setResponse(500, []byte(`{"error":"boom"}`))
		// 即使失败样本强制落盘规则 + SampleRate=0 全采样也不能写
		cap.finish(c, LLMCallRecord{Model: "fake", Status: "error", ErrorMessage: "boom"}, "boom")
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			entries, _ := os.ReadDir(dir)
			t.Fatalf("rate=%v: PromptDebugEnabled=false 不应创建目录/写文件 (statErr=%v, entries=%v)", rate, err, entries)
		}
	}
}

func TestPromptDebugEnabledSampleRateSemantics(t *testing.T) {
	// rate <= 0 或 >= 1 → 全量采样（含默认零值 0 与负数）
	for _, rate := range []float64{0, -0.5, 1, 2} {
		dir := t.TempDir()
		c := &Client{PromptDebugEnabled: true, PromptDebugDir: dir, PromptDebugSampleRate: rate}
		cap := c.newPromptDebugCapture("messages", false)
		if cap == nil || !cap.sampled {
			t.Fatalf("rate=%v 应全量采样 (sampled=true): %+v", rate, cap)
		}
		cap.addAttempt(1, "http://127.0.0.1:1/v1/messages", "fake", []byte(`{"model":"fake"}`))
		cap.setResponse(200, []byte(`{"ok":true}`))
		cap.finish(c, LLMCallRecord{Model: "fake", Status: "success"}, "")
		files, _ := filepath.Glob(filepath.Join(dir, "*.json"))
		if len(files) != 1 {
			t.Fatalf("rate=%v 全量采样正常请求应落 1 个文件, 实得 %d", rate, len(files))
		}
	}

	// 0 < rate < 1 且 threshold 量化后为 0（如 0.00001）：正常成功请求不抽样落盘，失败请求强制落盘
	{
		dir := t.TempDir()
		c := &Client{PromptDebugEnabled: true, PromptDebugDir: dir, PromptDebugSampleRate: 0.00001}
		for i := 0; i < 5; i++ {
			cap := c.newPromptDebugCapture("messages", false)
			if cap == nil || cap.sampled {
				t.Fatalf("rate=0.00001 threshold=0 时正常请求不应命中采样: %+v", cap)
			}
			cap.finish(c, LLMCallRecord{Model: "fake", Status: "success"}, "")
		}
		if files, _ := filepath.Glob(filepath.Join(dir, "*.json")); len(files) != 0 {
			t.Fatalf("未命中采样的成功请求不应落盘, 实得 %d 个", len(files))
		}
		// 失败请求不丢
		fcap := c.newPromptDebugCapture("messages", false)
		fcap.finish(c, LLMCallRecord{Model: "fake", Status: "error", ErrorMessage: "timeout"}, "timeout")
		if files, _ := filepath.Glob(filepath.Join(dir, "*.json")); len(files) != 1 {
			t.Fatalf("失败请求应强制落盘 1 个文件, 实得 %d", len(files))
		}
	}
}

func TestPromptDebugMidFlightDisableStopsFinishWrite(t *testing.T) {
	dir := t.TempDir()
	c := &Client{PromptDebugEnabled: true, PromptDebugDir: dir}
	cap := c.newPromptDebugCapture("messages", true)
	if cap == nil {
		t.Fatal("开启时应返回 capture")
	}
	// 请求进行中热同步把 PromptDebugEnabled 关掉 → 已在内存的 capture 也不再写盘
	c.PromptDebugEnabled = false
	cap.addAttempt(1, "http://127.0.0.1:1/v1/messages", "fake", []byte(`{}`))
	cap.finish(c, LLMCallRecord{Model: "fake", Status: "success"}, "")
	if files, _ := filepath.Glob(filepath.Join(dir, "*.json")); len(files) != 0 {
		t.Fatalf("运行期关闭后 finish 不应写文件, 实得 %d 个", len(files))
	}
}
