package remotecontrol

import (
	"strings"
	"testing"
	"time"
)

type wp2ReplayExpect struct {
	synthetic bool
	seq       uint64
	from      uint64
	to        uint64
	missing   uint64
	stale     bool
}

func wp2ReplayFrames(seqs []uint64, at time.Time) []Frame {
	out := make([]Frame, 0, len(seqs))
	for _, seq := range seqs {
		out = append(out, NewMsgFrame(seq, "text_delta", map[string]any{"seqTag": seq}, at))
	}
	return out
}

func wp2SeqRange(a, b uint64) []uint64 {
	var out []uint64
	for i := a; i <= b; i++ {
		out = append(out, i)
	}
	return out
}

func wp2UintFromMsg(m map[string]any, key string) (uint64, bool) {
	v, ok := m[key]
	if !ok {
		return 0, false
	}
	switch n := v.(type) {
	case uint64:
		return n, true
	case int:
		return uint64(n), n >= 0
	case float64:
		return uint64(n), n >= 0
	default:
		return 0, false
	}
}

func TestWP2ReplayTableDriven(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	freshAt := now.Add(-time.Minute)
	staleAt := now.Add(-10 * time.Minute)
	maxAge := 5 * time.Minute

	normalExpect := func(seqs ...uint64) []wp2ReplayExpect {
		out := make([]wp2ReplayExpect, 0, len(seqs))
		for _, s := range seqs {
			out = append(out, wp2ReplayExpect{seq: s})
		}
		return out
	}

	cases := []struct {
		name       string
		ring       []Frame
		tail       []Frame
		after      *uint64
		currentSeq uint64
		want       []wp2ReplayExpect
	}{
		{
			name:  "nil after means live tail only",
			ring:  wp2ReplayFrames([]uint64{1, 2, 3}, freshAt),
			after: nil, currentSeq: 3,
			want: nil,
		},
		{
			name:  "after at ring first seq lower boundary",
			ring:  wp2ReplayFrames([]uint64{10, 11, 12, 13}, freshAt),
			after: wp2U64(10), currentSeq: 13,
			want: normalExpect(11, 12, 13),
		},
		{
			name:  "after zero from beginning",
			ring:  wp2ReplayFrames([]uint64{1, 2, 3}, freshAt),
			after: wp2U64(0), currentSeq: 3,
			want: normalExpect(1, 2, 3),
		},
		{
			name:  "after equals currentSeq",
			ring:  wp2ReplayFrames([]uint64{1, 2, 3}, freshAt),
			after: wp2U64(3), currentSeq: 3,
			want: nil,
		},
		{
			name:  "after greater than currentSeq future cursor",
			ring:  wp2ReplayFrames([]uint64{1, 2, 3}, freshAt),
			after: wp2U64(99), currentSeq: 3,
			want: nil,
		},
		{
			name:  "after before ring uses tail disk frames",
			ring:  wp2ReplayFrames(wp2SeqRange(50, 60), freshAt),
			tail:  wp2ReplayFrames(wp2SeqRange(30, 60), freshAt),
			after: wp2U64(35), currentSeq: 60,
			want: normalExpect(wp2SeqRange(36, 60)...),
		},
		{
			name:  "missing head emits hole rc_gap with from to missing",
			ring:  wp2ReplayFrames(wp2SeqRange(50, 53), freshAt),
			tail:  wp2ReplayFrames(wp2SeqRange(48, 53), freshAt),
			after: wp2U64(40), currentSeq: 53,
			want: append([]wp2ReplayExpect{
				{synthetic: true, from: 41, to: 47, missing: 7},
			}, normalExpect(wp2SeqRange(48, 53)...)...),
		},
		{
			name:  "ring hole filled by tail produces no gap",
			ring:  wp2ReplayFrames([]uint64{1, 2, 5, 6}, freshAt),
			tail:  wp2ReplayFrames([]uint64{1, 2, 3, 4, 5, 6}, freshAt),
			after: wp2U64(0), currentSeq: 6,
			want: normalExpect(1, 2, 3, 4, 5, 6),
		},
		{
			name:  "ring hole not in tail emits middle rc_gap",
			ring:  wp2ReplayFrames([]uint64{1, 2, 5, 6}, freshAt),
			tail:  wp2ReplayFrames([]uint64{1, 2}, freshAt),
			after: wp2U64(0), currentSeq: 6,
			want: []wp2ReplayExpect{
				{seq: 1}, {seq: 2},
				{synthetic: true, from: 3, to: 4, missing: 2},
				{seq: 5}, {seq: 6},
			},
		},
		{
			name:  "overlap ring and tail deduplicated",
			ring:  wp2ReplayFrames([]uint64{8, 9, 10}, freshAt),
			tail:  wp2ReplayFrames([]uint64{5, 6, 7, 8, 9}, freshAt),
			after: wp2U64(4), currentSeq: 10,
			want: normalExpect(5, 6, 7, 8, 9, 10),
		},
		{
			name: "partial stale frames emit only stale synthetic gap at batch positions",
			ring: []Frame{
				NewMsgFrame(11, "turn_start", nil, staleAt),
				NewMsgFrame(12, "text_delta", nil, staleAt),
				NewMsgFrame(13, "text_delta", nil, freshAt),
				NewMsgFrame(14, "tool_start", nil, staleAt),
				NewMsgFrame(15, "turn_done", nil, freshAt),
			},
			after: wp2U64(10), currentSeq: 15,
			want: []wp2ReplayExpect{
				{synthetic: true, from: 11, to: 12, missing: 2, stale: true},
				{seq: 13},
				{synthetic: true, from: 14, to: 14, missing: 1, stale: true},
				{seq: 15},
			},
		},
		{
			name: "all frames stale emits one stale gap and no normal frames",
			ring: []Frame{
				NewMsgFrame(11, "text_delta", nil, staleAt),
				NewMsgFrame(12, "text_delta", nil, staleAt),
				NewMsgFrame(13, "text_delta", nil, staleAt),
			},
			after: wp2U64(10), currentSeq: 13,
			want: []wp2ReplayExpect{{synthetic: true, from: 11, to: 13, missing: 3, stale: true}},
		},
		{
			name: "stale boundary at exact maxAge is not stale",
			ring: []Frame{
				NewMsgFrame(11, "text_delta", nil, now.Add(-maxAge)),
			},
			after: wp2U64(10), currentSeq: 11,
			want: normalExpect(11),
		},
		{
			name:  "extreme lag with large missing span",
			ring:  wp2ReplayFrames([]uint64{90, 100}, freshAt),
			after: wp2U64(5), currentSeq: 100,
			want: []wp2ReplayExpect{
				{synthetic: true, from: 6, to: 89, missing: 84},
				{seq: 90},
				{synthetic: true, from: 91, to: 99, missing: 9},
				{seq: 100},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := planReplay(tc.ring, tc.tail, tc.after, now, maxAge, tc.currentSeq)
			if tc.after != nil && plan.from != *tc.after {
				t.Fatalf("plan.from = %d, want %d", plan.from, *tc.after)
			}
			if len(plan.frames) != len(tc.want) {
				t.Fatalf("got %d replay frames, want %d: %+v", len(plan.frames), len(tc.want), plan.frames)
			}
			for i, exp := range tc.want {
				f := plan.frames[i]
				sse, err := f.SSEBytes()
				if err != nil {
					t.Fatalf("SSEBytes %d: %v", i, err)
				}
				if exp.synthetic {
					if !f.IsSynthetic() || f.Seq != 0 || f.Type != SyntheticRCGap {
						t.Fatalf("item %d expected synthetic rc_gap, got %+v", i, f)
					}
					if strings.Contains(string(sse), "id:") {
						t.Fatalf("synthetic frame leaked id: line: %s", sse)
					}
					gotFrom, okFrom := wp2UintFromMsg(f.Msg, "from")
					gotTo, okTo := wp2UintFromMsg(f.Msg, "to")
					gotMissing, okMissing := wp2UintFromMsg(f.Msg, "missing")
					if !okFrom || !okTo || !okMissing || gotFrom != exp.from || gotTo != exp.to || gotMissing != exp.missing {
						t.Fatalf("item %d gap fields mismatch: got (%d,%d,%d) want (%d,%d,%d) (%v %v %v)", i, gotFrom, gotTo, gotMissing, exp.from, exp.to, exp.missing, okFrom, okTo, okMissing)
					}
					staleVal, _ := f.Msg["stale"].(bool)
					if staleVal != exp.stale {
						t.Fatalf("item %d stale = %v, want %v", i, staleVal, exp.stale)
					}
				} else {
					if f.IsSynthetic() || f.Seq != exp.seq {
						t.Fatalf("item %d expected normal seq %d, got %+v (SSE %s)", i, exp.seq, f, sse)
					}
					if !strings.Contains(string(sse), "id: ") {
						t.Fatalf("normal frame missing id: %s", sse)
					}
				}
			}
		})
	}
}

