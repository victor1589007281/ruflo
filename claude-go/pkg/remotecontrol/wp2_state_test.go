package remotecontrol

import (
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func wp2StateModePerm(t *testing.T, path string) os.FileMode {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return fi.Mode().Perm()
}

func wp2ParseAllNDJSONFile(t *testing.T, path string) []Frame {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read ndjson: %v", err)
	}
	if len(raw) == 0 {
		return nil
	}
	if raw[len(raw)-1] != '\n' {
		t.Fatalf("ndjson does not end with newline: %q", raw[max(0, len(raw)-64):])
	}
	parts := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	out := make([]Frame, 0, len(parts))
	for i, line := range parts {
		f, err := ParseNDJSONLine([]byte(line))
		if err != nil {
			t.Fatalf("line %d parse failed: %v (%q)", i+1, err, line)
		}
		out = append(out, f)
	}
	return out
}

func TestWP2StoreStateAtomicAndPermissions(t *testing.T) {
	root := filepath.Join(t.TempDir(), "rc-root")
	s, err := NewStateStore(root, "sess-state")
	if err != nil {
		t.Fatal(err)
	}
	if perm := wp2StateModePerm(t, root); perm != 0o700 {
		t.Fatalf("dir perm = %o, want 700", perm)
	}
	if s.Dir() != root || s.SessionID() != "sess-state" {
		t.Fatalf("unexpected Dir/SessionID: %q %q", s.Dir(), s.SessionID())
	}
	if s.StatePath() != filepath.Join(root, "sess-state.state.json") ||
		s.BridgeTokenPath() != filepath.Join(root, "sess-state.bridge.token") ||
		s.RunnerMetaPath() != filepath.Join(root, "sess-state.runner.json") ||
		s.LockPath() != filepath.Join(root, "sess-state.lock") {
		t.Fatalf("unexpected paths: %+v", s)
	}
	if _, err := os.Stat(s.LockPath()); !os.IsNotExist(err) {
		t.Fatalf("StateStore should not create lock file itself: %v", err)
	}

	if got, err := s.Load(); err != nil || got != nil {
		t.Fatalf("Load on empty = %+v, %v; want nil,nil", got, err)
	}
	st := DefaultPersistedState("sess-state")
	st.Seq = 7
	st.StreamingText = "initial"
	st.Pending = append(st.Pending, PendingItem{ID: "p1", Kind: "permission"})
	st.TurnKeys["tk"] = TurnKeyRecord{TurnKey: "tk", ItemID: "i1"}
	if err := s.Save(st); err != nil {
		t.Fatal(err)
	}
	if perm := wp2StateModePerm(t, s.StatePath()); perm != 0o600 {
		t.Fatalf("state.json perm = %o, want 600", perm)
	}

	loaded, err := s.Load()
	if err != nil || loaded == nil {
		t.Fatalf("Load: %v", err)
	}
	loaded.StreamingText = "mutated"
	loaded.Pending[0].ID = "mutated"
	loaded.TurnKeys["tk"] = TurnKeyRecord{TurnKey: "mutated"}
	loaded.Seq = 999
	again, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	if again.StreamingText != "initial" || again.Pending[0].ID != "p1" || again.TurnKeys["tk"].TurnKey != "tk" || again.Seq != 7 {
		t.Fatalf("Load was not deep-copy isolated: %+v", again)
	}

	// 并发 20×50 Update，验证无丢失更新、不可重入锁无死锁。
	var wg sync.WaitGroup
	errCh := make(chan error, 64)
	for g := 0; g < 20; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				_, err := s.Update(func(st *PersistedState) {
					if st.Contract.Kinds == nil {
						st.Contract.Kinds = map[string]int{}
					}
					st.Contract.Kinds["counter"]++
					st.Contract.Kinds[fmt.Sprintf("g-%d", g)]++
				})
				if err != nil {
					select {
					case errCh <- err:
					default:
					}
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("Update failed: %v", err)
	}
	final, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	if final.Contract.Kinds["counter"] != 1000 {
		t.Fatalf("counter = %d, want 1000", final.Contract.Kinds["counter"])
	}

	if _, err := s.Update(nil); err == nil {
		t.Fatal("Update(nil) should return error")
	}
	if err := s.Save(nil); err == nil {
		t.Fatal("Save(nil) should return error")
	}
	if _, err := s.Update(func(st *PersistedState) { st.Version = 0; st.SessionID = "" }); err != nil {
		t.Fatal(err)
	}
	norm, err := s.Load()
	if err != nil || norm.Version != StateVersion || norm.SessionID != "sess-state" {
		t.Fatalf("wp2StateNormalizePersisted did not ensure Version/SessionID: %+v %v", norm, err)
	}

	// 目录外不留临时文件。
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			t.Fatalf("leftover temp file: %s", e.Name())
		}
	}

	for _, bad := range []string{"", "  ", "a/b", `a\b`, "../evil", "a..b"} {
		if _, err := NewStateStore(filepath.Join(t.TempDir(), "sub"), bad); err == nil {
			t.Fatalf("expected sessionID %q to be rejected", bad)
		}
	}
}

