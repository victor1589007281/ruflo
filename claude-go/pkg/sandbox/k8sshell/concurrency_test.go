package k8sshell

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox"
	"github.com/anthropic/claude-go/pkg/sandbox/agentproto"
)

func TestConcurrentAcquireMaxShellsAndTrustDomains(t *testing.T) {
	t.Run("SingleBucketNeverExceedsMaxShells", func(t *testing.T) {
		fk := newFakeKube()
		fd := newFakeDialer()
		fd.execFn = func(ctx context.Context, req agentproto.ExecRequest) (<-chan agentproto.ExecEvent, error) {
			time.Sleep(1 * time.Millisecond) // 拉大同租约占用重叠窗口
			ch := make(chan agentproto.ExecEvent, 2)
			ch <- agentproto.ExecEvent{Type: agentproto.ExecEventStdout, Data: []byte("exec-in:" + req.ContainerName)}
			ch <- agentproto.ExecEvent{Type: agentproto.ExecEventExit, ExitCode: 0, DurationMs: 2}
			close(ch)
			return ch, nil
		}
		const maxShells = 6
		d := newTestDriver(t, fk, fd, func(c *Config) {
			c.Pool.MaxShells = maxShells
			c.Pool.MinIdleShells = 0
			c.StartupTimeout = 6 * time.Second
		})
		ctx := context.Background()

		activeContainers := newConcurrentSet()
		var activeNow atomic.Int32
		var peakActive atomic.Int32
		var wg sync.WaitGroup
		errs := make(chan error, 64)
		var successCount atomic.Int32

		for g := 0; g < 40; g++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				spec := poolAcquireSpec("td-conc")
				spec.BucketKey = "shared-bucket-single-td"
				inst, err := d.Acquire(ctx, spec)
				if err != nil {
					if isPoolExhausted(err) {
						return // MaxShells 满时拒绝超额领取是预期行为
					}
					errs <- fmt.Errorf("goroutine %d unexpected Acquire error: %w", idx, err)
					return
				}
				cname := instStatus(inst).ContainerName
				cur := activeNow.Add(1)
				for {
					pk := peakActive.Load()
					if cur <= pk || peakActive.CompareAndSwap(pk, cur) {
						break
					}
				}
				if !activeContainers.add(cname) {
					errs <- fmt.Errorf("duplicate concurrently active container name %s", cname)
				}

				res, eerr := inst.Exec(ctx, sandbox.CommandSpec{Args: []string{"echo", "hi"}})
				if eerr != nil || !strings.Contains(res.StdoutPreview, "exec-in:"+cname) {
					errs <- fmt.Errorf("exec mismatch on container %s: preview=%q err=%v", cname, res.StdoutPreview, eerr)
				}
				activeContainers.remove(cname)
				activeNow.Add(-1)
				if rerr := inst.Release(ctx); rerr != nil {
					errs <- fmt.Errorf("Release error: %w", rerr)
				}
				successCount.Add(1)
			}(g)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Error(err)
		}
		if successCount.Load() == 0 {
			t.Fatal("no concurrent Acquire succeeded")
		}
		if int(fk.peakLivePods) > maxShells {
			t.Fatalf("peak live shell pods %d exceeded MaxShells %d", fk.peakLivePods, maxShells)
		}
		if peakActive.Load() > maxShells {
			t.Fatalf("peak concurrent active instances %d exceeded MaxShells %d", peakActive.Load(), maxShells)
		}
		if !waitUntil(6*time.Second, func() bool {
			return sumShellState(d, ShellActive) == 0 && sumShellState(d, ShellCleaningSlot) == 0
		}) {
			t.Fatalf("pool did not settle after concurrent run: %+v", d.PoolSnapshot())
		}
	})

	t.Run("SharedBucketCrossTrustDomainsNeverMix", func(t *testing.T) {
		fk := newFakeKube()
		fd := newFakeDialer()
		fd.execFn = func(ctx context.Context, req agentproto.ExecRequest) (<-chan agentproto.ExecEvent, error) {
			time.Sleep(1 * time.Millisecond)
			ch := make(chan agentproto.ExecEvent, 2)
			ch <- agentproto.ExecEvent{Type: agentproto.ExecEventStdout, Data: []byte("exec-in:" + req.ContainerName)}
			ch <- agentproto.ExecEvent{Type: agentproto.ExecEventExit, ExitCode: 0, DurationMs: 2}
			close(ch)
			return ch, nil
		}
		const maxShells = 8
		d := newTestDriver(t, fk, fd, func(c *Config) {
			c.Pool.MaxShells = maxShells
			c.Pool.MinIdleShells = 0
			c.StartupTimeout = 6 * time.Second
		})
		ctx := context.Background()

		tids := []string{"td-alpha", "td-beta", "td-gamma", sandbox.TrustDomainUntrusted}
		shellTrustSeen := map[string]string{} // 整个测试生命周期内：某壳 Pod 被哪些信任域用过（绝不可出现第二个）
		containerTrustSeen := map[string]string{}
		activeContainers := newConcurrentSet()
		var mu sync.Mutex
		var wg sync.WaitGroup
		errs := make(chan error, 128)
		var successCount atomic.Int32

		for _, td := range tids {
			for g := 0; g < 10; g++ {
				wg.Add(1)
				go func(td string, idx int) {
					defer wg.Done()
					spec := poolAcquireSpec(td)
					spec.BucketKey = "one-shared-bucket-key-across-tds" // 故意强制同一桶 key，检验 claim 层仍硬隔离信任域
					inst, err := d.Acquire(ctx, spec)
					if err != nil {
						if isPoolExhausted(err) {
							return
						}
						errs <- fmt.Errorf("Acquire(td=%s) unexpected error: %w", td, err)
						return
					}
					ii := inst.(*Instance)
					st := instStatus(inst)
					cname := st.ContainerName
					mu.Lock()
					if prev, ok := shellTrustSeen[ii.shell.name]; ok && prev != td {
						errs <- fmt.Errorf("shell Pod %s previously bound to %s, now claimed by %s (cross trust-domain reuse!)", ii.shell.name, prev, td)
					}
					shellTrustSeen[ii.shell.name] = td
					if prev, ok := containerTrustSeen[cname]; ok && prev != td {
						errs <- fmt.Errorf("worker container name %s reused across trust domains %s -> %s", cname, prev, td)
					}
					containerTrustSeen[cname] = td
					mu.Unlock()

					if st.TrustDomain != td || inst.Lease().TrustDomain != td || ii.shell.trustDomain != td {
						errs <- fmt.Errorf("trust domain fields mismatch: want %s got status=%s lease=%s shell=%s", td, st.TrustDomain, inst.Lease().TrustDomain, ii.shell.trustDomain)
					}
					if !activeContainers.add(cname) {
						errs <- fmt.Errorf("container %s concurrently leased twice", cname)
					}
					res, eerr := inst.Exec(ctx, sandbox.CommandSpec{Args: []string{"whoami"}})
					if eerr != nil || !strings.Contains(res.StdoutPreview, "exec-in:"+cname) {
						errs <- fmt.Errorf("exec cross-talk on %s: %q err=%v", cname, res.StdoutPreview, eerr)
					}
					if res.TrustDomain != td {
						errs <- fmt.Errorf("CommandResult TrustDomain=%s want %s", res.TrustDomain, td)
					}
					activeContainers.remove(cname)
					_ = inst.Release(ctx)
					successCount.Add(1)
				}(td, g)
			}
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Error(err)
		}
		if successCount.Load() == 0 {
			t.Fatal("no cross-domain concurrent Acquire succeeded")
		}
		if int(fk.peakLivePods) > maxShells {
			t.Fatalf("cross-domain shared bucket peak pods %d exceeded MaxShells %d", fk.peakLivePods, maxShells)
		}
		mu.Lock()
		usedDomains := map[string]bool{}
		for _, td := range shellTrustSeen {
			usedDomains[td] = true
		}
		mu.Unlock()
		if len(usedDomains) < 2 {
			t.Fatalf("expected multiple trust domains to have been exercised, got %v", usedDomains)
		}
		if !waitUntil(6*time.Second, func() bool {
			return sumShellState(d, ShellActive) == 0 && sumShellState(d, ShellCleaningSlot) == 0
		}) {
			t.Fatalf("cross-domain pool did not settle: %+v", d.PoolSnapshot())
		}
	})
}
