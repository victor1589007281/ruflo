package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/anthropic/claude-go/pkg/types"
)

// 抽帧策略参数。目标是最小代价覆盖时序语义:
//   - 约每 1.5s 一帧, 最少 4 帧 (短动画仍能看出起止), 最多 32 帧 (长视频不爆炸);
//   - 长边 768px: 标题/UI 文字仍可读, 单帧 ~15-20KB (q:v 4 JPEG), 32 帧 ~0.5MB;
//   - 单次 ffmpeg 滤镜抽取 (fps + scale), 比逐帧 -ss 多次拉起进程快约 3 倍。
//
// 结果按「视频内容 sha256 + 参数」缓存在系统临时目录, 同一文件重复请求零开销。
const (
	videoCacheVersion = "v1"
	videoMaxEdge      = 768
	videoJPEGQuality  = 4
	videoMinFrames    = 4
	videoMaxFrames    = 32
	videoFrameEvery   = 1.5 // 秒/帧
	videoJPEGMedia    = "image/jpeg"
)

type videoFramesMeta struct {
	Duration float64   `json:"duration"`
	Width    int       `json:"width"`
	Height   int       `json:"height"`
	Count    int       `json:"count"`
	Times    []float64 `json:"times"`
}

type videoPlan struct {
	hasVideo    bool
	mode        string // native | frames | none
	forceOpenAI bool   // opencode anthropic 原生视频 → 走 chat/completions 翻译 (video_url)
	framesInfo  string // 日志摘要
}

// normalizeVideoMode 归一 config 标注。空值保守视为 "none" (未标注不支持),
// 与 webapp modelCapabilities.ts 同一哲学: 明确报错好过静默丢视频。
func normalizeVideoMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "native":
		return "native"
	case "frames":
		return "frames"
	case "none":
		return "none"
	default:
		return "none"
	}
}

func contentBlocks(raw json.RawMessage) ([]types.ContentBlock, bool) {
	var blocks []types.ContentBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return nil, false
	}
	return blocks, true
}

// videoBlockCount 统计 user 消息里的 video 块数 (assistant 历史不参与)。
func videoBlockCount(messages []types.APIMessage) int {
	n := 0
	for _, m := range messages {
		if m.Role != "user" {
			continue
		}
		blocks, ok := contentBlocks(m.Content)
		if !ok {
			continue
		}
		for _, b := range blocks {
			if b.Type == types.ContentBlockVideo {
				n++
			}
		}
	}
	return n
}

// resolveVideoPlan 按模型标注决定视频块走原生透传 / 抽帧 / 拒绝。
// 返回的 plan 若 forceOpenAI=true, 调用方把出站 protocol 改成 openai 并由
// pkg/api 把 video 块翻译成 video_url (实测 opencode chat/completions 接受)。
func resolveVideoPlan(videoField, transport, alias string, opencode bool, videoCount int) (videoPlan, error) {
	if videoCount == 0 {
		return videoPlan{}, nil
	}
	mode := normalizeVideoMode(videoField)
	plan := videoPlan{hasVideo: true, mode: mode}
	switch mode {
	case "none":
		return plan, fmt.Errorf("模型 %s 未标注/不支持视频输入 (网关 config 标注 video 应为 native 或 frames)", alias)
	case "frames":
		return plan, nil
	case "native":
		if transport == "" || transport == "anthropic" {
			if opencode {
				// opencode 的 Anthropic /messages 会 400 "content type video requires
				// a native Anthropic Messages target", 但同账户 chat/completions 接受
				// video_url data URL。视频请求改走 openai 翻译, 其余请求仍透传。
				plan.forceOpenAI = true
			}
			return plan, nil
		}
		if transport == "openai" {
			return plan, nil
		}
		// openai-responses 没有验证过的原生 video 块承载, 退回抽帧 (模型本身
		// vision=true 时图片路径必然可用), 好过把视频块丢给上游换 400。
		plan.mode = "frames"
		return plan, nil
	default:
		return plan, fmt.Errorf("模型 %s 的 video 标注 %q 非法 (应为 native/frames/none)", alias, videoField)
	}
}