func TestWP2StoreBridgeTokenPersistent(t *testing.T) {
	dir := t.TempDir()
	s, err := NewStateStore(dir, "tok-sess")
	if err != nil {
		t.Fatal(err)
	}
	tok1, err := s.BridgeToken()
	if err != nil {
		t.Fatal(err)
	}
	if len(tok1) != 64 {
		t.Fatalf("token len = %d, want 64", len(tok1))
	}
	raw, err := hex.DecodeString(tok1)
	if err != nil || len(raw) != 32 {
		t.Fatalf("token is not 32-byte hex: %v", err)
	}
	b, err := os.ReadFile(s.BridgeTokenPath())
	if err != nil || string(b) != tok1 || strings.ContainsAny(string(b), "\r\n") {
		t.Fatalf("token file content mismatch: %q %v", b, err)
	}
	if perm := wp2StateModePerm(t, s.BridgeTokenPath()); perm != 0o600 {
		t.Fatalf("token perm = %o, want 600", perm)
	}
	tok2, err := s.BridgeToken()
	if err != nil || tok2 != tok1 {
		t.Fatalf("second BridgeToken changed: %v", err)
	}
	// 权限被放宽后应修正回 0600。
	if err := os.Chmod(s.BridgeTokenPath(), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BridgeToken(); err != nil {
		t.Fatal(err)
	}
	if perm := wp2StateModePerm(t, s.BridgeTokenPath()); perm != 0o600 {
		t.Fatalf("token perm after chmod = %o, want 600", perm)
	}

	sReopen, err := NewStateStore(dir, "tok-sess")
	if err != nil {
		t.Fatal(err)
	}
	tok3, err := sReopen.BridgeToken()
	if err != nil || tok3 != tok1 {
		t.Fatalf("token changed across reopen: %v", err)
	}

	// RunnerMeta 生命周期。
	if m, err := s.RunnerMeta(); err != nil || m != nil {
		t.Fatalf("empty RunnerMeta = %+v, %v", m, err)
	}
	now := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	meta := &RunnerMeta{
		Pid: 1234, ChildPid: 1235, RunnerID: "run-1", Kind: "native",
		StartedAt: now, ProcessStartTime: 98765, HeartbeatAt: now,
		BridgePort: 23456, Config: SessionConfig{RunnerMode: RunnerModeDetached, Executor: ExecutorClaudeCLI},
	}
	if err := s.SaveRunnerMeta(meta); err != nil {
		t.Fatal(err)
	}
	if perm := wp2StateModePerm(t, s.RunnerMetaPath()); perm != 0o600 {
		t.Fatalf("runner.json perm = %o, want 600", perm)
	}
	got, err := s.RunnerMeta()
	if err != nil || got.Pid != meta.Pid || got.RunnerID != "run-1" || got.ProcessStartTime != meta.ProcessStartTime {
		t.Fatalf("RunnerMeta roundtrip mismatch: %+v %v", got, err)
	}
	if err := os.WriteFile(s.RunnerMetaPath(), []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RunnerMeta(); err == nil {
		t.Fatal("corrupt runner.json should return error")
	}
	if err := s.DeleteRunnerMeta(); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteRunnerMeta(); err != nil {
		t.Fatalf("second DeleteRunnerMeta should be nil: %v", err)
	}
	if m, err := s.RunnerMeta(); err != nil || m != nil {
		t.Fatalf("deleted RunnerMeta = %+v, %v", m, err)
	}
}

func TestWP2StoreHalfLineRepairAndTruncate(t *testing.T) {
	dir := t.TempDir()
	s, err := NewStateStore(dir, "repair-sess")
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	for i := uint64(1); i <= 5; i++ {
		if err := s.AppendNDJSON(NewMsgFrame(i, "text_delta", map[string]any{"text": "ok"}, base)); err != nil {
			t.Fatal(err)
		}
	}
	// 合成帧与 Seq==0 直接忽略。
	if err := s.AppendNDJSON(NewSyntheticFrame("rc_gap", map[string]any{"missing": 1})); err != nil {
		t.Fatal(err)
	}
	if perm := wp2StateModePerm(t, filepath.Join(dir, "repair-sess.ndjson")); perm != 0o600 {
		t.Fatalf("ndjson perm = %o, want 600", perm)
	}

	fh, err := os.OpenFile(filepath.Join(dir, "repair-sess.ndjson"), os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fh.WriteString(`{"seq":6,"msg":{"ty`); err != nil {
		t.Fatal(err)
	}
	fh.Close()

	// 重开 Store 触发启动半行修复。
	s2, err := NewStateStore(dir, "repair-sess")
	if err != nil {
		t.Fatal(err)
	}
	frames, discarded, err := s2.ReadNDJSONTail(0)
	if err != nil {
		t.Fatal(err)
	}
	if len(frames) != 5 || discarded != 0 {
		t.Fatalf("after repair frames=%d discarded=%d, want 5,0", len(frames), discarded)
	}
	st, err := s2.Load()
	if err != nil || st == nil || st.Contract.DiscardedTail < 1 {
		t.Fatalf("DiscardedTail should be >=1 after repair: %+v %v", st, err)
	}

	bus, err := NewSessionBus(s2, BusOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer bus.Close()
	f, err := bus.Publish("text_delta", map[string]any{"text": "after-repair"})
	if err != nil {
		t.Fatal(err)
	}
	if f.Seq <= 5 {
		t.Fatalf("new seq %d must be > 5", f.Seq)
	}
	seen := map[uint64]bool{}
	for _, nf := range wp2ParseAllNDJSONFile(t, filepath.Join(dir, "repair-sess.ndjson")) {
		if seen[nf.Seq] {
			t.Fatalf("duplicate seq %d in ndjson", nf.Seq)
		}
		seen[nf.Seq] = true
	}
	if len(seen) != 6 {
		t.Fatalf("want 6 ndjson lines, got %d", len(seen))
	}

	for i := 7; i <= 12; i++ {
		if _, err := bus.Publish("text_delta", map[string]any{"text": fmt.Sprint(i)}); err != nil {
			t.Fatal(err)
		}
	}
	changed, err := s2.TruncateNDJSONIfNeeded(10, 9)
	if err != nil || !changed {
		t.Fatalf("expected truncation: changed=%v err=%v", changed, err)
	}
	kept := wp2ParseAllNDJSONFile(t, filepath.Join(dir, "repair-sess.ndjson"))
	if len(kept) != 4 {
		t.Fatalf("want seq 9..12 kept (4 lines), got %d", len(kept))
	}
	for i, kf := range kept {
		if kf.Seq != uint64(9+i) {
			t.Fatalf("kept[%d].Seq = %d, want %d", i, kf.Seq, 9+i)
		}
	}
	if changed, err := s2.TruncateNDJSONIfNeeded(1<<20, 1); err != nil || changed {
		t.Fatalf("small file should not truncate: %v %v", changed, err)
	}
}
