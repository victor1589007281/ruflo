package drivers

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox/agentproto"
	"github.com/anthropic/claude-go/pkg/sandbox/k8sclient"
)

// PodLister 是 PortForwardDialer 需要的窄 Pod 查询接口（*k8sclient.Client 满足）。
type PodLister interface {
	ListPods(ctx context.Context, ns, labelSelector string, limit int64) (*k8sclient.PodList, error)
}

// PortForwardDialConfig 配置通过 kubelet port-forward 隧道连接 Pod 内 supervisor 的 Dial 工厂。
// 用于控制面在宿主机而集群 CNI Pod 网段不可从宿主机直连的场景（无需 root、不改宿主路由）。
type PortForwardDialConfig struct {
	API        PodLister
	Namespace  string
	Kubeconfig string
	Context    string // 显式 context（生产装配必填，绝不隐式回退 current-context）
	KubectlBin string // 默认 "kubectl"
	ReadyWait  time.Duration
	// CommandRunner 仅用于单测注入假进程；nil 用真实 exec.CommandContext。
	CommandRunner func(ctx context.Context, name string, args ...string) *exec.Cmd
}

var forwardingLineRe = regexp.MustCompile(`Forwarding from 127\.0\.0\.1:(\d+)`)

// NewPortForwardDialer 返回可直接赋给 k8sshell.Config.Dial 的 Dial 函数。
// 每次 Dial 为该目标 PodIP 启动独立的 `kubectl port-forward pod/<name> --address 127.0.0.1 0:<port>`，
// 包装返回的 agentproto.Client 在 Close 时同时关闭连接并终止 port-forward 子进程（幂等）。
func NewPortForwardDialer(cfg PortForwardDialConfig) func(ctx context.Context, addr, token string) (agentproto.Client, error) {
	bin := cfg.KubectlBin
	if bin == "" {
		bin = "kubectl"
	}
	readyWait := cfg.ReadyWait
	if readyWait <= 0 {
		readyWait = 15 * time.Second
	}
	runCmd := cfg.CommandRunner
	if runCmd == nil {
		runCmd = exec.CommandContext
	}

	return func(ctx context.Context, addr, token string) (agentproto.Client, error) {
		host, portStr, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("port-forward dial invalid addr: %w", err)
		}
		if cfg.API == nil {
			return nil, errors.New("port-forward dial requires API")
		}
		lctx, lcancel := context.WithTimeout(ctx, readyWait)
		defer lcancel()

		list, err := cfg.API.ListPods(lctx, cfg.Namespace, "", 500)
		if err != nil {
			return nil, fmt.Errorf("port-forward lookup pod by IP %s: %w", host, err)
		}
		var podName string
		for i := range list.Items {
			p := &list.Items[i]
			if p.Status.PodIP == host && p.Metadata.DeletionTimestamp == nil {
				podName = p.Metadata.Name
				break
			}
		}
		if podName == "" {
			return nil, fmt.Errorf("port-forward no pod in ns %s with IP %s", cfg.Namespace, host)
		}

		args := []string{}
		if cfg.Kubeconfig != "" {
			args = append(args, "--kubeconfig", cfg.Kubeconfig)
		}
		if cfg.Context != "" {
			args = append(args, "--context", cfg.Context)
		}
		args = append(args, "-n", cfg.Namespace, "port-forward", "--address", "127.0.0.1", "pod/"+podName, "0:"+portStr)

		// 隧道生命周期跟随返回的 Client.Close，不绑定 Dial 的临时超时 ctx。
		cmdCtx, cmdCancel := context.WithCancel(context.Background())
		cmd := runCmd(cmdCtx, bin, args...)
		r, w, err := os.Pipe()
		if err != nil {
			cmdCancel()
			return nil, fmt.Errorf("port-forward pipe: %w", err)
		}
		cmd.Stdout = w
		cmd.Stderr = w

		if err := cmd.Start(); err != nil {
			_ = r.Close()
			_ = w.Close()
			cmdCancel()
			return nil, fmt.Errorf("start kubectl port-forward: %w", err)
		}
		_ = w.Close() // 关闭父进程写端副本，子进程退出后读端自然 EOF

		// 全生命周期唯一的 reaper：负责唯一一次 cmd.Wait() 回收子进程并关闭 exitCh。
		// 所有关闭路径只等待 exitCh，绝不重复调用 cmd.Wait()。
		exitCh := make(chan struct{})
		go func() {
			_ = cmd.Wait()
			close(exitCh)
		}()

		type readyRes struct {
			localPort string
			err       error
		}
		ch := make(chan readyRes, 1)
		scanner := bufio.NewScanner(r)
		scanner.Buffer(make([]byte, 4096), 64*1024)
		go func() {
			var tail strings.Builder
			for scanner.Scan() {
				line := scanner.Text()
				if m := forwardingLineRe.FindStringSubmatch(line); m != nil {
					ch <- readyRes{localPort: m[1]}
					// 继续排空剩余输出防止子进程 stderr/stdout 管道写满阻塞。
					_, _ = io.Copy(io.Discard, r)
					return
				}
				if tail.Len() < 2048 {
					tail.WriteString(line)
					tail.WriteByte('\n')
				}
			}
			ch <- readyRes{err: fmt.Errorf("port-forward exited before ready: %s", strings.TrimSpace(tail.String()))}
		}()

		cleanupCmd := func() {
			cmdCancel()
			select {
			case <-exitCh:
			case <-time.After(3 * time.Second):
			}
			_ = r.Close()
		}

		select {
		case res := <-ch:
			if res.err != nil {
				cleanupCmd()
				return nil, res.err
			}
			localPort, convErr := strconv.Atoi(res.localPort)
			if convErr != nil || localPort <= 0 {
				cleanupCmd()
				return nil, fmt.Errorf("invalid forwarded local port %q", res.localPort)
			}
			// 隧道就绪后本地 TCP 握手与协议 hello 用 agentproto.Dial 单次完成（其内部不重试）。
			inner, derr := agentproto.Dial(lctx, net.JoinHostPort("127.0.0.1", res.localPort), token)
			if derr != nil {
				cleanupCmd()
				return nil, derr
			}
			return &tunnelClient{Client: inner, cancel: cmdCancel, exitCh: exitCh}, nil
		case <-lctx.Done():
			cleanupCmd()
			return nil, fmt.Errorf("port-forward ready timeout: %w", lctx.Err())
		}
	}
}

type tunnelClient struct {
	agentproto.Client
	cancel    context.CancelFunc
	exitCh    chan struct{}
	closeOnce sync.Once
	closeErr  error
}

func (t *tunnelClient) Close() error {
	t.closeOnce.Do(func() {
		t.closeErr = t.Client.Close()
		t.cancel()
		select {
		case <-t.exitCh:
		case <-time.After(3 * time.Second):
		}
	})
	return t.closeErr
}