// applyVideoFrames 把所有 user video 块原地替换成「时间戳 + 图像」有序序列。
// 返回替换后的 messages 与摘要信息; 未变更时 changed=false。
func applyVideoFrames(messages []types.APIMessage) ([]types.APIMessage, bool, string, error) {
	videoCount := 0
	for _, m := range messages {
		if m.Role != "user" {
			continue
		}
		blocks, ok := contentBlocks(m.Content)
		if !ok {
			continue
		}
		for _, b := range blocks {
			if b.Type == types.ContentBlockVideo {
				videoCount++
			}
		}
	}
	if videoCount == 0 {
		return messages, false, "", nil
	}
	// 多视频共享 32 帧总预算, 每个视频至少 4 帧 (总帧数优先跟随预算)。
	perVideo := videoMaxFrames
	if videoCount > 1 {
		perVideo = videoMaxFrames / videoCount
		if perVideo < videoMinFrames {
			perVideo = videoMinFrames
		}
	}

	out := make([]types.APIMessage, 0, len(messages))
	summary := make([]string, 0, videoCount)
	videoIdx := 0
	for _, m := range messages {
		if m.Role != "user" {
			out = append(out, m)
			continue
		}
		blocks, ok := contentBlocks(m.Content)
		if !ok {
			out = append(out, m)
			continue
		}
		changed := false
		newBlocks := make([]json.RawMessage, 0, len(blocks)+perVideo*2)
		for _, b := range blocks {
			if b.Type != types.ContentBlockVideo {
				raw, err := json.Marshal(b)
				if err != nil {
					return nil, false, "", err
				}
				newBlocks = append(newBlocks, raw)
				continue
			}
			changed = true
			videoIdx++
			meta, frames, err := extractVideoFrames(b.Source, perVideo)
			if err != nil {
				return nil, false, "", fmt.Errorf("视频 #%d 抽帧失败: %w", videoIdx, err)
			}
			header := fmt.Sprintf("[视频输入 %d/%d：共 %d 帧，时长 %s，原始分辨率 %dx%d；帧按时间顺序排列，每帧前的时间戳为该帧在视频中的位置，请结合时序理解画面变化]",
				videoIdx, videoCount, meta.Count, formatVideoTime(meta.Duration), meta.Width, meta.Height)
			hraw, _ := json.Marshal(types.ContentBlock{Type: types.ContentBlockText, Text: header})
			newBlocks = append(newBlocks, hraw)
			for i, jpg := range frames {
				ts := meta.Times[i]
				traw, _ := json.Marshal(types.ContentBlock{
					Type: types.ContentBlockText,
					Text: fmt.Sprintf("[帧 %d/%d @ %s]", i+1, meta.Count, formatVideoTime(ts)),
				})
				braw, _ := json.Marshal(types.ContentBlock{
					Type: types.ContentBlockImage,
					Source: &types.MediaSource{
						Type:      "base64",
						MediaType: videoJPEGMedia,
						Data:      base64.StdEncoding.EncodeToString(jpg),
					},
				})
				newBlocks = append(newBlocks, traw, braw)
			}
			summary = append(summary, fmt.Sprintf("#%d=%d帧/%s", videoIdx, meta.Count, formatVideoTime(meta.Duration)))
		}
		if !changed {
			out = append(out, m)
			continue
		}
		rawArr, err := json.Marshal(newBlocks)
		if err != nil {
			return nil, false, "", err
		}
		out = append(out, types.APIMessage{Role: m.Role, Content: rawArr})
	}
	return out, true, strings.Join(summary, ","), nil
}

// replaceBodyMessages 用新的 messages 替换原始请求体里的数组, 其余字段逐字保留。
func replaceBodyMessages(body []byte, messages []types.APIMessage) ([]byte, error) {
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(messages)
	if err != nil {
		return nil, err
	}
	root["messages"] = raw
	return json.Marshal(root)
}

