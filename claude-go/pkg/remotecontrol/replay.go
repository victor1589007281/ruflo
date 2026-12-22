package remotecontrol

import (
	"sort"
	"time"
)

// replayPlan 是纯函数回放规划结果：frames 为按序发送的回放序列（含 Synthetic rc_gap），from 为请求游标。
type replayPlan struct {
	frames []Frame
	from   uint64
}

// planReplay 合并 ring 与磁盘尾，对游标之后到当前水位之间的窗口做超龄裁剪、去重与空洞标注。
// 合成帧 Seq=0，调用方发送时不得推进投递游标。
func planReplay(ring []Frame, tail []Frame, after *uint64, now time.Time, maxAge time.Duration, currentSeq uint64) replayPlan {
	if after == nil {
		return replayPlan{frames: nil, from: currentSeq}
	}
	from := *after
	plan := replayPlan{frames: []Frame{}, from: from}
	if from >= currentSeq {
		return plan
	}

	bySeq := make(map[uint64]Frame)
	add := func(frames []Frame) {
		for _, f := range frames {
			if f.IsSynthetic() || f.Seq <= from || f.Seq > currentSeq {
				continue
			}
			bySeq[f.Seq] = f
		}
	}
	// 先 tail 后 ring，重叠 seq 以 ring 内副本优先且只保留一份。
	add(tail)
	add(ring)
	if len(bySeq) == 0 {
		return plan
	}

	ordered := make([]Frame, 0, len(bySeq))
	for _, f := range bySeq {
		ordered = append(ordered, f)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Seq < ordered[j].Seq })

	isStale := func(f Frame) bool {
		return maxAge > 0 && !f.At.IsZero() && now.Sub(f.At) > maxAge
	}

	cursor := from
	staleOpen := false
	staleCount := 0
	staleFirst := uint64(0)
	staleLast := uint64(0)
	flushStale := func() {
		if !staleOpen {
			return
		}
		plan.frames = append(plan.frames, NewSyntheticFrame(SyntheticRCGap, map[string]any{
			"from":    staleFirst,
			"to":      staleLast,
			"missing": staleCount,
			"stale":   true,
		}))
		cursor = staleLast
		staleOpen = false
		staleCount = 0
		staleFirst = 0
		staleLast = 0
	}

	for _, f := range ordered {
		if isStale(f) {
			if !staleOpen {
				staleOpen = true
				staleFirst = f.Seq
			}
			staleCount++
			staleLast = f.Seq
			continue
		}
		flushStale()
		if f.Seq <= cursor {
			continue
		}
		expected := cursor + 1
		if f.Seq > expected {
			plan.frames = append(plan.frames, NewSyntheticFrame(SyntheticRCGap, map[string]any{
				"from":    expected,
				"to":      f.Seq - 1,
				"missing": f.Seq - expected,
			}))
		}
		plan.frames = append(plan.frames, f)
		cursor = f.Seq
	}
	flushStale()
	return plan
}
