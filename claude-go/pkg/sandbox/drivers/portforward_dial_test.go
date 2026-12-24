package drivers

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox/agentproto"
	"github.com/anthropic/claude-go/pkg/sandbox/k8sclient"
)

type fakePodLister struct {
	pods []k8sclient.Pod
}

func (f *fakePodLister) ListPods(ctx context.Context, ns, sel string, limit int64) (*k8sclient.PodList, error) {
	return &k8sclient.PodList{Items: f.pods}, nil
}

func TestPortForwardDialerTunnelLifecycle(t *testing.T) {
	// 本地起真实 agentproto 服务；假 kubectl 只打印它的端口号并挂起，Close 时必须杀掉并回收。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, portStr, _ := net.SplitHostPort(ln.Addr().String())
	sctx, scancel := context.WithCancel(context.Background())
	defer scancel()
	go func() {
		_ = agentproto.Serve(sctx, ln, agentproto.ServerConfig{Token: "tok-123", Role: "supervisor"})
	}()

	dir := t.TempDir()
	marker := filepath.Join(dir, "pid.txt")
	script := filepath.Join(dir, "fake-kubectl")
	content := fmt.Sprintf("#!/bin/sh\necho \"Forwarding from 127.0.0.1:%s -> 17643\"\necho $$ > %s\nexec sleep 300\n", portStr, marker)
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}

	dial := NewPortForwardDialer(PortForwardDialConfig{
		API:        &fakePodLister{pods: []k8sclient.Pod{{Metadata: k8sclient.ObjectMeta{Name: "sbx-pod-1"}, Status: k8sclient.PodStatus{PodIP: "10.245.1.20"}}}},
		Namespace:  "claude-go-sandbox",
		Context:    "kind-dbk8s-net-exp",
		KubectlBin: script,
		ReadyWait:  5 * time.Second,
	})

	cli, err := dial(context.Background(), "10.245.1.20:17643", "tok-123")
	if err != nil {
		t.Fatalf("dial via tunnel failed: %v", err)
	}
	pctx, pcancel := context.WithTimeout(context.Background(), 2*time.Second)
	if _, err := cli.Ping(pctx); err != nil {
		pcancel()
		t.Fatalf("ping via tunnel client failed: %v", err)
	}
	pcancel()

	pidBytes, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("read pid marker: %v", err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
	if err := cli.Close(); err != nil {
		t.Fatalf("close tunnel client: %v", err)
	}
	if err := cli.Close(); err != nil {
		t.Fatalf("second close must be idempotent: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("fake kubectl pid %d still alive after Close", pid)
}

func TestPortForwardDialerEarlyExitAndMissingPod(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "fail-kubectl")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho 'error: unable to listen' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	dial := NewPortForwardDialer(PortForwardDialConfig{
		API:        &fakePodLister{pods: []k8sclient.Pod{{Metadata: k8sclient.ObjectMeta{Name: "p"}, Status: k8sclient.PodStatus{PodIP: "10.0.0.1"}}}},
		Namespace:  "ns",
		Context:    "ctx",
		KubectlBin: script,
		ReadyWait:  2 * time.Second,
	})
	if _, err := dial(context.Background(), "10.0.0.1:17643", "tok"); err == nil || !strings.Contains(err.Error(), "unable to listen") {
		t.Fatalf("expected early exit stderr in error, got %v", err)
	}

	missing := NewPortForwardDialer(PortForwardDialConfig{
		API:       &fakePodLister{},
		Namespace: "ns",
		ReadyWait: time.Second,
	})
	if _, err := missing(context.Background(), "10.0.0.99:17643", "x"); err == nil || !strings.Contains(err.Error(), "no pod") {
		t.Fatalf("expected missing pod error, got %v", err)
	}
}