func formatVideoTime(sec float64) string {
	if sec < 0 {
		sec = 0
	}
	ms := int(math.Round(sec * 1000))
	h := ms / 3600000
	ms %= 3600000
	m := ms / 60000
	ms %= 60000
	s := ms / 1000
	ms %= 1000
	if h > 0 {
		return fmt.Sprintf("%02d:%02d:%02d.%03d", h, m, s, ms)
	}
	return fmt.Sprintf("%02d:%02d.%03d", m, s, ms)
}

func videoCacheRoot() string {
	if d := os.Getenv("CLAUDE_GO_VIDEO_CACHE_DIR"); strings.TrimSpace(d) != "" {
		return d
	}
	return filepath.Join(os.TempDir(), "claude-go-video-cache")
}

// extractVideoFrames 把 video source 解码后抽帧并缓存。返回帧元数据与 JPEG 字节序列。
func extractVideoFrames(src *types.MediaSource, maxFrames int) (*videoFramesMeta, [][]byte, error) {
	if src == nil || src.Type != "base64" || src.Data == "" {
		return nil, nil, fmt.Errorf("仅支持 base64 视频 (type=base64 + data)")
	}
	data, err := base64.StdEncoding.DecodeString(src.Data)
	if err != nil {
		return nil, nil, fmt.Errorf("视频 base64 解码失败: %w", err)
	}
	if len(data) == 0 {
		return nil, nil, fmt.Errorf("视频数据为空")
	}
	if maxFrames < videoMinFrames {
		maxFrames = videoMinFrames
	}
	if maxFrames > videoMaxFrames {
		maxFrames = videoMaxFrames
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return nil, nil, fmt.Errorf("网关缺少 ffmpeg, 无法抽帧: %w", err)
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		return nil, nil, fmt.Errorf("网关缺少 ffprobe, 无法抽帧: %w", err)
	}

	tmp, err := os.MkdirTemp("", "claude-go-video-in-*")
	if err != nil {
		return nil, nil, err
	}
	defer os.RemoveAll(tmp)
	ext := videoExtForMIME(src.MediaType)
	inPath := filepath.Join(tmp, "input"+ext)
	if err := os.WriteFile(inPath, data, 0600); err != nil {
		return nil, nil, err
	}

	dur, width, height, err := probeVideo(inPath)
	if err != nil {
		return nil, nil, err
	}
	if dur <= 0 {
		return nil, nil, fmt.Errorf("无法读取视频时长")
	}
	frames := int(math.Ceil(dur / videoFrameEvery))
	if frames < videoMinFrames {
		frames = videoMinFrames
	}
	if frames > maxFrames {
		frames = maxFrames
	}

	sum := sha256.Sum256(data)
	key := fmt.Sprintf("%s_%s_%d_%d_%d", videoCacheVersion, hex.EncodeToString(sum[:16]), frames, videoMaxEdge, videoJPEGQuality)
	cacheDir := filepath.Join(videoCacheRoot(), key)
	metaPath := filepath.Join(cacheDir, "meta.json")

	// 命中缓存: 直接读 meta + 帧文件。
	if meta, framesData, err := loadCachedFrames(cacheDir, metaPath); err == nil {
		return meta, framesData, nil
	}
	if err := os.MkdirAll(videoCacheRoot(), 0755); err != nil {
		return nil, nil, err
	}

	outDir, err := os.MkdirTemp(videoCacheRoot(), key+".tmp-*")
	if err != nil {
		return nil, nil, err
	}
	defer os.RemoveAll(outDir)

	fps := float64(frames) / dur
	// 单次滤镜抽取: fps + 等比缩到长边 ≤768。fps_mode vfr 保留按时间均匀的帧。
	vf := fmt.Sprintf("fps=%.6f,scale='min(%d,iw)':'min(%d,ih)':force_original_aspect_ratio=decrease", fps, videoMaxEdge, videoMaxEdge)
	cmd := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-i", inPath, "-vf", vf, "-q:v", strconv.Itoa(videoJPEGQuality), "-fps_mode", "vfr",
		filepath.Join(outDir, "frame_%03d.jpg"))
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, nil, fmt.Errorf("ffmpeg 抽帧失败: %w (%s)", err, strings.TrimSpace(string(out)))
	}
	entries, err := os.ReadDir(outDir)
	if err != nil {
		return nil, nil, err
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".jpg") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	if len(names) == 0 {
		return nil, nil, fmt.Errorf("ffmpeg 未产出任何帧")
	}
	meta := &videoFramesMeta{
		Duration: dur, Width: width, Height: height, Count: len(names),
		Times: make([]float64, len(names)),
	}
	for i := range names {
		// fps 滤镜第 i 帧的时间位置 ≈ i / fps = i * duration / requestedFrames。
		// 用实际请求 fps 反算比 i*duration/actualCount 更贴近采样点。
		t := float64(i) / fps
		if t > dur {
			t = dur
		}
		meta.Times[i] = t
	}
	metaBytes, _ := json.Marshal(meta)
	if err := os.WriteFile(filepath.Join(outDir, "meta.json"), metaBytes, 0644); err != nil {
		return nil, nil, err
	}

	// 原子发布: 若并发请求已发布同一 key, 直接使用已存在的结果。
	if err := os.Rename(outDir, cacheDir); err != nil {
		if m, f, lerr := loadCachedFrames(cacheDir, metaPath); lerr == nil {
			return m, f, nil
		}
		return nil, nil, err
	}
	framesData := make([][]byte, 0, len(names))
	for _, n := range names {
		b, err := os.ReadFile(filepath.Join(cacheDir, n))
		if err != nil {
			return nil, nil, err
		}
		framesData = append(framesData, b)
	}
	return meta, framesData, nil
}

