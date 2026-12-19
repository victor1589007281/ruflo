package main

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/types"
)

func TestResolveVideoPlan(t *testing.T) {
	cases := []struct {
		name       string
		video      string
		transport  string
		opencode   bool
		wantMode   string
		wantOpenAI bool
		wantErr    bool
	}{
		{name: "none", video: "", transport: "anthropic", wantMode: "none", wantErr: true},
		{name: "explicit none", video: "none", transport: "anthropic", wantMode: "none", wantErr: true},
		{name: "kimi native passthrough", video: "native", transport: "anthropic", wantMode: "native"},
		{name: "opencode native switches wire", video: "native", transport: "anthropic", opencode: true, wantMode: "native", wantOpenAI: true},
		{name: "openai native", video: "native", transport: "openai", wantMode: "native"},
		{name: "responses falls back frames", video: "native", transport: "openai-responses", wantMode: "frames"},
		{name: "frames", video: "frames", transport: "anthropic", wantMode: "frames"},
		{name: "bad annotation", video: "auto", transport: "anthropic", wantErr: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			plan, err := resolveVideoPlan(c.video, c.transport, "test:model", c.opencode, 1)
			if c.wantErr {
				if err == nil {
					t.Fatalf("expected error, got plan %+v", plan)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if plan.mode != c.wantMode || plan.forceOpenAI != c.wantOpenAI {
				t.Fatalf("got mode=%q forceOpenAI=%v, want mode=%q forceOpenAI=%v", plan.mode, plan.forceOpenAI, c.wantMode, c.wantOpenAI)
			}
		})
	}
}

// TestApplyVideoFramesExtractOrdered: 用 ffmpeg 生成 1s 测试视频, 验证抽帧替换成
// 「时间戳 text + image」有序块, 且数量/时间戳单调。
func TestApplyVideoFramesExtractOrdered(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	dir := t.TempDir()
	t.Setenv("CLAUDE_GO_VIDEO_CACHE_DIR", filepath.Join(dir, "cache"))
	videoPath := filepath.Join(dir, "probe.mp4")
	cmd := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi",
		"-i", "color=c=red:s=320x240:d=1:r=10", "-pix_fmt", "yuv420p", videoPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("cannot create probe video: %v %s", err, out)
	}
	data, err := os.ReadFile(videoPath)
	if err != nil {
		t.Fatal(err)
	}
	msgs := []types.APIMessage{{
		Role: "user",
		Content: json.RawMessage(`[{"type":"text","text":"describe"},{"type":"video","source":{"type":"base64","media_type":"video/mp4","data":"` +
			base64.StdEncoding.EncodeToString(data) + `"}}]`),
	}}
	out, changed, summary, err := applyVideoFrames(msgs)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("expected changed=true")
	}
	if summary == "" {
		t.Fatal("expected summary")
	}
	var blocks []types.ContentBlock
	if err := json.Unmarshal(out[0].Content, &blocks); err != nil {
		t.Fatal(err)
	}
	// text("describe") + header + N*(timestamp + jpeg)
	if len(blocks) < 2+videoMinFrames*2 {
		t.Fatalf("too few blocks: %d", len(blocks))
	}
	var lastTS float64
	frames := 0
	for i := 1; i < len(blocks); i++ {
		if blocks[i].Type == types.ContentBlockImage {
			frames++
			if blocks[i].Source == nil || blocks[i].Source.MediaType != "image/jpeg" || blocks[i].Source.Data == "" {
				t.Fatalf("bad image block at %d: %+v", i, blocks[i])
			}
			if i == 0 || blocks[i-1].Type != types.ContentBlockText || !strings.Contains(blocks[i-1].Text, "@") {
				t.Fatalf("image block %d not preceded by timestamp text: %+v", i, blocks[i-1])
			}
			ts, err := parseTimestampLabel(blocks[i-1].Text)
			if err != nil {
				t.Fatalf("bad timestamp label %q: %v", blocks[i-1].Text, err)
			}
			if ts < lastTS {
				t.Fatalf("timestamps not monotonic: %v < %v", ts, lastTS)
			}
			lastTS = ts
		}
	}
	if frames < videoMinFrames {
		t.Fatalf("expected >=%d frames, got %d", videoMinFrames, frames)
	}

	// 第二次命中缓存, 结果一致。
	out2, _, _, err := applyVideoFrames(msgs)
	if err != nil {
		t.Fatal(err)
	}
	if string(out2[0].Content) != string(out[0].Content) {
		t.Fatal("cached extraction differs")
	}
}

func parseTimestampLabel(s string) (float64, error) {
	// [帧 1/4 @ 00:00.000]
	at := strings.LastIndex(s, "@")
	if at < 0 {
		return 0, os.ErrInvalid
	}
	part := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s[at+1:]), "]"))
	parts := strings.Split(part, ":")
	if len(parts) != 2 {
		return 0, os.ErrInvalid
	}
	m, err := strconv.Atoi(parts[0])
	if err != nil {
		return 0, err
	}
	sec, err := strconv.ParseFloat(parts[1], 64)
	if err != nil {
		return 0, err
	}
	return float64(m*60) + sec, nil
}
