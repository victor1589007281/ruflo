package remotecontrol

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func wp2U64(v uint64) *uint64 { return &v }

func wp2ReceiveN(t *testing.T, ch <-chan Frame, n int, timeout time.Duration) []Frame {
	t.Helper()
	out := make([]Frame, 0, n)
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for len(out) < n {
		select {
		case f, ok := <-ch:
			if !ok {
				t.Fatalf("channel closed after %d frames, want %d", len(out), n)
			}
			out = append(out, f)
		case <-timer.C:
			t.Fatalf("timed out after %d/%d frames", len(out), n)
		}
	}
	return out
}

func wp2WaitChannelClosed(t *testing.T, ch <-chan Frame, timeout time.Duration) []Frame {
	t.Helper()
	var out []Frame
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case f, ok := <-ch:
			if !ok {
				return out
			}
			out = append(out, f)
		case <-timer.C:
			t.Fatalf("channel did not close within %v (received %d frames)", timeout, len(out))
		}
	}
}

func wp2WaitListenersEmpty(t *testing.T, b *SessionBus) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		b.mu.Lock()
		n := len(b.listeners)
		b.mu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("session bus listeners not cleaned up")
}

func TestWP2BusPublishOrderAndSeqRecovery(t *testing.T) {
	dir := t.TempDir()
	s, err := NewStateStore(dir, "bus-seq")
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 22, 11, 0, 0, 0, time.UTC)
	now := base
	bus, err := NewSessionBus(s, BusOptions{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}

	for i := 1; i <= 100; i++ {
		now = base.Add(time.Duration(i) * time.Millisecond)
		f, err := bus.Publish("text_delta", map[string]any{"text": fmt.Sprintf("m%d", i)})
		if err != nil {
			t.Fatal(err)
		}
		if f.Seq != uint64(i) || f.Type != "text_delta" || f.Msg["type"] != "text_delta" || f.Msg["text"] != fmt.Sprintf("m%d", i) {
			t.Fatalf("bad frame at %d: %+v", i, f)
		}
		if !f.At.Equal(now) {
			t.Fatalf("frame At = %v, want %v", f.At, now)
		}
		sse, err := f.SSEBytes()
		if err != nil || string(sse)[:len(fmt.Sprintf("id: %d\nevent: text_delta\n", i))] != fmt.Sprintf("id: %d\nevent: text_delta\n", i) {
			t.Fatalf("bad SSE: %s (%v)", sse, err)
		}
	}
	if bus.Seq() != 100 {
		t.Fatalf("bus.Seq() = %d, want 100", bus.Seq())
	}
	nd := wp2ParseAllNDJSONFile(t, filepath.Join(dir, "bus-seq.ndjson"))
	if len(nd) != 100 {
		t.Fatalf("ndjson lines = %d, want 100", len(nd))
	}
	for i, f := range nd {
		if f.Seq != uint64(i+1) {
			t.Fatalf("ndjson[%d].Seq = %d", i, f.Seq)
		}
	}
	if err := bus.Close(); err != nil {
		t.Fatal(err)
	}
	if st, err := s.Load(); err != nil || st.Seq != 100 {
		t.Fatalf("Close should persist state.Seq=100: %+v %v", st, err)
	}
	if _, err := bus.Publish("text_delta", nil); err == nil {
		t.Fatal("Publish after Close should error")
	}

	// state.json 的 seq 滞后于 NDJSON（80 < 100），重启取 max。
	st, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	st.Seq = 80
	if err := s.Save(st); err != nil {
		t.Fatal(err)
	}
	bus2, err := NewSessionBus(s, BusOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if bus2.Seq() != 100 {
		t.Fatalf("recovered Seq() = %d, want 100", bus2.Seq())
	}
	f, err := bus2.Publish("turn_start", map[string]any{"turnId": "t-next"})
	if err != nil || f.Seq != 101 {
		t.Fatalf("next seq = %d, err=%v; want 101", f.Seq, err)
	}
	if err := bus2.Close(); err != nil {
		t.Fatal(err)
	}

	// 反过来 state.json 的 seq 高于 NDJSON（人工写到 120），也不能回退复用。
	st, _ = s.Load()
	st.Seq = 120
	if err := s.Save(st); err != nil {
		t.Fatal(err)
	}
	bus3, err := NewSessionBus(s, BusOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer bus3.Close()
	f2, err := bus3.Publish("turn_start", nil)
	if err != nil || f2.Seq != 121 {
		t.Fatalf("high-water from state: got %d, want 121 (%v)", f2.Seq, err)
	}
}

func TestWP2BusSlowListenerNeverBlocks(t *testing.T) {
	dir := t.TempDir()
	s, err := NewStateStore(dir, "slow-bus")
	if err != nil {
		t.Fatal(err)
	}
	bus, err := NewSessionBus(s, BusOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer bus.Close()

	slowCh, slowCancel := bus.Subscribe(nil, 2)
	defer slowCancel()
	normalCh, normalCancel := bus.Subscribe(nil, 128)
	defer normalCancel()

	gotSeq := make(chan uint64, 4096)
	normalDone := make(chan struct{})
	go func() {
		defer close(normalDone)
		for f := range normalCh {
			gotSeq <- f.Seq
		}
	}()

	start := time.Now()
	for i := 1; i <= 2000; i++ {
		if _, err := bus.Publish("text_delta", map[string]any{"i": i}); err != nil {
			t.Fatal(err)
		}
	}
	elapsed := time.Since(start)
	if elapsed > time.Second {
		t.Fatalf("2000 publishes took %v (>1s), slow listener blocked bus", elapsed)
	}

	// 慢订阅者 channel 最终被关闭（泵退出并关闭 out）。
	drained := wp2WaitChannelClosed(t, slowCh, 3*time.Second)
	_ = drained

	// 正常订阅者完整收到 1..2000。
	for i := uint64(1); i <= 2000; i++ {
		select {
		case seq := <-gotSeq:
			if seq != i {
				t.Fatalf("normal subscriber got seq %d, want %d", seq, i)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("normal subscriber stalled at seq %d", i)
		}
	}
	normalCancel()
	select {
	case <-normalDone:
	case <-time.After(2 * time.Second):
		t.Fatal("normal subscriber pump leaked after cancel")
	}
}

func TestWP2BusSubscribeReplayAndLiveAtomicity(t *testing.T) {
	dir := t.TempDir()
	s, err := NewStateStore(dir, "atomic-bus")
	if err != nil {
		t.Fatal(err)
	}
	bus, err := NewSessionBus(s, BusOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer bus.Close()

	for i := 1; i <= 20; i++ {
		if _, err := bus.Publish("text_delta", map[string]any{"n": i}); err != nil {
			t.Fatal(err)
		}
	}

	// Subscribe 返回时回放与直播已原子衔接；紧接着 Publish 21..30 后再读 channel。
	ch, cancel := bus.Subscribe(wp2U64(15), 64)
	for i := 21; i <= 30; i++ {
		if _, err := bus.Publish("text_delta", map[string]any{"n": i}); err != nil {
			t.Fatal(err)
		}
	}
	got := wp2ReceiveN(t, ch, 15, 2*time.Second)
	for i, f := range got {
		want := uint64(16 + i)
		if f.Seq != want || f.IsSynthetic() {
			t.Fatalf("replay+live[%d] seq=%d want %d", i, f.Seq, want)
		}
	}
	cancel()
	cancel() // 幂等
	wp2WaitChannelClosed(t, ch, 2*time.Second)

	// after == nil 只收直播。
	liveOnly, cancelLive := bus.Subscribe(nil, 32)
	if _, err := bus.Publish("activity", map[string]any{"k": 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := bus.Publish("activity", map[string]any{"k": 2}); err != nil {
		t.Fatal(err)
	}
	liveGot := wp2ReceiveN(t, liveOnly, 2, 2*time.Second)
	if liveGot[0].Seq != 31 || liveGot[1].Seq != 32 {
		t.Fatalf("after=nil got %v, want [31 32]", []uint64{liveGot[0].Seq, liveGot[1].Seq})
	}

	// 两个订阅者互不干扰，合成帧广播不占 seq 且不影响游标。
	subB, cancelB := bus.Subscribe(wp2U64(29), 32)
	syn := bus.PublishSynthetic("rc_gap", map[string]any{"from": 100, "to": 101, "missing": 2})
	if !syn.IsSynthetic() || bus.Seq() != 32 {
		t.Fatalf("PublishSynthetic advanced seq: %+v seq=%d", syn, bus.Seq())
	}
	if _, err := bus.Publish("turn_done", map[string]any{"status": "completed"}); err != nil {
		t.Fatal(err)
	}
	gotLive := wp2ReceiveN(t, liveOnly, 2, 2*time.Second)
	if !gotLive[0].IsSynthetic() || gotLive[1].Seq != 33 {
		t.Fatalf("liveOnly synthetic/live mismatch: %+v", gotLive)
	}
	gotB := wp2ReceiveN(t, subB, 5, 2*time.Second) // 30,31,32 (replay), synthetic, 33 (live)
	var bSeqs []uint64
	for _, f := range gotB {
		if !f.IsSynthetic() {
			bSeqs = append(bSeqs, f.Seq)
		}
	}
	if fmt.Sprint(bSeqs) != "[30 31 32 33]" {
		t.Fatalf("subB normal seqs = %v, want [30 31 32 33]", bSeqs)
	}
	cancelB()
	cancelLive()
	wp2WaitChannelClosed(t, liveOnly, 2*time.Second)
	wp2WaitChannelClosed(t, subB, 2*time.Second)
	wp2WaitListenersEmpty(t, bus)

	// Bus Close 后 Subscribe 立即返回已关闭 channel。
	if err := bus.Close(); err != nil {
		t.Fatal(err)
	}
	closedCh, closedCancel := bus.Subscribe(nil, 0)
	wp2WaitChannelClosed(t, closedCh, time.Second)
	closedCancel()
}

// wp2FailAppendStore 包装 Store 注入第 N 次 AppendNDJSON 失败，用于验证磁盘写失败不推进内存 seq。
type wp2FailAppendStore struct {
	Store
	failAt atomic.Int64
	calls  atomic.Int64
}

func (w *wp2FailAppendStore) AppendNDJSON(f Frame) error {
	c := w.calls.Add(1)
	if w.failAt.Load() > 0 && c == w.failAt.Load() {
		return errors.New("injected ndjson failure")
	}
	return w.Store.AppendNDJSON(f)
}

func TestWP2BusPublishFailureAndHighWater(t *testing.T) {
	dir := t.TempDir()
	s, err := NewStateStore(dir, "fail-bus")
	if err != nil {
		t.Fatal(err)
	}
	wrapper := &wp2FailAppendStore{Store: s}
	wrapper.failAt.Store(3)
	bus, err := NewSessionBus(wrapper, BusOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if f, err := bus.Publish("text_delta", map[string]any{"i": 1}); err != nil || f.Seq != 1 {
		t.Fatalf("first publish: %+v %v", f, err)
	}
	if f, err := bus.Publish("text_delta", map[string]any{"i": 2}); err != nil || f.Seq != 2 {
		t.Fatalf("second publish: %+v %v", f, err)
	}
	if _, err := bus.Publish("text_delta", map[string]any{"i": 3}); err == nil {
		t.Fatal("third publish should fail")
	}
	if bus.Seq() != 2 {
		t.Fatalf("seq advanced on failed AppendNDJSON: %d", bus.Seq())
	}
	f, err := bus.Publish("text_delta", map[string]any{"i": 4})
	if err != nil || f.Seq != 3 {
		t.Fatalf("next successful publish should reuse seq 3: %+v %v", f, err)
	}
	nd := wp2ParseAllNDJSONFile(t, filepath.Join(dir, "fail-bus.ndjson"))
	if len(nd) != 3 || nd[0].Seq != 1 || nd[1].Seq != 2 || nd[2].Seq != 3 {
		t.Fatalf("ndjson seq mismatch after failed append: %+v", nd)
	}
	// 静态假时钟 + 仅 3 条帧（<64）在 Close 前未触发节流持久化，Close 后高水位必须对齐。
	if st, _ := s.Load(); st.Seq != 0 {
		t.Fatalf("throttled state.Seq should still be 0 before Close, got %d", st.Seq)
	}
	if err := bus.Close(); err != nil {
		t.Fatal(err)
	}
	if st, _ := s.Load(); st.Seq != 3 {
		t.Fatalf("Close should align state.Seq to 3, got %d", st.Seq)
	}
	if err := bus.Close(); err != nil {
		t.Fatalf("second Close should return nil: %v", err)
	}
}

func TestWP2RotateKeepsConcurrentAppends(t *testing.T) {
	dir := t.TempDir()
	s, err := NewStateStore(dir, "rot-bus")
	if err != nil {
		t.Fatal(err)
	}
	bus, err := NewSessionBus(s, BusOptions{
		RotateBytes: 2048,
		RingSize:    50,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer bus.Close()

	const total = 500
	seqs := make(chan uint64, total)
	errs := make(chan error, total)
	var wg sync.WaitGroup
	for g := 0; g < 5; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < total/5; i++ {
				f, err := bus.Publish("text_delta", map[string]any{"g": g, "i": i, "pad": "0123456789abcdef0123456789abcdef"})
				if err != nil {
					errs <- err
					continue
				}
				seqs <- f.Seq
			}
		}(g)
	}
	wg.Wait()
	close(seqs)
	close(errs)
	for err := range errs {
		t.Fatalf("publish error during rotation: %v", err)
	}

	seen := make([]bool, total+1)
	count := 0
	for seq := range seqs {
		if seq < 1 || seq > total || seen[seq] {
			t.Fatalf("duplicate or out-of-range seq %d", seq)
		}
		seen[seq] = true
		count++
	}
	if count != total {
		t.Fatalf("got %d seqs, want %d", count, total)
	}
	for i := 1; i <= total; i++ {
		if !seen[i] {
			t.Fatalf("missing seq %d", i)
		}
	}

	// 所有磁盘行均可完整解析，seq 严格递增，且最新帧未被错误截掉。
	rawPath := filepath.Join(dir, "rot-bus.ndjson")
	fi, err := os.Stat(rawPath)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("rotated ndjson perm = %o, want 600", fi.Mode().Perm())
	}
	lines := wp2ParseAllNDJSONFile(t, rawPath)
	last := uint64(0)
	hasMax := false
	for _, f := range lines {
		if f.Seq <= last {
			t.Fatalf("ndjson seq not strictly increasing: %d after %d", f.Seq, last)
		}
		last = f.Seq
		if f.Seq == total {
			hasMax = true
		}
	}
	if !hasMax {
		t.Fatalf("latest frame seq %d missing from rotated ndjson (lines=%d, last=%d)", total, len(lines), last)
	}
}