func loadCachedFrames(cacheDir, metaPath string) (*videoFramesMeta, [][]byte, error) {
	mb, err := os.ReadFile(metaPath)
	if err != nil {
		return nil, nil, err
	}
	var meta videoFramesMeta
	if err := json.Unmarshal(mb, &meta); err != nil {
		return nil, nil, err
	}
	if meta.Count <= 0 || len(meta.Times) != meta.Count {
		return nil, nil, fmt.Errorf("缓存 meta 不完整")
	}
	frames := make([][]byte, 0, meta.Count)
	for i := 1; i <= meta.Count; i++ {
		b, err := os.ReadFile(filepath.Join(cacheDir, fmt.Sprintf("frame_%03d.jpg", i)))
		if err != nil {
			return nil, nil, err
		}
		frames = append(frames, b)
	}
	return &meta, frames, nil
}

func probeVideo(path string) (duration float64, width, height int, err error) {
	cmd := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "format=duration:stream=width,height,duration", "-of", "json", path)
	out, err := cmd.Output()
	if err != nil {
		return 0, 0, 0, fmt.Errorf("ffprobe 读取失败: %w", err)
	}
	var probe struct {
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
		Streams []struct {
			Width    int    `json:"width"`
			Height   int    `json:"height"`
			Duration string `json:"duration"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(out, &probe); err != nil {
		return 0, 0, 0, fmt.Errorf("ffprobe 输出解析失败: %w", err)
	}
	if len(probe.Streams) == 0 {
		return 0, 0, 0, fmt.Errorf("文件中没有视频流")
	}
	width = probe.Streams[0].Width
	height = probe.Streams[0].Height
	duration, _ = strconv.ParseFloat(probe.Format.Duration, 64)
	if duration <= 0 {
		duration, _ = strconv.ParseFloat(probe.Streams[0].Duration, 64)
	}
	return duration, width, height, nil
}

func videoExtForMIME(mt string) string {
	switch strings.ToLower(strings.TrimSpace(mt)) {
	case "video/webm":
		return ".webm"
	case "video/quicktime", "video/mov":
		return ".mov"
	case "video/x-msvideo", "video/avi":
		return ".avi"
	case "video/x-matroska":
		return ".mkv"
	case "video/mpeg", "video/mpg":
		return ".mpeg"
	case "video/3gpp":
		return ".3gp"
	default:
		return ".mp4"
	}
}