func TestWP2BusReplayStaleIntegration(t *testing.T) {
	dir := t.TempDir()
	s, err := NewStateStore(dir, "stale-int")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 22, 13, 0, 0, 0, time.UTC)
	clock := now
	// 手工落盘：seq 1..3 超龄，seq 4..6 新鲜，seq 10 新鲜（7..9 空洞）。
	entries := []Frame{
		NewMsgFrame(1, "text_delta", nil, now.Add(-10*time.Minute)),
		NewMsgFrame(2, "text_delta", nil, now.Add(-10*time.Minute)),
		NewMsgFrame(3, "text_delta", nil, now.Add(-10*time.Minute)),
		NewMsgFrame(4, "text_delta", nil, now.Add(-time.Minute)),
		NewMsgFrame(5, "text_delta", nil, now.Add(-time.Minute)),
		NewMsgFrame(6, "text_delta", nil, now.Add(-time.Minute)),
		NewMsgFrame(10, "text_delta", nil, now.Add(-time.Minute)),
	}
	for _, f := range entries {
		if err := s.AppendNDJSON(f); err != nil {
			t.Fatal(err)
		}
	}
	bus, err := NewSessionBus(s, BusOptions{Now: func() time.Time { return clock }})
	if err != nil {
		t.Fatal(err)
	}
	defer bus.Close()

	ch, cancel := bus.Subscribe(wp2U64(0), 64)
	// 在泵消费回放之前先推一帧直播 11，验证回放/直播不插队不重复。
	liveF, err := bus.Publish("turn_done", map[string]any{"status": "completed"})
	if err != nil || liveF.Seq != 11 {
		t.Fatalf("Publish live 11 failed: %+v %v", liveF, err)
	}

	// 期望：staleGap(1) + 4,5,6(3) + holeGap(1) + 10(1) + 11(1) = 7 个事件。
	got := wp2ReceiveN(t, ch, 7, 3*time.Second)
	if !got[0].IsSynthetic() || got[0].Msg["stale"] != true {
		t.Fatalf("item0 want stale gap, got %+v", got[0])
	}
	for i, seq := range []uint64{4, 5, 6} {
		if got[1+i].IsSynthetic() || got[1+i].Seq != seq {
			t.Fatalf("item%d want seq %d, got %+v", 1+i, seq, got[1+i])
		}
	}
	if !got[4].IsSynthetic() {
		t.Fatalf("item4 want hole rc_gap, got %+v", got[4])
	}
	if from, ok := wp2UintFromMsg(got[4].Msg, "from"); !ok || from != 7 {
		t.Fatalf("hole gap from = %v, want 7", got[4].Msg["from"])
	}
	if got[5].IsSynthetic() || got[5].Seq != 10 || got[6].IsSynthetic() || got[6].Seq != 11 {
		t.Fatalf("tail items mismatch: %+v %+v", got[5], got[6])
	}
	cancel()
	wp2WaitChannelClosed(t, ch, 2*time.Second)
}
